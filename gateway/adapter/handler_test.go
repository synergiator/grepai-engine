package adapter

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// TestEmbeddingsForwardedAndModelRewrittenBothWays pins the model contract:
// the provider receives its own model name, and the client gets back the name
// it asked for. Without both halves the per-provider model setting is dead
// configuration and the response name drifts into index metadata.
func TestEmbeddingsForwardedAndModelRewrittenBothWays(t *testing.T) {
	var seenModel string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		seenModel = body.Model
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"object":"list","model":"`+body.Model+`","data":[{"object":"embedding","index":0,"embedding":[0.01]}]}`)
	}))
	defer srv.Close()

	a := newTestAdapter(t, srv.URL)
	rr := httptest.NewRecorder()
	a.ServeHTTP(rr, postJSON("/v1/embeddings", `{"model":"client-name","input":["x"]}`))

	if seenModel != "provider-model" {
		t.Fatalf("outbound model %q, want provider-model", seenModel)
	}
	if !strings.Contains(rr.Body.String(), `"model":"client-name"`) {
		t.Fatalf("response model not restored: %s", rr.Body.String())
	}
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d", rr.Code)
	}
}

// TestLargeBodySurvivesIntact covers Review Focus 1: a real batch is ~386 KB
// and up to 2000 inputs. A cap below that would reject legitimate work.
func TestLargeBodySurvivesIntact(t *testing.T) {
	var got int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" { // the health probe
			w.WriteHeader(http.StatusOK)
			return
		}
		var body struct {
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("provider could not decode body: %v", err)
		}
		got = len(body.Input)
		io.WriteString(w, `{"object":"list","data":[]}`)
	}))
	defer srv.Close()

	a := newTestAdapter(t, srv.URL)
	inputs := make([]string, 2000)
	for i := range inputs {
		inputs[i] = strings.Repeat("x", 160)
	}
	payload, _ := json.Marshal(map[string]any{"model": "client-name", "input": inputs})
	if len(payload) < 300_000 {
		t.Fatalf("test payload too small to be meaningful: %d bytes", len(payload))
	}

	rr := httptest.NewRecorder()
	a.ServeHTTP(rr, postJSON("/v1/embeddings", string(payload)))
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body.String())
	}
	if got != 2000 {
		t.Fatalf("provider received %d inputs, want 2000", got)
	}
}

// Test429AndRetryAfterPassThroughUnchanged covers Review Focus 2. Pacing
// depends on this header, and flattening a 429 to a generic failure destroys
// the only machine-readable quota signal the provider gives.
func Test429AndRetryAfterPassThroughUnchanged(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("Retry-After", "42")
		w.WriteHeader(http.StatusTooManyRequests)
		io.WriteString(w, `{"error":{"message":"slow down"}}`)
	}))
	defer srv.Close()

	a := newTestAdapter(t, srv.URL)
	rr := httptest.NewRecorder()
	a.ServeHTTP(rr, postJSON("/v1/embeddings", `{"model":"client-name","input":["x"]}`))

	if rr.Code != http.StatusTooManyRequests {
		t.Fatalf("status %d, want 429", rr.Code)
	}
	if rr.Header().Get("Retry-After") != "42" {
		t.Fatalf("Retry-After lost: %q", rr.Header().Get("Retry-After"))
	}
}

// TestProviderRedirectIsNotFollowed covers Review Focus 3.
func TestProviderRedirectIsNotFollowed(t *testing.T) {
	var reachedLogin int
	login := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reachedLogin++
		io.WriteString(w, `{"logged_in":true}`)
	}))
	defer login.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			w.WriteHeader(http.StatusOK)
			return
		}
		http.Redirect(w, r, login.URL, http.StatusFound)
	}))
	defer srv.Close()

	a := newTestAdapter(t, srv.URL)
	rr := httptest.NewRecorder()
	a.ServeHTTP(rr, postJSON("/v1/embeddings", `{"model":"client-name","input":["x"]}`))

	if reachedLogin != 0 {
		t.Fatal("adapter followed the redirect to a login page")
	}
	if rr.Code >= 200 && rr.Code < 300 {
		t.Fatalf("redirect reported as success: %d", rr.Code)
	}
}

// TestNonRetryable4xxIsSurfacedNotFailedOver covers Review Focus 5: a
// malformed request fails identically everywhere, so retrying it wastes the
// budget and hides the caller's bug.
func TestNonRetryable4xxIsSurfacedNotFailedOver(t *testing.T) {
	var mu sync.Mutex
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			w.WriteHeader(http.StatusOK)
			return
		}
		mu.Lock()
		calls++
		mu.Unlock()
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"error":{"message":"bad input"}}`)
	}))
	defer srv.Close()

	a := newTestAdapter(t, srv.URL)
	rr := httptest.NewRecorder()
	a.ServeHTTP(rr, postJSON("/v1/embeddings", `{"model":"client-name","input":["x"]}`))

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400", rr.Code)
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 1 {
		t.Fatalf("provider called %d times; a 4xx must not be retried", calls)
	}
}

