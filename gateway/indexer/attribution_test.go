package indexer

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
)

// adapterMetrics serves a /metrics body that the test controls between calls.
// Real HTTP is used on purpose: attribution crosses a PROCESS boundary (the
// adapter is its own supervisord program), so an in-process double would prove
// nothing about the path that actually runs.
type adapterMetrics struct {
	*httptest.Server

	mu     sync.Mutex
	scrape int
	// bodies are returned in order, one per scrape; the last one repeats.
	bodies []string
}

func newAdapterMetrics(t *testing.T, bodies ...string) *adapterMetrics {
	t.Helper()
	m := &adapterMetrics{bodies: bodies}
	m.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		i := m.scrape
		if i >= len(m.bodies) {
			i = len(m.bodies) - 1
		}
		body := m.bodies[i]
		m.scrape++
		m.mu.Unlock()
		fmt.Fprint(w, body)
	}))
	t.Cleanup(m.Close)
	return m
}

func (m *adapterMetrics) scrapes() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.scrape
}

// attributionIndexer builds an indexer whose embedder endpoint is the metrics
// server above, which is how the real deployment is wired (the adapter is the
// embedder endpoint, and its /metrics sits beside /v1).
func attributionIndexer(t *testing.T, root string, adapter *adapterMetrics) *Indexer {
	t.Helper()
	ix, _ := newTestIndexer(t, root, ModeAuto)
	ix.cfg.Embedder.Endpoint = adapter.URL + "/v1"
	return ix
}

const metricsPrimaryOnly = `# TYPE grepai_adapter_provider_requests_total counter
grepai_adapter_provider_requests_total{provider="primary"} 10
grepai_adapter_provider_requests_total{provider="fallback"} 0
`

// A genuinely MIXED pass: primary rose by 2 and fallback by 4 BETWEEN the two
// scrapes, i.e. the pass itself was served by both. Absolute values are
// cumulative for the whole process, so only the DIFF says anything about the
// pass - reading the raw numbers would call this "10 primary" and hide the
// splice entirely.
const metricsAfterMixedPass = `# TYPE grepai_adapter_provider_requests_total counter
grepai_adapter_provider_requests_total{provider="primary"} 12
grepai_adapter_provider_requests_total{provider="fallback"} 4
`

// A pass served entirely by the primary: both endpoints of the diff are primary.
const metricsAfterPrimaryOnlyPass = `# TYPE grepai_adapter_provider_requests_total counter
grepai_adapter_provider_requests_total{provider="primary"} 12
grepai_adapter_provider_requests_total{provider="fallback"} 0
`

// TestPassRecordsWhichProviderServedIt is the rewritten criterion: the indexer
// must record, per pass, whether one provider or more than one served it.
//
// The break it catches: a pass whose provider split is never captured, so a
// genuinely mixed index reports as single-provider and the operator cannot tell
// "all fhgenie" from "fhgenie then ionos mid-pass".
//
// Attribution is a DIFF of two monotonic scrapes taken around the pass, not a
// reset: the adapter also serves live searches, so resetting shared counters
// would lose real traffic and race concurrent readers.
func TestPassRecordsWhichProviderServedIt(t *testing.T) {
	root := t.TempDir()
	mkRepo(t, filepath.Join(root, "one"))

	adapter := newAdapterMetrics(t, metricsPrimaryOnly, metricsAfterMixedPass)
	ix := attributionIndexer(t, root, adapter)

	res, err := ix.Reconcile(context.Background())
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if !res.Indexed {
		t.Fatalf("expected the pass to run, got %+v", res)
	}
	if adapter.scrapes() < 2 {
		t.Fatalf("adapter scraped %d times, want at least 2 (before and after the pass)", adapter.scrapes())
	}
	if !res.Attribution.Mixed() {
		t.Fatalf("pass served by both providers reported Mixed()=false: %+v", res.Attribution)
	}
	// 2 primary and 4 fallback DURING the pass (12-10 and 4-0), not the
	// cumulative 12/4: the pass is the unit that is being attributed.
	if got := res.Attribution.Providers["primary"]; got != 2 {
		t.Fatalf("primary delta = %d, want 2 (the pass delta, not the cumulative 12)", got)
	}
	if got := res.Attribution.Providers["fallback"]; got != 4 {
		t.Fatalf("fallback delta = %d, want 4 (the pass delta, not the cumulative 4 total)", got)
	}
}

// A single-provider pass must NOT be flagged mixed, or the signal is noise and
// gets ignored. Both directions are asserted for that reason.
func TestSingleProviderPassIsNotMixed(t *testing.T) {
	root := t.TempDir()
	mkRepo(t, filepath.Join(root, "one"))

	adapter := newAdapterMetrics(t, metricsPrimaryOnly, metricsAfterPrimaryOnlyPass)
	ix := attributionIndexer(t, root, adapter)

	res, err := ix.Reconcile(context.Background())
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if res.Attribution.Mixed() {
		t.Fatalf("single-provider pass reported Mixed()=true: %+v", res.Attribution)
	}
}

// A counter that went BACKWARDS means the adapter restarted mid-pass, so the
// two scrapes describe different processes and their difference is meaningless.
// The attribution must then be UNKNOWN, not a plausible-looking number: this is
// the one way a restart could silently launder a splice into a clean reading.
func TestAttributionIsUnknownWhenTheAdapterRestartsMidPass(t *testing.T) {
	root := t.TempDir()
	mkRepo(t, filepath.Join(root, "one"))

	before := `# TYPE grepai_adapter_provider_requests_total counter
grepai_adapter_provider_requests_total{provider="primary"} 40
grepai_adapter_provider_requests_total{provider="fallback"} 9
`
	after := `# TYPE grepai_adapter_provider_requests_total counter
grepai_adapter_provider_requests_total{provider="primary"} 2
grepai_adapter_provider_requests_total{provider="fallback"} 0
`
	adapter := newAdapterMetrics(t, before, after)
	ix := attributionIndexer(t, root, adapter)

	res, err := ix.Reconcile(context.Background())
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if res.Attribution.Known {
		t.Fatalf("counters went backwards (restart) but attribution reported Known=true: %+v", res.Attribution)
	}
	if res.Attribution.Mixed() {
		t.Fatalf("an unknown attribution claimed Mixed()=true: %+v", res.Attribution)
	}
	if res.Attribution.Total() != 0 {
		t.Fatalf("an unknown attribution claimed %d requests: %+v", res.Attribution.Total(), res.Attribution)
	}
}

// The adapter being unreachable must not fail or stall the pass: attribution is
// an observation, and an index that built correctly should not be discarded
// because a metrics scrape failed.
func TestAttributionScrapeFailureDoesNotFailAPass(t *testing.T) {
	root := t.TempDir()
	mkRepo(t, filepath.Join(root, "one"))

	ix, _ := newTestIndexer(t, root, ModeAuto)
	ix.cfg.Embedder.Endpoint = "http://127.0.0.1:1/v1" // nothing listening

	res, err := ix.Reconcile(context.Background())
	if err != nil {
		t.Fatalf("a failed attribution scrape failed the pass: %v", err)
	}
	if !res.Indexed {
		t.Fatalf("pass did not run: %+v", res)
	}
	if res.Attribution.Known {
		t.Fatalf("attribution reported Known=true with no reachable adapter: %+v", res.Attribution)
	}
}
