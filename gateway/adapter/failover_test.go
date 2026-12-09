package adapter

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// newFallbackAdapter builds an adapter with both providers configured.
func newFallbackAdapter(t *testing.T, primary, fallback string) *Adapter {
	t.Helper()
	cfg, err := LoadConfig(mapGetenv(map[string]string{
		"ADAPTER_PRIMARY_URL":    primary,
		"ADAPTER_PRIMARY_MODEL":  "primary-model",
		"ADAPTER_PRIMARY_KEY":    "primary-key",
		"ADAPTER_PRIMARY_AUTH":   "true",
		"ADAPTER_FALLBACK_URL":   fallback,
		"ADAPTER_FALLBACK_MODEL": "fallback-model",
		"ADAPTER_FALLBACK_KEY":   "fallback-key",
		"ADAPTER_FALLBACK_AUTH":  "true",
	}))
	if err != nil {
		t.Fatalf("test config: %v", err)
	}
	a, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

// providerStub answers the health probe 200 unless told otherwise, and routes
// embedding calls to onEmbed. It counts how many embedding calls it received.
type providerStub struct {
	*httptest.Server
	mu      sync.Mutex
	calls   int
	lastBdy string
}

func newStub(t *testing.T, unhealthy bool, onEmbed func(w http.ResponseWriter, body string)) *providerStub {
	t.Helper()
	s := &providerStub{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			if unhealthy {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusOK)
			return
		}
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.calls++
		s.lastBdy = string(body)
		s.mu.Unlock()
		if onEmbed != nil {
			onEmbed(w, string(body))
			return
		}
		io.WriteString(w, `{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.5]}]}`)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *providerStub) callsN() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func (s *providerStub) body() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastBdy
}

func metricsOf(t *testing.T, a *Adapter) string {
	t.Helper()
	var b strings.Builder
	a.writeMetrics(&b)
	return b.String()
}

