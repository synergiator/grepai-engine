package adapter

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMetricsExposePerProviderCounters(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			w.WriteHeader(http.StatusOK)
			return
		}
		io.WriteString(w, `{"object":"list","data":[]}`)
	}))
	defer srv.Close()

	a := newTestAdapter(t, srv.URL)
	a.ServeHTTP(httptest.NewRecorder(), postJSON("/v1/embeddings", `{"model":"m","input":["x"]}`))

	var buf bytes.Buffer
	a.writeMetrics(&buf)
	out := buf.String()

	for _, want := range []string{
		"grepai_adapter_requests_total",
		`grepai_adapter_provider_requests_total{provider="primary"} 1`,
		"grepai_adapter_degraded 0",
		"grepai_adapter_failovers_total",
		"grepai_adapter_credential_rejected_total",
		"grepai_adapter_last_probe_timestamp_seconds",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("metrics missing %q\n---\n%s", want, out)
		}
	}
}

// TestMetricsAreValidExpositionFormat checks the handful of rules a scrape
// relies on: every family has a TYPE line, and no line has a stray blank.
func TestMetricsAreValidExpositionFormat(t *testing.T) {
	a := newTestAdapter(t, "http://127.0.0.1:1")
	var buf bytes.Buffer
	a.writeMetrics(&buf)

	var families int
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			t.Fatal("blank line in exposition body")
		}
		if strings.HasPrefix(line, "# TYPE ") {
			families++
			continue
		}
		if !strings.Contains(line, " ") {
			t.Errorf("sample line has no value: %q", line)
		}
	}
	if families < 6 {
		t.Fatalf("only %d TYPE lines; expected the full family set", families)
	}
}

func TestHealthzReflectsReadiness(t *testing.T) {
	a := newTestAdapter(t, "http://127.0.0.1:1")
	rr := httptest.NewRecorder()
	a.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("/healthz: %d", rr.Code)
	}
}

// TestFailureBodyNamesProvidersAndStatuses pins the schema tests/ctx.sh reads:
// the provider's numeric status must survive, or the tool's diagnosis
// degrades to "search failed".
func TestFailureBodyNamesProvidersAndStatuses(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"error":{"message":"bad key"}}`)
	}))
	defer srv.Close()

	a := newTestAdapter(t, srv.URL)
	rr := httptest.NewRecorder()
	a.ServeHTTP(rr, postJSON("/v1/embeddings", `{"model":"m","input":["x"]}`))

	var body struct {
		Error struct {
			Message   string `json:"message"`
			Providers []struct {
				Name   string `json:"name"`
				Status int    `json:"status"`
				Error  string `json:"error"`
			} `json:"providers"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("failure body is not JSON: %s", rr.Body.String())
	}
	if len(body.Error.Providers) != 1 {
		t.Fatalf("want 1 provider failure, got %d: %s", len(body.Error.Providers), rr.Body.String())
	}
	if body.Error.Providers[0].Status != http.StatusUnauthorized {
		t.Fatalf("provider status not preserved: %+v", body.Error.Providers[0])
	}
	if body.Error.Providers[0].Name != "primary" {
		t.Fatalf("provider not named: %+v", body.Error.Providers[0])
	}
}

func TestCredentialRejectionIsCountedSeparately(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{}`)
	}))
	defer srv.Close()

	a := newTestAdapter(t, srv.URL)
	a.ServeHTTP(httptest.NewRecorder(), postJSON("/v1/embeddings", `{"model":"m","input":["x"]}`))

	var buf bytes.Buffer
	a.writeMetrics(&buf)
	if !strings.Contains(buf.String(), `grepai_adapter_credential_rejected_total{provider="primary"} 1`) {
		t.Fatalf("credential rejection not counted:\n%s", buf.String())
	}
}

// TestErrorsCounterCovers5xxAnd429 ensures a provider degrading without
// saying "too many requests" is still visible.
func TestErrorsCounterCovers5xxAnd429(t *testing.T) {
	a := newTestAdapter(t, "http://127.0.0.1:1")
	p := a.cfg.Primary
	a.noteRequest(p, http.StatusInternalServerError)
	a.noteRequest(p, http.StatusTooManyRequests)
	a.noteRequest(p, http.StatusUnauthorized)

	var buf bytes.Buffer
	a.writeMetrics(&buf)
	if !strings.Contains(buf.String(), `grepai_adapter_provider_errors_total{provider="primary"} 3`) {
		t.Fatalf("errors counter wrong:\n%s", buf.String())
	}
}

// TestDegradedGaugeReflectsProbeCache checks the gauge is derived, not sticky.
func TestDegradedGaugeReflectsProbeCache(t *testing.T) {
	unhealthy := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			if unhealthy {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusOK)
			return
		}
		io.WriteString(w, `{"object":"list","data":[]}`)
	}))
	defer srv.Close()

	a := newTestAdapter(t, srv.URL)
	a.cfg.ProbeTTL = 0 // expire immediately so each probe is live
	a.isHealthy(a.testContext(), a.cfg.Primary)

	var buf bytes.Buffer
	a.writeMetrics(&buf)
	if !strings.Contains(buf.String(), "grepai_adapter_degraded 1") {
		t.Fatalf("want degraded 1:\n%s", buf.String())
	}

	unhealthy = false
	a.isHealthy(a.testContext(), a.cfg.Primary)
	buf.Reset()
	a.writeMetrics(&buf)
	if !strings.Contains(buf.String(), "grepai_adapter_degraded 0") {
		t.Fatalf("want degraded 0 after recovery:\n%s", buf.String())
	}
}

func TestMetricsEndpointServed(t *testing.T) {
	a := newTestAdapter(t, "http://127.0.0.1:1")
	rr := httptest.NewRecorder()
	a.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d", rr.Code)
	}
	if ct := rr.Header().Get("Content-Type"); !strings.Contains(ct, "text/plain") {
		t.Fatalf("content type %q", ct)
	}
}
