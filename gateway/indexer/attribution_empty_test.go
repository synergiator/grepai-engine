package indexer

import (
	"strings"
	"testing"
)

// A pass can complete without embedding anything (nothing changed, or the whole
// tree was already indexed). That is a real state, and it must be
// distinguishable in the log from "measured and served by one provider":
// printing "attribution={} mixed=false" reads as a clean measured pass and looks
// identical to one where a splice was ruled out.
//
// Break it catches: the empty-attribution case rendered as a measured clean run.
func TestLogDistinguishesAnEmptyPassFromACleanOne(t *testing.T) {
	empty := attributionLogField(ReconcileResult{
		Indexed:     true,
		Attribution: PassAttribution{Known: true, Providers: map[string]int64{}},
	})
	if strings.Contains(empty, "mixed=false") {
		t.Fatalf("an empty pass rendered as a clean measured pass: %q", empty)
	}
	if !strings.Contains(empty, "no-embeds") && !strings.Contains(empty, "empty") {
		t.Fatalf("an empty pass did not say so: %q", empty)
	}

	clean := attributionLogField(ReconcileResult{
		Indexed:     true,
		Attribution: PassAttribution{Known: true, Providers: map[string]int64{"primary": 3}},
	})
	if !strings.Contains(clean, "mixed=false") {
		t.Fatalf("a genuinely clean pass must still read mixed=false: %q", clean)
	}
}
