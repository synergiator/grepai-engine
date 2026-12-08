// The gateway is a deliberately small Ollama-compatible reverse proxy.
package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

type gateway struct {
	proxy                                      http.Handler
	admitted                                   chan struct{} // bounds both in-flight and waiting requests
	workers                                    chan struct{}
	interval, timeout                          time.Duration
	mu                                         sync.Mutex
	next                                       time.Time
	total, rejected, canceled, active, waiting atomic.Int64
	// Upstream outcome counters. These observe what the provider answered; they
	// never change it. 429 is counted separately because it is the only status
	// that carries a machine-readable "wait this long" hint, and it is the
	// signal a rate pacer needs. upstream_errors_total counts every 5xx and
	// 429, so a provider that degrades without saying "too many requests" is
	// still visible.
	upstream429    atomic.Int64
	upstreamErrors atomic.Int64
}

func newGateway(upstream string, rpm, concurrency, queue int, timeout time.Duration) (*gateway, error) {
	u, err := url.Parse(upstream)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("invalid upstream URL")
	}
	if rpm < 1 || concurrency < 1 || queue < 0 || timeout <= 0 {
		return nil, fmt.Errorf("invalid gateway limits")
	}
	g := &gateway{
		admitted: make(chan struct{}, concurrency+queue),
		workers:  make(chan struct{}, concurrency),
		interval: time.Minute / time.Duration(rpm),
		timeout:  timeout,
	}
	g.proxy = observe(g, httputil.NewSingleHostReverseProxy(u))
	return g, nil
}

// observe wraps the proxy so the provider's answer can be counted and logged
// without being altered. Returning the proxy's response untouched is the whole
// contract: a caller must see exactly what the provider sent, including 429 and
// its Retry-After. Anything else would hide the condition from grepai and make
// the counters describe a response nobody received.
func observe(g *gateway, inner http.Handler) http.Handler {
	// Count only requests the gateway actually paced. Model discovery and other
	// passthrough endpoints are not rate limited, so their failures belong to a
	// different question; counting them here would make the embedding counters
	// look like they moved when nothing embedding-related happened.
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/embed" && r.URL.Path != "/api/embeddings" {
			inner.ServeHTTP(w, r)
			return
		}
		rec := &statusRecorder{ResponseWriter: w}
		inner.ServeHTTP(rec, r)
		g.noteUpstream(r.URL.Path, rec.status, rec.Header().Get("Retry-After"))
	})
}

// statusRecorder remembers the status and headers the upstream produced while
// passing everything straight through.
type statusRecorder struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (s *statusRecorder) WriteHeader(code int) {
	if !s.wrote {
		s.status = code
		s.wrote = true
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	if !s.wrote {
		// An implicit 200: the handler wrote a body without calling WriteHeader.
		s.status = http.StatusOK
		s.wrote = true
	}
	return s.ResponseWriter.Write(b)
}

// noteUpstream records one completed paced request's outcome.
func (g *gateway) noteUpstream(path string, status int, retryAfter string) {
	switch {
	case status == http.StatusTooManyRequests:
		g.upstream429.Add(1)
		g.upstreamErrors.Add(1)
		// Logged at every occurrence, not sampled: a quota rejection is rare and
		// each one is evidence. Retry-After is included because it is the one
		// number that makes the line actionable, and its absence is itself worth
		// seeing ("provider rejected without saying when to come back").
		if retryAfter == "" {
			log.Printf("upstream 429 %s: provider rejected the request without Retry-After", path)
			return
		}
		log.Printf("upstream 429 %s: retry after %s", path, retryAfter)
	case status >= 500:
		g.upstreamErrors.Add(1)
		log.Printf("upstream %d %s", status, path)
	}
}

func (g *gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/metrics" {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		fmt.Fprintf(w, "# TYPE grepai_gateway_requests_total counter\ngrepai_gateway_requests_total %d\n# TYPE grepai_gateway_rejected_total counter\ngrepai_gateway_rejected_total %d\n# TYPE grepai_gateway_canceled_total counter\ngrepai_gateway_canceled_total %d\n# TYPE grepai_gateway_inflight gauge\ngrepai_gateway_inflight %d\n# TYPE grepai_gateway_waiting gauge\ngrepai_gateway_waiting %d\n# TYPE grepai_gateway_upstream_429_total counter\ngrepai_gateway_upstream_429_total %d\n# TYPE grepai_gateway_upstream_errors_total counter\ngrepai_gateway_upstream_errors_total %d\n", g.total.Load(), g.rejected.Load(), g.canceled.Load(), g.active.Load(), g.waiting.Load(), g.upstream429.Load(), g.upstreamErrors.Load())
		return
	}
	// Non-embedding endpoints, such as model discovery, are not rate limited.
	if r.URL.Path != "/api/embed" && r.URL.Path != "/api/embeddings" {
		g.proxy.ServeHTTP(w, r)
		return
	}
	g.total.Add(1)
	select {
	case g.admitted <- struct{}{}:
		defer func() { <-g.admitted }()
	default:
		g.rejected.Add(1)
		w.Header().Set("Retry-After", "1")
		http.Error(w, "embedding queue full", http.StatusServiceUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), g.timeout)
	defer cancel()
	g.waiting.Add(1)
	select {
	case g.workers <- struct{}{}:
	case <-ctx.Done():
		g.waiting.Add(-1)
		g.canceled.Add(1)
		http.Error(w, "embedding queue timeout or canceled", http.StatusServiceUnavailable)
		return
	}
	defer func() { <-g.workers }()
	// Reserve one globally spaced start time. Canceled reservations may leave a
	// harmless gap; they never result in a burst exceeding the configured rate.
	g.mu.Lock()
	now := time.Now()
	if g.next.Before(now) {
		g.next = now
	}
	at := g.next
	g.next = g.next.Add(g.interval)
	g.mu.Unlock()
	timer := time.NewTimer(time.Until(at))
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
		g.waiting.Add(-1)
		g.canceled.Add(1)
		http.Error(w, "embedding queue timeout or canceled", http.StatusServiceUnavailable)
		return
	}
	g.waiting.Add(-1)
	g.active.Add(1)
	defer g.active.Add(-1)
	// The queue timeout does not limit inference itself; upstream and client
	// cancellation remain governed by the original request context.
	g.proxy.ServeHTTP(w, r)
}

func intEnv(name string, fallback int) int {
	s := os.Getenv(name)
	if s == "" {
		return fallback
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		log.Fatalf("%s must be an integer", name)
	}
	return n
}
func env(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}
func main() {
	timeout, err := time.ParseDuration(env("GATEWAY_QUEUE_TIMEOUT", "30s"))
	if err != nil {
		log.Fatal(err)
	}
	g, err := newGateway(env("GATEWAY_UPSTREAM", "http://127.0.0.1:11434"), intEnv("GATEWAY_RPM", 60), intEnv("GATEWAY_CONCURRENCY", 2), intEnv("GATEWAY_QUEUE_SIZE", 128), timeout)
	if err != nil {
		log.Fatal(err)
	}
	srv := &http.Server{Addr: env("GATEWAY_LISTEN", "127.0.0.1:11435"), Handler: g, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal(err)
		}
	}()
	log.Printf("gateway listening on %s", srv.Addr)
	c := make(chan os.Signal, 1)
	signal.Notify(c, syscall.SIGINT, syscall.SIGTERM)
	<-c
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
}
