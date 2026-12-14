package indexer

import (
	"strings"
	"testing"
)

// The log line is how a running indexer reports a splice to whoever reads the
// logs, so it has to name the providers AND say whether the pass was mixed.
//
// Break it catches: a log line that always says mixed=false, or prints only the
// provider names without the split's meaning - both let a genuinely mixed pass
// read as clean.
func TestAttributionLogFieldNamesTheSplit(t *testing.T) {
	res := ReconcileResult{
		Indexed: true,
		Attribution: PassAttribution{
			Known:     true,
			Providers: map[string]int64{"primary": 2, "fallback": 4},
		},
	}
	got := attributionLogField(res)
	if !strings.Contains(got, "mixed=true") {
		t.Fatalf("mixed pass logged without mixed=true: %q", got)
	}
	if !strings.Contains(got, "primary:2") || !strings.Contains(got, "fallback:4") {
		t.Fatalf("log field lost the per-provider split: %q", got)
	}
}

// An unmeasured pass must SAY it is unmeasured. Printing nothing makes
// "attribution failed" indistinguishable from "no pass ran", and that silence is
// what hides the case this item exists to surface.
func TestAttributionLogFieldReportsUnknown(t *testing.T) {
	res := ReconcileResult{Indexed: true, Attribution: PassAttribution{Known: false}}
	if got := attributionLogField(res); !strings.Contains(got, "unknown") {
		t.Fatalf("unmeasured pass logged as %q, want it to report unknown", got)
	}

	// A reconcile that ran no pass says nothing about providers, which is
	// correct: there is no pass to attribute.
	if got := attributionLogField(ReconcileResult{Indexed: false}); got != "" {
		t.Fatalf("no-pass reconcile logged %q, want empty", got)
	}
}

// A single-provider pass must not be logged as mixed, or the flag is noise.
func TestAttributionLogFieldSingleProviderIsNotMixed(t *testing.T) {
	res := ReconcileResult{
		Indexed:     true,
		Attribution: PassAttribution{Known: true, Providers: map[string]int64{"primary": 6}},
	}
	if got := attributionLogField(res); strings.Contains(got, "mixed=true") {
		t.Fatalf("single-provider pass logged as mixed: %q", got)
	}
}
