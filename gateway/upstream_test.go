package main

import (
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// captureLog redirects the standard logger for the duration of a test and
// returns everything written to it. The counters are also asserted, but the
// point of this feature is that a human can SEE the rejection in the log, so
// the log line itself is part of the contract.
func captureLog(t *testing.T) func() string {
	t.Helper()
	var sb strings.Builder
	prevOut := log.Writer()
	prevFlags := log.Flags()
	log.SetOutput(&sb)
	log.SetFlags(0)
	return func() string {
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
		return sb.String()
	}
}

// upstream429 answers every embedding with a 429 and a Retry-After, standing in
// for a provider quota rejection. The gateway must not swallow it.
func upstream429(retryAfter string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if retryAfter != "" {
			w.Header().Set("Retry-After", retryAfter)
		}
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":"rate limited"}`)
	}))
}

func TestUpstream429IsCounted(t *testing.T) {
	up := upstream429("7")
	defer up.Close()
	g, err := newGateway(up.URL, 6000, 1, 1, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	s := httptest.NewServer(g)
	defer s.Close()

	resp, err := http.Post(s.URL+"/api/embed", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	// The client still gets the provider's own answer: the gateway observes
	// status codes, it does not rewrite them.
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("gateway rewrote the provider status: got %d, want 429", resp.StatusCode)
	}
	if got := resp.Header.Get("Retry-After"); got != "7" {
		t.Fatalf("gateway dropped Retry-After: got %q", got)
	}
	if got := g.upstream429.Load(); got != 1 {
		t.Fatalf("upstream 429 not counted: %d", got)
	}

	resp2, err := http.Get(s.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	b, _ := io.ReadAll(resp2.Body)
	for _, want := range []string{
		"grepai_gateway_upstream_429_total 1",
		"grepai_gateway_upstream_errors_total 1",
	} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("metrics missing %q:\n%s", want, b)
		}
	}
}

func TestUpstream429IsLoggedWithDetail(t *testing.T) {
	up := upstream429("13")
	defer up.Close()
	g, _ := newGateway(up.URL, 6000, 1, 1, time.Second)
	s := httptest.NewServer(g)
	defer s.Close()

	done := captureLog(t)
	resp, err := http.Post(s.URL+"/api/embed", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	out := done()

	if !strings.Contains(out, "429") {
		t.Fatalf("429 was not logged:\n%s", out)
	}
	// The retry hint is what makes the line actionable: it says how long the
	// provider wants us to wait, which is the number a pacer needs.
	if !strings.Contains(out, "13") {
		t.Fatalf("log line does not carry Retry-After:\n%s", out)
	}
	if !strings.Contains(out, "/api/embed") {
		t.Fatalf("log line does not name the path:\n%s", out)
	}
}

func TestUpstream429WithoutRetryAfterStillCounts(t *testing.T) {
	// A provider is not obliged to send Retry-After. Absence must not turn into
	// a parse failure or a dropped counter.
	up := upstream429("")
	defer up.Close()
	g, _ := newGateway(up.URL, 6000, 1, 1, time.Second)
	s := httptest.NewServer(g)
	defer s.Close()

	resp, err := http.Post(s.URL+"/api/embed", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got := g.upstream429.Load(); got != 1 {
		t.Fatalf("429 without Retry-After not counted: %d", got)
	}
}

func TestUpstream5xxIsCountedButNotAs429(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer up.Close()
	g, _ := newGateway(up.URL, 6000, 1, 1, time.Second)
	s := httptest.NewServer(g)
	defer s.Close()

	resp, err := http.Post(s.URL+"/api/embed", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got := g.upstream429.Load(); got != 0 {
		t.Fatalf("a 502 was counted as a 429: %d", got)
	}
	if got := g.upstreamErrors.Load(); got != 1 {
		t.Fatalf("502 not counted as an upstream error: %d", got)
	}
}

func TestHealthyResponseCountsNothing(t *testing.T) {
	// Guards against a rule so loose that every response is an error. Without
	// this the tests above would pass on a gateway that counts unconditionally.
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer up.Close()
	g, _ := newGateway(up.URL, 6000, 1, 1, time.Second)
	s := httptest.NewServer(g)
	defer s.Close()

	resp, err := http.Post(s.URL+"/api/embed", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if a, b := g.upstream429.Load(), g.upstreamErrors.Load(); a != 0 || b != 0 {
		t.Fatalf("200 counted as an error: 429=%d errors=%d", a, b)
	}
}

func TestNonEmbeddingPathIsNotCounted(t *testing.T) {
	// Model discovery and other passthrough paths are not rate limited and must
	// not inflate the embedding error counters.
	up := upstream429("1")
	defer up.Close()
	g, _ := newGateway(up.URL, 6000, 1, 1, time.Second)
	s := httptest.NewServer(g)
	defer s.Close()

	resp, err := http.Get(s.URL + "/api/tags")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got := g.upstream429.Load(); got != 0 {
		t.Fatalf("429 on a non-embedding path was counted: %d", got)
	}
}

// main_test.go already covers proxying and the queue. This file adds the
// 429/upstream-error visibility the pacer work depends on.

func TestMain(m *testing.M) {
	// Ensure no test leaks a custom log sink into another.
	log.SetOutput(os.Stderr)
	os.Exit(m.Run())
}
