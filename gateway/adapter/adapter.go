// Adapter core: the type every other file adds behaviour to, plus the cached
// health probe that decides which provider serves a request.
package adapter

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"
	"time"
)

// Adapter serves the OpenAI-compatible surface and owns provider selection.
type Adapter struct {
	cfg    Config
	client *http.Client

	// probeMu serialises probes. The HTTP call happens while holding it, on
	// purpose: a lock that only guards the cache read lets every concurrent
	// caller miss and probe, which passes -race and defeats the cache.
	probeMu sync.Mutex
	probes  map[string]probeResult

	counters counters
}

// probeResult is one cached health observation.
type probeResult struct {
	healthy bool
	at      time.Time
}

// counters holds the request and outcome tallies exposed on /metrics.
type counters struct {
	mu sync.Mutex

	requests   int64
	failovers  int64
	lastProbe  map[string]time.Time
	byProvider map[string]int64
	errors     map[string]int64
	credReject map[string]int64
}

func newCounters() counters {
	return counters{
		lastProbe:  map[string]time.Time{},
		byProvider: map[string]int64{},
		errors:     map[string]int64{},
		credReject: map[string]int64{},
	}
}

// New builds an Adapter from a validated config.
func New(cfg Config) (*Adapter, error) { return newWithClient(cfg, newHTTPClient(cfg)) }

// newWithClient exists so the nil-client guard is testable; New always
// supplies a real client.
func newWithClient(cfg Config, client *http.Client) (*Adapter, error) {
	if client == nil {
		return nil, errors.New("adapter: nil http client")
	}
	if cfg.Primary.BaseURL == nil {
		return nil, errors.New("adapter: primary provider is not configured")
	}
	return &Adapter{
		cfg:      cfg,
		client:   client,
		probes:   make(map[string]probeResult),
		counters: newCounters(),
	}, nil
}

// newHTTPClient builds the provider client. Redirects are not followed: Go
// converts a redirected POST into a bodyless GET, so following would send an
// empty embeddings request, and a followed probe could report a login page as
// a healthy provider.
func newHTTPClient(cfg Config) *http.Client {
	dialer := &net.Dialer{Timeout: cfg.DialTimeout, KeepAlive: 30 * time.Second}
	return &http.Client{
		Transport: &http.Transport{
			DialContext:         dialer.DialContext,
			MaxIdleConns:        16,
			MaxIdleConnsPerHost: 8,
			IdleConnTimeout:     90 * time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// probe performs one uncached health check. Health is exactly HTTP 200.
// 401 is a credential fault, 404 is a base-URL typo, 3xx is a misdirected
// endpoint and a transport error is unreachable; all are unhealthy, and the
// caller distinguishes them from the log line rather than from this bool.
func (a *Adapter) probe(ctx context.Context, p Provider) bool {
	if !p.Configured() {
		return false
	}
	u := *p.BaseURL
	u.Path = singleJoin(u.Path, "/models")
	u.RawQuery = ""

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return false
	}
	if p.Authenticated {
		req.Header.Set("Authorization", "Bearer "+p.APIKey)
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	// Drain a bounded amount so the connection can be reused.
	_, _ = io.CopyN(io.Discard, resp.Body, 4096)
	return resp.StatusCode == http.StatusOK
}

// isHealthy returns the cached probe result for p, probing when the cache is
// cold or expired. Failures are cached too: a provider that is down must not
// be re-probed by every request, because the probe cost would be added to an
// already-failing request.
func (a *Adapter) isHealthy(ctx context.Context, p Provider) bool {
	if !p.Configured() {
		return false
	}

	a.probeMu.Lock()
	defer a.probeMu.Unlock()

	if r, ok := a.probes[p.Name]; ok && time.Since(r.at) < a.cfg.ProbeTTL {
		return r.healthy
	}

	healthy := a.probe(ctx, p)
	a.probes[p.Name] = probeResult{healthy: healthy, at: time.Now()}

	a.counters.mu.Lock()
	a.counters.lastProbe[p.Name] = time.Now()
	a.counters.mu.Unlock()

	return healthy
}

// degraded reports whether the primary's cached state is unhealthy. It is
// derived from the probe cache rather than set per request: a per-request
// gauge is racy and lets a concurrent healthy request erase a real failover.
func (a *Adapter) degraded() bool {
	a.probeMu.Lock()
	defer a.probeMu.Unlock()
	r, ok := a.probes[a.cfg.Primary.Name]
	if !ok {
		return false
	}
	return !r.healthy
}

// selectProvider chooses the provider for one request.
//
// Stage 1 returns the primary when it is healthy. The fallback branch lands in
// Stage 2; the shape is here so the selection logic has one home.
func (a *Adapter) selectProvider(ctx context.Context) (Provider, bool) {
	if a.isHealthy(ctx, a.cfg.Primary) {
		return a.cfg.Primary, true
	}
	return Provider{}, false
}

// noteRequest records one completed request outcome.
func (a *Adapter) noteRequest(p Provider, status int) {
	a.counters.mu.Lock()
	defer a.counters.mu.Unlock()
	a.counters.requests++
	a.counters.byProvider[p.Name]++
	switch {
	case status == http.StatusUnauthorized:
		a.counters.credReject[p.Name]++
		a.counters.errors[p.Name]++
	case status == http.StatusTooManyRequests || status >= 500:
		a.counters.errors[p.Name]++
	}
}

// singleJoin appends a path segment to a base path without doubling slashes.
func singleJoin(base, seg string) string {
	switch {
	case base == "" || base == "/":
		return seg
	case len(base) > 0 && base[len(base)-1] == '/':
		return base[:len(base)-1] + seg
	default:
		return base + seg
	}
}
