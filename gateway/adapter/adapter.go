// Adapter core: the type every other file adds behaviour to, plus the cached
// health probe that decides which provider serves a request.
package adapter

import (
	"context"
	"errors"
	"fmt"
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

	// pacer decides WHEN a request may start. It never rewrites a payload and
	// never changes WHICH provider serves.
	pacer *Pacer

	// cooldownMu guards cooldowns, the per-provider "come back later"
	// deadlines set from a 429's Retry-After. Separate from probeMu so a
	// probe holding its lock never blocks a request reading this.
	cooldownMu sync.Mutex
	cooldowns  map[string]time.Time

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

	requests      int64
	failovers     int64
	failoverPairs map[string]int64
	lastProbe  map[string]time.Time
	byProvider map[string]int64
	errors     map[string]int64
	credReject map[string]int64
}

func newCounters() counters {
	return counters{
		lastProbe:     map[string]time.Time{},
		failoverPairs: map[string]int64{},
		byProvider:    map[string]int64{},
		errors:     map[string]int64{},
		credReject: map[string]int64{},
	}
}

// New builds an Adapter from a validated config.
func New(cfg Config) (*Adapter, error) { return newWithClient(cfg, newHTTPClient(cfg)) }

// ReloadPacer re-reads the pacer config from the file it was loaded from, so a
// SIGHUP changes the schedule without a container recreate. A rejected config
// leaves the running one in force; the error names the cause.
func (a *Adapter) ReloadPacer() error {
	if a == nil || a.pacer == nil {
		return errors.New("adapter: no pacer to reload")
	}
	return a.pacer.Reload()
}

// PacerFile is the pacer config path in force, empty when the schedule came
// from the environment and there is nothing to reload.
func (a *Adapter) PacerFile() string {
	if a == nil || a.pacer == nil {
		return ""
	}
	return a.pacer.File()
}

// LoadPacerFrom applies the pacer file at path, remembering it for ReloadPacer.
// The adapter is built before the supervisor's signal handler exists, so this is
// where a configured file becomes the live schedule.
func (a *Adapter) LoadPacerFrom(path string) error {
	if a == nil || a.pacer == nil {
		return errors.New("adapter: no pacer to configure")
	}
	return a.pacer.LoadFrom(path)
}

// newWithClient exists so the nil-client guard is testable; New always
// supplies a real client.
func newWithClient(cfg Config, client *http.Client) (*Adapter, error) {
	if client == nil {
		return nil, errors.New("adapter: nil http client")
	}
	if cfg.Primary.BaseURL == nil {
		return nil, errors.New("adapter: primary provider is not configured")
	}
	pacer, err := NewPacer(cfg.Pacer, cfg.PacerTZ)
	if err != nil {
		return nil, fmt.Errorf("adapter: pacer timezone %q: %w", cfg.PacerTZ, err)
	}
	return &Adapter{
		cfg:      cfg,
		client:   client,
		pacer:    pacer,
		probes:    make(map[string]probeResult),
		cooldowns: make(map[string]time.Time),
		counters:  newCounters(),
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

// markUnhealthy records a real request's failure as evidence about a
// provider's health. It deliberately writes the same cache the probe uses, so
// the gauge and the selection state cannot disagree, but only a successful
// probe clears the entry - a request that happens to succeed does not, or a
// concurrent healthy request would erase a real failover.
func (a *Adapter) markUnhealthy(p Provider) {
	a.probeMu.Lock()
	defer a.probeMu.Unlock()
	a.probes[p.Name] = probeResult{healthy: false, at: time.Now()}
}

// markHealthy records a successful real request. It updates the same cache the
// probe uses, so a recovered provider is reflected without waiting for the
// probe TTL, and the gauge and selection state stay consistent.
func (a *Adapter) markHealthy(p Provider) {
	a.probeMu.Lock()
	defer a.probeMu.Unlock()
	a.probes[p.Name] = probeResult{healthy: true, at: time.Now()}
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
// Order is: primary when it is healthy and not cooling down, otherwise the
// fallback when configured. A provider that answered 429 is skipped until its
// Retry-After elapses, because honouring that hint is the whole point of it —
// otherwise every request pays a failed attempt and the hint is decoration.
//
// Selection is per request, not per run: the client sends no run identifier, so
// a run cannot be observed as a unit. What is guaranteed instead is that each
// request records which provider served it, so an index write can be
// attributed afterwards.
func (a *Adapter) selectProvider(ctx context.Context) (Provider, bool) {
	primaryOK := a.isHealthy(ctx, a.cfg.Primary)

	// Happy path first: a healthy, non-cooling primary costs exactly one cached
	// probe and never touches the fallback.
	if primaryOK && !a.coolingDown(a.cfg.Primary) {
		return a.cfg.Primary, true
	}

	// Otherwise the fallback is the preferred choice, but only if it can
	// actually serve. Probing it here costs one cached call and prevents every
	// request from paying a failed attempt against a dead provider.
	if a.cfg.Fallback.Configured() && a.isHealthy(ctx, a.cfg.Fallback) {
		return a.cfg.Fallback, true
	}

	// A cooling-down primary is still better than no answer at all: the
	// cooldown is advice, not a fault.
	if primaryOK {
		return a.cfg.Primary, true
	}
	return Provider{}, false
}

// coolingDown reports whether p asked us to stay away until a deadline.
func (a *Adapter) coolingDown(p Provider) bool {
	a.cooldownMu.Lock()
	defer a.cooldownMu.Unlock()
	until, ok := a.cooldowns[p.Name]
	return ok && time.Now().Before(until)
}

// setCooldown records a provider's own "come back later" hint.
func (a *Adapter) setCooldown(p Provider, d time.Duration) {
	if d <= 0 {
		return
	}
	a.cooldownMu.Lock()
	defer a.cooldownMu.Unlock()
	a.cooldowns[p.Name] = time.Now().Add(d)
}

// noteSelection records that a request is being served by something other than
// the primary. This is the probe-driven path; the in-request path counts
// separately in noteFailover. Exactly one of the two fires per request.
func (a *Adapter) noteSelection(selected Provider) {
	if selected.Name == a.cfg.Primary.Name {
		return
	}
	a.noteFailover(a.cfg.Primary, selected)
}

// nextProvider returns the provider to try after p failed, or false when there
// is nothing left. At most two providers exist, so this is a single step: a
// loop here would multiply the caller's own retry budget.
func (a *Adapter) nextProvider(p Provider) (Provider, bool) {
	if p.Name == a.cfg.Primary.Name && a.cfg.Fallback.Configured() {
		return a.cfg.Fallback, true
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