func TestUnsupportedRequests(t *testing.T) {
	a := newTestAdapter(t, "http://127.0.0.1:1")

	cases := []struct {
		name string
		req  *http.Request
		want int
	}{
		{"unknown path", httptest.NewRequest(http.MethodGet, "/nope", nil), http.StatusNotFound},
		{"non-POST embeddings", httptest.NewRequest(http.MethodGet, "/v1/embeddings", nil), http.StatusMethodNotAllowed},
		{"malformed JSON", postJSON("/v1/embeddings", `{`), http.StatusBadRequest},
	}
	for _, c := range cases {
		rr := httptest.NewRecorder()
		a.ServeHTTP(rr, c.req)
		if rr.Code != c.want {
			t.Errorf("%s: status %d, want %d", c.name, rr.Code, c.want)
		}
	}
}

func TestBodyOverCapIsRejected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("provider must not be called for an oversized body")
	}))
	defer srv.Close()

	a := newTestAdapter(t, srv.URL)
	a.cfg.MaxBody = 64
	rr := httptest.NewRecorder()
	a.ServeHTTP(rr, postJSON("/v1/embeddings", `{"model":"m","input":["`+strings.Repeat("x", 200)+`"]}`))
	if rr.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status %d, want 413", rr.Code)
	}
}

// TestModelsServedStaticallyFromConfig: /v1/models must not proxy to the
// provider. It is speculative surface, and a round trip would make model
// discovery depend on provider health.
func TestModelsServedStaticallyFromConfig(t *testing.T) {
	var providerCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		providerCalls++
	}))
	defer srv.Close()

	a := newTestAdapter(t, srv.URL)
	rr := httptest.NewRecorder()
	a.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/v1/models", nil))

	if rr.Code != http.StatusOK {
		t.Fatalf("status %d", rr.Code)
	}
	if !strings.Contains(rr.Body.String(), "provider-model") {
		t.Fatalf("models body missing configured model: %s", rr.Body.String())
	}
	if providerCalls != 0 {
		t.Fatal("/v1/models must not proxy to the provider")
	}
}

func TestInputAsStringAndArrayBothAccepted(t *testing.T) {
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			w.WriteHeader(http.StatusOK)
			return
		}
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		io.WriteString(w, `{"object":"list","data":[]}`)
	}))
	defer srv.Close()

	a := newTestAdapter(t, srv.URL)
	for _, in := range []string{
		`{"model":"m","input":"solo"}`,
		`{"model":"m","input":["a","b"]}`,
	} {
		rr := httptest.NewRecorder()
		a.ServeHTTP(rr, postJSON("/v1/embeddings", in))
		if rr.Code != http.StatusOK {
			t.Fatalf("input %s: status %d", in, rr.Code)
		}
	}
	if len(bodies) != 2 {
		t.Fatalf("provider got %d bodies, want 2", len(bodies))
	}
}

// TestUnhealthyProviderReturnsServiceUnavailable: with no provider to serve
// the request, the caller must get a real error, never an empty result that
// reads as "no matches".
func TestUnhealthyProviderReturnsServiceUnavailable(t *testing.T) {
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer dead.Close()

	a := newTestAdapter(t, dead.URL)
	rr := httptest.NewRecorder()
	a.ServeHTTP(rr, postJSON("/v1/embeddings", `{"model":"client-name","input":["x"]}`))
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503", rr.Code)
	}
}
