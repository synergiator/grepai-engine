package adapter

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// TestProbeOnly200IsHealthy pins the health definition. 404 matters most: it
// is what a base-URL typo produces, and reporting that provider healthy would
// turn a misconfiguration into a confusing 404 for every embedding.
func TestProbeOnly200IsHealthy(t *testing.T) {
	for _, code := range []int{200, 401, 404, 302, 500, 503} {
		code := code
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(code)
		}))
		a := newTestAdapter(t, srv.URL)
		if got := a.probe(a.testContext(), a.cfg.Primary); got != (code == 200) {
			t.Errorf("status %d: healthy=%v, want %v", code, got, code == 200)
		}
		srv.Close()
	}
}

func TestProbeSendsBearerTokenOnlyWhenAuthenticated(t *testing.T) {
	var gotAuth string
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		w.WriteHeader(200)
	}))
	defer srv.Close()

	a := newTestAdapter(t, srv.URL)
	a.probe(a.testContext(), a.cfg.Primary)
	if gotAuth != "Bearer test-key" {
		t.Errorf("auth header %q, want bearer", gotAuth)
	}
	if gotPath != "/models" {
		t.Errorf("probe path %q, want /models", gotPath)
	}

	anon := Provider{Name: "anon", BaseURL: a.cfg.Primary.BaseURL, Model: "m", Authenticated: false}
	a.probe(a.testContext(), anon)
	if gotAuth != "" {
		t.Errorf("unauthenticated probe sent %q", gotAuth)
	}
}

func TestProbeCachePreventsSecondProbe(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(200)
	}))
	defer srv.Close()

	a := newTestAdapter(t, srv.URL)
	for i := 0; i < 4; i++ {
		a.isHealthy(a.testContext(), a.cfg.Primary)
	}
	if hits != 1 {
		t.Fatalf("probe hit %d times, want 1 (cache not consulted)", hits)
	}
}

func TestProbeCacheCachesFailuresToo(t *testing.T) {
	// A provider that is down must not be re-probed by every request: that is
	// the case where the probe cost is added to an already-failing request.
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(500)
	}))
	defer srv.Close()

	a := newTestAdapter(t, srv.URL)
	for i := 0; i < 3; i++ {
		a.isHealthy(a.testContext(), a.cfg.Primary)
	}
	if hits != 1 {
		t.Fatalf("failing probe hit %d times, want 1", hits)
	}
}

func TestProbeCacheExpires(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(200)
	}))
	defer srv.Close()

	a := newTestAdapter(t, srv.URL)
	a.cfg.ProbeTTL = time.Millisecond
	a.isHealthy(a.testContext(), a.cfg.Primary)
	time.Sleep(5 * time.Millisecond)
	a.isHealthy(a.testContext(), a.cfg.Primary)
	if hits != 2 {
		t.Fatalf("probe hits %d, want 2 after expiry", hits)
	}
}

// TestConcurrentColdProbeIsSingleFlight is the one a naive implementation
// passes -race on while providing nothing: lock, check, unlock, probe, store
// lets every concurrent caller probe.
func TestConcurrentColdProbeIsSingleFlight(t *testing.T) {
	var mu sync.Mutex
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		time.Sleep(50 * time.Millisecond)
		w.WriteHeader(200)
	}))
	defer srv.Close()

	a := newTestAdapter(t, srv.URL)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a.isHealthy(a.testContext(), a.cfg.Primary)
		}()
	}
	wg.Wait()

	mu.Lock()
	defer mu.Unlock()
	if hits != 1 {
		t.Fatalf("8 concurrent cold calls caused %d probes, want 1", hits)
	}
}

// TestDegradedSetFromProbeNotPerRequest pins the anti-race rule: a request
// that happens to succeed must not erase the fact that the primary is
// unhealthy, or a real failover becomes invisible.
func TestDegradedSetFromProbeNotPerRequest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
	}))
	defer srv.Close()

	a := newTestAdapter(t, srv.URL)
	if a.degraded() {
		t.Fatal("a fresh adapter must not start degraded")
	}
	a.isHealthy(a.testContext(), a.cfg.Primary)
	if !a.degraded() {
		t.Fatal("want degraded after a failing probe")
	}
	a.noteRequest(a.cfg.Primary, 200)
	if !a.degraded() {
		t.Fatal("a healthy request must not clear degraded")
	}

	// Only a successful probe clears it.
	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
	}))
	defer healthy.Close()
	a2 := newTestAdapter(t, healthy.URL)
	a2.isHealthy(a2.testContext(), a2.cfg.Primary)
	if a2.degraded() {
		t.Fatal("healthy probe must not report degraded")
	}
}

func TestSelectProviderStageOneReturnsPrimary(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
	}))
	defer srv.Close()

	a := newTestAdapter(t, srv.URL)
	p, ok := a.selectProvider(a.testContext())
	if !ok {
		t.Fatal("healthy primary not selected")
	}
	if p.Name != "primary" {
		t.Fatalf("selected %q, want primary", p.Name)
	}
}

func TestSelectProviderReportsNothingWhenPrimaryUnhealthyAndNoFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
	}))
	defer srv.Close()

	a := newTestAdapter(t, srv.URL)
	if _, ok := a.selectProvider(a.testContext()); ok {
		t.Fatal("must not select an unhealthy primary with no fallback configured")
	}
}

func TestNewRejectsNilClient(t *testing.T) {
	cfg, err := LoadConfig(mapGetenv(validPrimaryEnv()))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := newWithClient(cfg, nil); err == nil {
		t.Fatal("nil client must be rejected")
	}
}

// TestClientDoesNotFollowRedirects guards Review Focus 3 at the client level:
// a followed POST becomes a bodyless GET, and a followed probe reports a
// broken provider healthy.
func TestClientDoesNotFollowRedirects(t *testing.T) {
	cfg, _ := LoadConfig(mapGetenv(validPrimaryEnv()))
	c := newHTTPClient(cfg)
	resp, err := c.Get("http://127.0.0.1:1/")
	if err == nil {
		resp.Body.Close()
	}
	// The behaviour that matters is the CheckRedirect policy, asserted
	// directly because a live redirect target would need two servers.
	if c.CheckRedirect == nil {
		t.Fatal("client must define CheckRedirect")
	}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	if err := c.CheckRedirect(req, nil); err != http.ErrUseLastResponse {
		t.Fatalf("CheckRedirect must stop redirects, got %v", err)
	}
}
