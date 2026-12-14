package indexer

import (
	"context"
	"path/filepath"
	"testing"
)

// Recording an attribution that nothing can read is the same defect as not
// recording it: the operator asks "was this index assembled from more than one
// provider" and gets silence. So the pass's attribution must be visible on the
// status surface, which is what a human or a script actually queries.
//
// Break it catches: attribution computed into the reconcile result and dropped,
// so /status reports a healthy single-provider index after a real splice.
func TestStatusReportsTheLastPassAttribution(t *testing.T) {
	root := t.TempDir()
	mkRepo(t, filepath.Join(root, "one"))

	adapter := newAdapterMetrics(t, metricsPrimaryOnly, metricsAfterMixedPass)
	ix := attributionIndexer(t, root, adapter)

	if _, err := ix.Reconcile(context.Background()); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	st := ix.Status()
	if !st.Attribution.Known {
		t.Fatalf("status attribution reported Known=false after a successful scrape: %+v", st.Attribution)
	}
	if !st.Attribution.Mixed() {
		t.Fatalf("status attribution lost the mixed pass: %+v", st.Attribution)
	}
}

// A pass that could not be attributed must read as UNKNOWN on the status
// surface, not as a clean single-provider pass. Silence and "all primary" look
// identical to an operator otherwise, and only one of them is good news.
func TestStatusReportsUnknownAttributionAsUnknown(t *testing.T) {
	root := t.TempDir()
	mkRepo(t, filepath.Join(root, "one"))

	ix, _ := newTestIndexer(t, root, ModeAuto)
	ix.cfg.Embedder.Endpoint = "http://127.0.0.1:1/v1"

	if _, err := ix.Reconcile(context.Background()); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	if st := ix.Status(); st.Attribution.Known {
		t.Fatalf("unreachable adapter produced Known=true on status: %+v", st.Attribution)
	}
}

// A reconcile that runs NO pass must not erase the previous pass's attribution:
// "nothing changed" says nothing about which provider built the index, and
// clearing it would turn a known mixed index into an unknown one on the next
// no-op tick.
func TestNoOpReconcilePreservesTheLastAttribution(t *testing.T) {
	root := t.TempDir()
	mkRepo(t, filepath.Join(root, "one"))

	adapter := newAdapterMetrics(t, metricsPrimaryOnly, metricsAfterMixedPass)
	ix := attributionIndexer(t, root, adapter)

	if _, err := ix.Reconcile(context.Background()); err != nil {
		t.Fatalf("first Reconcile: %v", err)
	}
	first := ix.Status().Attribution
	if !first.Mixed() {
		t.Fatalf("precondition: expected a mixed pass, got %+v", first)
	}

	// Second reconcile: the tree is unchanged, so no pass runs.
	res, err := ix.Reconcile(context.Background())
	if err != nil {
		t.Fatalf("second Reconcile: %v", err)
	}
	if res.Indexed {
		t.Fatalf("precondition: expected no pass on an unchanged tree, got %+v", res)
	}
	if got := ix.Status().Attribution; !got.Mixed() || !got.Known {
		t.Fatalf("a no-op reconcile erased the last pass attribution: %+v", got)
	}
}