// TestFailoverOnTransportError exercises the IN-REQUEST path: the primary
// probes healthy but the embedding call fails. A provider that is unreachable
// even at probe time takes the selection path instead, which is a different
// branch (see TestUnhealthyPrimaryUsesFallbackDirectly).
func TestFailoverOnTransportError(t *testing.T) {
	primary := newStub(t, false, func(w http.ResponseWriter, body string) {
		// Answer the probe 200, then break the connection on the real call.
		hj, ok := w.(http.Hijacker)
		if !ok {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		conn, _, err := hj.Hijack()
		if err == nil {
			conn.Close()
		}
	})
	fb := newStub(t, false, nil)
	a := newFallbackAdapter(t, primary.URL, fb.URL)

	rr := httptest.NewRecorder()
	a.ServeHTTP(rr, postJSON("/v1/embeddings", `{"model":"client-name","input":["x"]}`))

	if rr.Code != http.StatusOK {
		t.Fatalf("status %d, want 200: %s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(metricsOf(t, a), `grepai_adapter_failovers_by_route_total{from="primary",to="fallback"} 1`) {
		t.Fatalf("failover not counted:\n%s", metricsOf(t, a))
	}
}

// TestFailoverReplaysBody is the defect this stage exists to avoid: if the
// first attempt consumes the body and the second sends nothing, the fallback
// answers 400 and the request fails while naming the wrong provider.
func TestFailoverReplaysBody(t *testing.T) {
	primary := newStub(t, false, func(w http.ResponseWriter, body string) {
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, `{"error":{"message":"boom"}}`)
	})
	fallback := newStub(t, false, nil)
	a := newFallbackAdapter(t, primary.URL, fallback.URL)

	inputs := make([]string, 40)
	for i := range inputs {
		inputs[i] = "chunk payload that must survive the first attempt"
	}
	payload, _ := json.Marshal(map[string]any{"model": "client-name", "input": inputs})

	rr := httptest.NewRecorder()
	a.ServeHTTP(rr, postJSON("/v1/embeddings", string(payload)))

	if rr.Code != http.StatusOK {
		t.Fatalf("status %d, want 200 (body not replayed?): %s", rr.Code, rr.Body.String())
	}
	var seen struct {
		Model string   `json:"model"`
		Input []string `json:"input"`
	}
	if err := json.Unmarshal([]byte(fallback.body()), &seen); err != nil {
		t.Fatalf("fallback body is not JSON: %q", fallback.body())
	}
	if len(seen.Input) != 40 {
		t.Fatalf("fallback received %d inputs, want 40", len(seen.Input))
	}
	if seen.Model != "fallback-model" {
		t.Fatalf("fallback got model %q, want fallback-model", seen.Model)
	}
}

// TestFailoverOn401IsCountedAsCredentialRejection: an automatic failover must
// not turn a stale key into an invisible condition.
func TestFailoverOn401IsCountedAsCredentialRejection(t *testing.T) {
	primary := newStub(t, false, func(w http.ResponseWriter, body string) {
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"error":{"message":"bad key"}}`)
	})
	fallback := newStub(t, false, nil)
	a := newFallbackAdapter(t, primary.URL, fallback.URL)

	rr := httptest.NewRecorder()
	a.ServeHTTP(rr, postJSON("/v1/embeddings", `{"model":"client-name","input":["x"]}`))

	if rr.Code != http.StatusOK {
		t.Fatalf("status %d, want 200 via fallback", rr.Code)
	}
	m := metricsOf(t, a)
	if !strings.Contains(m, `grepai_adapter_credential_rejected_total{provider="primary"} 1`) {
		t.Fatalf("credential rejection not counted:\n%s", m)
	}
	if !strings.Contains(m, "grepai_adapter_degraded 1") {
		t.Fatalf("want degraded:\n%s", m)
	}
}

// TestFailoverOn429DoesNotWait: sleeping inside the adapter spends the caller's
// budget, which they will not extend. The fallback must be tried immediately.
func TestFailoverOn429DoesNotWait(t *testing.T) {
	primary := newStub(t, false, func(w http.ResponseWriter, body string) {
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusTooManyRequests)
		io.WriteString(w, `{"error":{"message":"slow down"}}`)
	})
	fallback := newStub(t, false, nil)
	a := newFallbackAdapter(t, primary.URL, fallback.URL)

	start := time.Now()
	rr := httptest.NewRecorder()
	a.ServeHTTP(rr, postJSON("/v1/embeddings", `{"model":"client-name","input":["x"]}`))
	elapsed := time.Since(start)

	if rr.Code != http.StatusOK {
		t.Fatalf("status %d, want 200", rr.Code)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("took %s; a 429 must not be waited out inside the adapter", elapsed)
	}
}

// TestNonRetryable4xxDoesNotFailOver: a malformed request fails identically
// everywhere, so the caller must see its own 400 rather than a silent retry.
func TestNonRetryable4xxDoesNotFailOver(t *testing.T) {
	primary := newStub(t, false, func(w http.ResponseWriter, body string) {
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"error":{"message":"bad input"}}`)
	})
	fallback := newStub(t, false, nil)
	a := newFallbackAdapter(t, primary.URL, fallback.URL)

	rr := httptest.NewRecorder()
	a.ServeHTTP(rr, postJSON("/v1/embeddings", `{"model":"client-name","input":["x"]}`))

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400", rr.Code)
	}
	if fallback.callsN() != 0 {
		t.Fatalf("fallback called %d times for a non-retryable 4xx", fallback.callsN())
	}
}

