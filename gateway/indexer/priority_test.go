package indexer

import (
	"os"
	"path/filepath"
	"testing"
)

// TestPrioritiseMovesRegisteredRepoToFront is the whole point of the item: a
// human who says "index THIS repository now" must be able to move it ahead of a
// background sweep that is hundreds of projects deep. Without it the queue
// drains in discovery order and an actively worked repository can wait hours
// behind stale checkouts.
func TestPrioritiseMovesRegisteredRepoToFront(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"aaa", "bbb", "zzz"} {
		mkRepo(t, filepath.Join(root, name))
	}
	ix, _ := newTestIndexer(t, root, ModeAuto)

	q := &Queue{Items: []QueueItem{
		{Path: filepath.Join(root, "aaa"), Reason: "discover"},
		{Path: filepath.Join(root, "bbb"), Reason: "discover"},
		{Path: filepath.Join(root, "zzz"), Reason: "discover"},
	}}
	if err := writeQueue(ix.cfg.QueuePath, q); err != nil {
		t.Fatal(err)
	}

	target := filepath.Join(root, "zzz")
	queued, err := ix.Prioritise(target)
	if err != nil {
		t.Fatalf("Prioritise: %v", err)
	}
	if !queued {
		t.Fatal("Prioritise reported the repository as not queued")
	}

	// A repository that is NOT yet queued must still land at the head. A
	// request handled by the plain tail-append path would report success and
	// then index it last, which is the delay this item exists to remove.
	fresh := filepath.Join(root, "not-yet-queued")
	mkRepo(t, fresh)
	if queued, err := ix.Prioritise(fresh); err != nil || !queued {
		t.Fatalf("Prioritise(not-yet-queued) = %v, %v; want true, nil", queued, err)
	}
	moved, err := readQueue(ix.cfg.QueuePath)
	if err != nil {
		t.Fatal(err)
	}
	if len(moved.Items) != 4 || moved.Items[0].Path != fresh {
		t.Fatalf("a newly prioritised repository did not reach the head: %+v", moved.Items)
	}

	// The first jump must have placed target second, behind the newer request.
	if moved.Items[1].Path != target {
		t.Fatalf("first jump lost its position: head=%s second=%s, want second=%s",
			moved.Items[0].Path, moved.Items[1].Path, target)
	}
	if moved.Items[1].Reason != "priority" {
		t.Fatalf("jump reason is %q, want \"priority\"", moved.Items[1].Reason)
	}

	// Re-prioritising target must move it back to the head, still without
	// duplicating it: it moves, it does not add.
	if queued, err := ix.Prioritise(target); err != nil || !queued {
		t.Fatalf("re-prioritising = %v, %v; want true, nil", queued, err)
	}
	after, err := readQueue(ix.cfg.QueuePath)
	if err != nil {
		t.Fatal(err)
	}
	if len(after.Items) != 4 {
		t.Fatalf("prioritising changed the queue length: %d items", len(after.Items))
	}
	if after.Items[0].Path != target {
		t.Fatalf("head is %s, want %s", after.Items[0].Path, target)
	}
	seen := map[string]int{}
	for _, it := range after.Items {
		seen[it.Path]++
	}
	for path, n := range seen {
		if n != 1 {
			t.Fatalf("%s appears %d times in the queue after prioritising", path, n)
		}
	}
}

// TestPrioritiseRejectsPathOutsideRoots: a priority request for a path nothing
// will ever discover must be refused, not silently accepted. Accepting it would
// put the caller into a wait that can never end.
func TestPrioritiseRejectsPathOutsideRoots(t *testing.T) {
	root := t.TempDir()
	mkRepo(t, filepath.Join(root, "inside"))
	outside := t.TempDir()
	mkRepo(t, filepath.Join(outside, "outside"))

	ix, _ := newTestIndexer(t, root, ModeAuto)

	queued, err := ix.Prioritise(filepath.Join(outside, "outside"))
	if err != nil {
		t.Fatalf("Prioritise returned an error for an ineligible path: %v", err)
	}
	if queued {
		t.Fatal("a path outside every configured root was accepted")
	}
}

// TestPrioritiseAdmitsRequestRootRepo: prioritising a repository under a
// request-mode root is a request, so it must also be admitted. Otherwise the
// jump targets a repository that discovery will drop on the next reconcile, and
// the operator sees their request silently undone.
func TestPrioritiseAdmitsRequestRootRepo(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "wanted")
	mkRepo(t, repo)
	ix, _ := newTestIndexer(t, root, ModeRequest)

	queued, err := ix.Prioritise(repo)
	if err != nil {
		t.Fatalf("Prioritise: %v", err)
	}
	if !queued {
		t.Fatal("Prioritise refused a repository under a request-mode root")
	}

	allow, err := readAllowlist(ix.cfg.AllowlistPath)
	if err != nil {
		t.Fatal(err)
	}
	if !allow[repo] {
		t.Fatal("prioritising a request-root repository did not admit it")
	}
}

// TestPrioritiseQueuesRepoThatDoesNotExistOnDisk covers the registered-but-gone
// case. Such a path must be refused with (false, nil) so the caller can report
// it: queuing it would put an unrunnable item at the HEAD, and every attempt
// then burns an attempt and defers it, stalling the queue behind a repository
// that cannot be indexed at all.
func TestPrioritiseQueuesRepoThatDoesNotExistOnDisk(t *testing.T) {
	root := t.TempDir()
	gone := filepath.Join(root, "gone")
	mkRepo(t, gone)
	ix, _ := newTestIndexer(t, root, ModeAuto)

	q := &Queue{Items: []QueueItem{{Path: gone, Reason: "discover"}}}
	if err := writeQueue(ix.cfg.QueuePath, q); err != nil {
		t.Fatal(err)
	}
	// The checkout is deleted after it was discovered and queued.
	if err := os.RemoveAll(gone); err != nil {
		t.Fatal(err)
	}

	queued, err := ix.Prioritise(gone)
	if err != nil {
		t.Fatalf("Prioritise returned an error for a missing path: %v", err)
	}
	if queued {
		t.Fatal("a repository missing from disk was prioritised onto the queue head")
	}

	after, err := readQueue(ix.cfg.QueuePath)
	if err != nil {
		t.Fatal(err)
	}
	if len(after.Items) != 1 || after.Items[0].Reason != "discover" {
		t.Fatalf("a refused priority request changed the queue: %+v", after.Items)
	}
}
