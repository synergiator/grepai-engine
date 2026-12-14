package indexer

import (
	"bufio"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// PassAttribution records which embedding provider served one repository pass.
//
// Why a diff of two scrapes rather than a per-run identifier: the grepai client
// sends no run identifier, so the adapter cannot observe a run as a unit and
// selects per request instead (see selectProvider in the adapter). The indexer
// is the one place a run IS observable - passes are serialized, one repository
// at a time - so it brackets its own pass with two reads of the adapter's
// cumulative per-provider counters and attributes the difference.
//
// The counters must not be reset instead: the adapter also serves live searches,
// so zeroing shared counters would both lose real traffic and race concurrent
// readers. A diff is read-only and safe beside live load.
//
// Mixed is an observation, not a fault. Both providers serve BAAI/bge-m3 at
// 1024 dims and measure cosine 0.999999, so a pass served by both is
// arithmetically safe and merely worth recording; the anti-goal was an
// UNRECORDED splice, not a mixed index.
type PassAttribution struct {
	// Known reports whether both scrapes succeeded. False means the split is
	// unknown (adapter unreachable, /metrics unparsable), which is deliberately
	// distinct from "single provider" - an observation failure must never be
	// read as a clean pass.
	Known bool
	// Providers is the number of requests each provider served during the
	// pass, keyed by the name the ADAPTER reports ("primary", "fallback").
	//
	// It is a map rather than two named fields on purpose: the adapter owns its
	// provider naming, and the indexer learning which name is "main" would
	// couple it to another process's config. Counting distinct providers needs
	// no such knowledge.
	Providers map[string]int64
}

// Total is the number of requests attributed to the pass.
func (p PassAttribution) Total() int64 {
	var n int64
	for _, v := range p.Providers {
		n += v
	}
	return n
}

// Mixed reports whether more than one provider served measurable work in the
// pass. This is the operator-facing question the criterion was rewritten to
// answer: not "which provider is primary", but "was this index assembled from
// more than one source".
func (p PassAttribution) Mixed() bool {
	served := 0
	for _, v := range p.Providers {
		if v > 0 {
			served++
		}
	}
	return served > 1
}

// providerCounts is one scrape of the adapter's cumulative counters.
type providerCounts map[string]int64

// metricsURL derives the adapter's /metrics endpoint from the embedder endpoint
// it already points at. The two live on the same listener by construction, so
// no extra configuration is introduced for an observation.
func metricsURL(embedderEndpoint string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(embedderEndpoint))
	if err != nil {
		return "", fmt.Errorf("parse embedder endpoint: %w", err)
	}
	if u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("embedder endpoint %q has no scheme or host", embedderEndpoint)
	}
	u.Path = "/metrics"
	u.RawQuery = ""
	return u.String(), nil
}

// scrapeProviders reads the per-provider request counters from the adapter.
//
// The timeout is short and the failure is returned rather than logged: this runs
// inside the reconcile loop, and a scrape that hangs would stall indexing for a
// measurement nobody asked to block on.
func scrapeProviders(ctx context.Context, client *http.Client, metricsURL string) (providerCounts, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, metricsURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("scrape %s: status %d", metricsURL, resp.StatusCode)
	}

	counts := providerCounts{}
	scanner := bufio.NewScanner(resp.Body)
	// The adapter's metric lines are short; a larger buffer only guards against
	// a future label set growing past the default token limit.
	scanner.Buffer(make([]byte, 0, 4096), 1<<20)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "grepai_adapter_provider_requests_total{") {
			continue
		}
		name, value, ok := parseProviderSample(line)
		if !ok {
			continue
		}
		counts[name] = value
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return counts, nil
}

// parseProviderSample reads one labelled sample of the form
//
//	grepai_adapter_provider_requests_total{provider="primary"} 172
func parseProviderSample(line string) (name string, value int64, ok bool) {
	open := strings.Index(line, "provider=\"")
	if open < 0 {
		return "", 0, false
	}
	rest := line[open+len("provider=\""):]
	end := strings.Index(rest, "\"")
	if end < 0 {
		return "", 0, false
	}
	name = rest[:end]
	fields := strings.Fields(rest[end:])
	if len(fields) < 2 {
		return "", 0, false
	}
	value, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil {
		return "", 0, false
	}
	return name, value, true
}

// attributePass diffs two counter snapshots to produce the pass attribution.
// A name absent from a snapshot counts as zero, so a provider that only appears
// mid-pass (the interesting case) is still attributed.
//
// A counter that went backwards means the process restarted mid-pass; the delta
// is then meaningless and must not be reported as a clean number.
func attributePass(before, after providerCounts) PassAttribution {
	delta := make(map[string]int64, len(after))
	for name, v := range after {
		d := v - before[name]
		if d < 0 {
			return PassAttribution{Known: false}
		}
		if d > 0 {
			delta[name] = d
		}
	}
	return PassAttribution{Known: true, Providers: delta}
}

// attributionScrapeClient is bounded on both ends: a connect that never
// completes and a body that never finishes are the two ways a scrape can stall
// the reconcile loop.
func attributionScrapeClient() *http.Client {
	return &http.Client{Timeout: 2 * time.Second}
}