// TestFailoverAtMostOnce: with two providers, each is attempted once. A loop
// that retries would multiply the caller's own retry budget.
func TestFailoverAtMostOnce(t *testing.T) {
	primary := newStub(t, false, func(w http.ResponseWriter, body string) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	fallback := newStub(t, false, func(w http.ResponseWriter, body string) {
		w.WriteHeader(http.StatusBadGateway)
	})
	a := newFallbackAdapter(t, primary.URL, fallback.URL)

	a.ServeHTTP(httptest.NewRecorder(), postJSON("/v1/embeddings", `{"model":"m","input":["x"]}`))

	if primary.callsN() != 1 || fallback.callsN() != 1 {
		t.Fatalf("primary=%d fallback=%d, want 1 each", primary.callsN(), fallback.callsN())
	}
}

// TestAllFailedComposesBody: when nothing serves the request the caller must
// learn each provider's status, never an empty success.
func TestAllFailedComposesBody(t *testing.T) {
	primary := newStub(t, false, func(w http.ResponseWriter, body string) {
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, `{"error":{"message":"boom"}}`)
	})
	fallback := newStub(t, false, func(w http.ResponseWriter, body string) {
		w.WriteHeader(http.StatusServiceUnavailable)
		io.WriteString(w, `{"error":{"message":"down"}}`)
	})
	a := newFallbackAdapter(t, primary.URL, fallback.URL)

	rr := httptest.NewRecorder()
	a.ServeHTTP(rr, postJSON("/v1/embeddings", `{"model":"m","input":["x"]}`))

	if rr.Code != http.StatusBadGateway {
		t.Fatalf("mixed failures should be 502, got %d", rr.Code)
	}
	var body struct {
		Error struct {
			Providers []struct {
				Name   string `json:"name"`
				Status int    `json:"status"`
			} `json:"providers"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("not JSON: %s", rr.Body.String())
	}
	if len(body.Error.Providers) != 2 {
		t.Fatalf("want both providers named, got %s", rr.Body.String())
	}
	if body.Error.Providers[0].Status != 500 || body.Error.Providers[1].Status != 503 {
		t.Fatalf("statuses lost: %+v", body.Error.Providers)
	}
}

// TestBoth429KeepsQuotaSignal: pacing depends on Retry-After, so a total quota
// exhaustion must reach the caller as 429 with the shortest hint, not a 502.
func TestBoth429KeepsQuotaSignal(t *testing.T) {
	primary := newStub(t, false, func(w http.ResponseWriter, body string) {
		w.Header().Set("Retry-After", "90")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	fallback := newStub(t, false, func(w http.ResponseWriter, body string) {
		w.Header().Set("Retry-After", "12")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	a := newFallbackAdapter(t, primary.URL, fallback.URL)

	rr := httptest.NewRecorder()
	a.ServeHTTP(rr, postJSON("/v1/embeddings", `{"model":"m","input":["x"]}`))

	if rr.Code != http.StatusTooManyRequests {
		t.Fatalf("status %d, want 429", rr.Code)
	}
	if got := rr.Header().Get("Retry-After"); got != "12" {
		t.Fatalf("Retry-After %q, want the shortest (12)", got)
	}
}

// TestSharedStatusIsPreserved: when every provider failed the same way, that
// status is the most informative answer and must survive.
func TestSharedStatusIsPreserved(t *testing.T) {
	mk := func() *providerStub {
		return newStub(t, false, func(w http.ResponseWriter, body string) {
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, `{"error":{"message":"bad key"}}`)
		})
	}
	a := newFallbackAdapter(t, mk().URL, mk().URL)
	rr := httptest.NewRecorder()
	a.ServeHTTP(rr, postJSON("/v1/embeddings", `{"model":"m","input":["x"]}`))
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("status %d, want 401 preserved for diagnosis", rr.Code)
	}
}

// TestUnhealthyPrimaryUsesFallbackDirectly: when the probe says the primary is
// down, the request should not spend its budget failing against it first.
func TestUnhealthyPrimaryUsesFallbackDirectly(t *testing.T) {
	primary := newStub(t, true, nil) // probe fails
	fallback := newStub(t, false, nil)
	a := newFallbackAdapter(t, primary.URL, fallback.URL)

	rr := httptest.NewRecorder()
	a.ServeHTTP(rr, postJSON("/v1/embeddings", `{"model":"m","input":["x"]}`))

	if rr.Code != http.StatusOK {
		t.Fatalf("status %d, want 200", rr.Code)
	}
	if primary.callsN() != 0 {
		t.Fatalf("primary was called %d times despite an unhealthy probe", primary.callsN())
	}
	if !strings.Contains(metricsOf(t, a), `grepai_adapter_degraded 1`) {
		t.Fatal("serving from the fallback must report degraded")
	}
}

// Test429CooldownSkipsProviderNextTime: a provider that said "come back in 90s"
// should not be tried first on the next request, or every request pays a
// failed attempt and the cooldown is decoration.
func Test429CooldownSkipsProviderNextTime(t *testing.T) {
	primary := newStub(t, false, func(w http.ResponseWriter, body string) {
		w.Header().Set("Retry-After", "90")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	fallback := newStub(t, false, nil)
	a := newFallbackAdapter(t, primary.URL, fallback.URL)

	a.ServeHTTP(httptest.NewRecorder(), postJSON("/v1/embeddings", `{"model":"m","input":["x"]}`))
	if primary.callsN() != 1 {
		t.Fatalf("first request should try the primary once, got %d", primary.callsN())
	}

	// Expire the probe cache: the primary now probes healthy again, so only the
	// cooldown can keep it from being tried first. Without this the test would
	// pass because the failure marked the probe unhealthy, which is a different
	// mechanism.
	a.cfg.ProbeTTL = 0

	// Second request must go straight to the fallback while the cooldown holds.
	a.ServeHTTP(httptest.NewRecorder(), postJSON("/v1/embeddings", `{"model":"m","input":["x"]}`))
	if primary.callsN() != 1 {
		t.Fatalf("primary retried during cooldown (%d calls)", primary.callsN())
	}
}

// TestNoProviderHealthyReturns503: with nothing to serve from, the caller must
// get a real error, not an empty 200.
func TestNoProviderHealthyReturns503(t *testing.T) {
	a := newFallbackAdapter(t, newStub(t, true, nil).URL, newStub(t, true, nil).URL)
	rr := httptest.NewRecorder()
	a.ServeHTTP(rr, postJSON("/v1/embeddings", `{"model":"m","input":["x"]}`))
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503", rr.Code)
	}
}

// TestSuccessfulBodyIsReadableAfterAttempt is a regression test for a real
// bug: the attempt context was cancelled when tryProvider returned, so
// reading the response body afterwards failed and a perfectly good provider
// answer surfaced as a 502. Every test passed because each stub response was
// small enough to be buffered by the transport before the cancel took effect,
// which is exactly why this test sends a body large enough to span reads and
// asserts the content, not just the status.
func TestSuccessfulBodyIsReadableAfterAttempt(t *testing.T) {
	// ~2 MiB of JSON, far larger than one read or the transport's buffer.
	big := strings.Repeat("a", 2<<20)
	primary := newStub(t, false, func(w http.ResponseWriter, body string) {
		io.WriteString(w, `{"object":"list","model":"primary-model","data":[{"embedding":"`+big+`"}]}`)
	})
	fallback := newStub(t, false, nil)
	a := newFallbackAdapter(t, primary.URL, fallback.URL)

	rr := httptest.NewRecorder()
	a.ServeHTTP(rr, postJSON("/v1/embeddings", `{"model":"client-name","input":["x"]}`))

	if rr.Code != http.StatusOK {
		t.Fatalf("status %d, want 200: %s", rr.Code, rr.Body.String()[:200])
	}
	if rr.Body.Len() < 2<<20 {
		t.Fatalf("body truncated: %d bytes", rr.Body.Len())
	}
	if !strings.Contains(rr.Body.String(), `"model":"client-name"`) {
		t.Fatal("model not restored in a large body")
	}
}
