// Prometheus text exposition, hand-rolled in the same style as the existing
// gateway's metrics so the container exposes one consistent surface.
package adapter

import (
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
)

// writeMetrics emits the adapter's metrics in Prometheus text format.
//
// Provider names are validated against ^[a-z0-9_-]+$ in LoadConfig, which is
// why label values are written directly here: no value can contain a quote,
// backslash or newline, so there is nothing to escape.
func (a *Adapter) writeMetrics(w io.Writer) {
	a.counters.mu.Lock()
	requests := a.counters.requests
	failovers := a.counters.failovers
	byProvider := copyInt64Map(a.counters.byProvider)
	errs := copyInt64Map(a.counters.errors)
	credReject := copyInt64Map(a.counters.credReject)
	pairs := copyInt64Map(a.counters.failoverPairs)
	lastProbe := make(map[string]float64, len(a.counters.lastProbe))
	for k, v := range a.counters.lastProbe {
		lastProbe[k] = float64(v.Unix())
	}
	a.counters.mu.Unlock()

	degraded := 0
	if a.degraded() {
		degraded = 1
	}

	fmt.Fprintf(w, "# TYPE grepai_adapter_requests_total counter\ngrepai_adapter_requests_total %d\n", requests)
	fmt.Fprintf(w, "# TYPE grepai_adapter_failovers_total counter\ngrepai_adapter_failovers_total %d\n", failovers)
	// The labelled breakdown names both ends of the switch, so an operator can
	// tell "primary died" from "primary was rate limited".
	fmt.Fprintf(w, "# TYPE grepai_adapter_failovers_by_route_total counter\n")
	for _, k := range sortedKeys(pairs) {
		i := strings.Index(k, "->")
		if i < 0 {
			continue
		}
		fmt.Fprintf(w, "grepai_adapter_failovers_by_route_total{from=\"%s\",to=\"%s\"} %d\n", k[:i], k[i+2:], pairs[k])
	}
	fmt.Fprintf(w, "# TYPE grepai_adapter_degraded gauge\ngrepai_adapter_degraded %d\n", degraded)

	writeLabeled(w, "grepai_adapter_provider_requests_total", "counter", "provider", byProvider)
	writeLabeled(w, "grepai_adapter_provider_errors_total", "counter", "provider", errs)
	writeLabeled(w, "grepai_adapter_credential_rejected_total", "counter", "provider", credReject)
	writeLabeledF(w, "grepai_adapter_last_probe_timestamp_seconds", "gauge", "provider", lastProbe)
}

// writeLabeled writes one counter family keyed by a single label. Sorted so
// repeated scrapes are byte-stable and diffs mean something.
func writeLabeled(w io.Writer, name, typ, label string, values map[string]int64) {
	fmt.Fprintf(w, "# TYPE %s %s\n", name, typ)
	for _, k := range sortedKeys(values) {
		fmt.Fprintf(w, "%s{%s=\"%s\"} %d\n", name, label, k, values[k])
	}
}

func writeLabeledF(w io.Writer, name, typ, label string, values map[string]float64) {
	fmt.Fprintf(w, "# TYPE %s %s\n", name, typ)
	for _, k := range sortedKeys(values) {
		fmt.Fprintf(w, "%s{%s=\"%s\"} %.0f\n", name, label, k, values[k])
	}
}

func copyInt64Map(m map[string]int64) map[string]int64 {
	out := make(map[string]int64, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// handleMetrics serves the scrape endpoint.
func (a *Adapter) handleMetrics(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	a.writeMetrics(w)
}
