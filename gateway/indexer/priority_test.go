package indexer

import (
	"os"
	"path/filepath"
	"strings"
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

// TestPrioritiseRefusesPathDiscoverWouldNeverReturn is the guard for a silent
// lie. Prioritise used to accept any existing directory under a root, so a
// plain directory (no .git), or one inside an excluded dir, was queued at the
// HEAD with a 200 "queued". The next reconcile deletes it before running it, so
// the caller is told "indexed next" and the repository is never indexed at all.
func TestPrioritiseRefusesPathDiscoverWouldNeverReturn(t *testing.T) {
	root := t.TempDir()
	plain := filepath.Join(root, "not-a-repo")
	if err := os.MkdirAll(plain, 0o755); err != nil {
		t.Fatal(err)
	}
	// An excluded directory that DOES look like a repo, to prove exclusion is
	// honoured even when .git is present.
	excluded := filepath.Join(root, "node_modules")
	mkRepo(t, excluded)

	ix, _ := newTestIndexer(t, root, ModeAuto)

	for _, tc := range []struct {
		name string
		path string
	}{
		{"plain directory without .git", plain},
		{"inside an excluded directory", excluded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			queued, err := ix.Prioritise(tc.path)
			if err != nil {
				t.Fatalf("Prioritise(%s) returned an error: %v", tc.path, err)
			}
			if queued {
				t.Fatalf("%s was queued, but Discover never returns it - "+
					"the jump would be silently dropped next reconcile", tc.path)
			}
			if !discoveredNever(ix, tc.path) {
				t.Logf("note: %s is also absent from Discover, confirming the refusal is correct", tc.path)
			}
		})
	}
}

// TestPrioritiseRefusesNestedRepository: Discover does not descend into a
// repository it has found, so a nested checkout is never returned. Queuing it
// puts an item at the head that can never complete.
func TestPrioritiseRefusesNestedRepository(t *testing.T) {
	root := t.TempDir()
	outer := filepath.Join(root, "outer")
	inner := filepath.Join(outer, "inner")
	mkRepo(t, outer)
	mkRepo(t, inner)

	ix, _ := newTestIndexer(t, root, ModeAuto)
	queued, err := ix.Prioritise(inner)
	if err != nil {
		t.Fatalf("Prioritise: %v", err)
	}
	if queued {
		t.Fatal("a nested repository was queued; Discover covers it via its parent and never returns it")
	}
}

// TestPrioritiseRefusesRootEscape: the root check is a path prefix, so a path
// containing .. could pass it while resolving outside every root. It must be
// cleaned before the check, not after.
//
// The escape path is built by string concatenation on purpose. filepath.Join
// CLEANS its result, which would hand this test an already-normalised path and
// prove nothing - the mutation that drops filepath.Clean survived because of
// exactly that mistake.
func TestPrioritiseRefusesRootEscape(t *testing.T) {
	root := t.TempDir()
	mkRepo(t, filepath.Join(root, "real"))
	outside := t.TempDir()
	mkRepo(t, filepath.Join(outside, "secret"))

	ix, _ := newTestIndexer(t, root, ModeAuto)
	escape := root + "/real/../../" + filepath.Base(outside) + "/secret"
	if filepath.Clean(escape) == escape {
		t.Fatalf("test fixture is already clean (%q); it cannot exercise .. handling", escape)
	}
	// Prove the string-prefix gate alone WOULD accept it, so the refusal can
	// only come from cleaning.
	if !strings.HasPrefix(escape+"/", root+"/") {
		t.Fatalf("fixture does not even reach the prefix gate: %q", escape)
	}

	queued, err := ix.Prioritise(escape)
	if err != nil {
		t.Fatalf("Prioritise: %v", err)
	}
	if queued {
		t.Fatalf("%q escaped the root via .. and was still queued", escape)
	}
}

// discoveredNever reports whether Discover omits a path, which is the property
// the refusals above exist to match.
func discoveredNever(ix *Indexer, path string) bool {
	allow, err := readAllowlist(ix.cfg.AllowlistPath)
	if err != nil {
		allow = map[string]bool{}
	}
	repos, err := Discover(ix.cfg.Roots, allow, ix.cfg.ExcludeDirs)
	if err != nil {
		return false
	}
	for _, r := range repos {
		if r.Path == path {
			return false
		}
	}
	return true
}

// TestPrioritiseRefusesRepoNestedUnderARepeatedRoot covers the case where the
// CONFIGURED ROOT is itself a checkout.
//
// Discover's walk visits the root first. If the root carries a .git, WalkDir
// registers the root and SkipDirs immediately, so nothing inside it is ever
// discovered. The nested-repository walk must therefore look at the root's own
// .git too, not stop one level short of it. Stopping short queued an item at the
// head that the next reconcile deleted and never re-queued - the caller was told
// "position 1" and the repository was never indexed, with no way to notice.
func TestPrioritiseRefusesRepoNestedUnderARepeatedRoot(t *testing.T) {
	outer := t.TempDir()
	mkRepo(t, outer) // the ROOT is itself a checkout
	inner := filepath.Join(outer, "sub", "inner")
	mkRepo(t, inner)

	ix, _ := newTestIndexer(t, outer, ModeAuto)

	// Section 1: the root itself is a repository, so it is prioritised like any
	// other - this half guards against over-correcting the fix.
	if queued, err := ix.Prioritise(outer); err != nil || !queued {
		t.Fatalf("the root itself should be eligible: queued=%v err=%v", queued, err)
	}

	// Section 2: something inside it is not, whatever the depth.
	for _, p := range []string{
		filepath.Join(outer, "sub"),
		inner,
	} {
		queued, err := ix.Prioritise(p)
		if err != nil {
			t.Fatalf("Prioritise(%s): %v", p, err)
		}
		if queued {
			t.Fatalf("%s was queued, but the root is a checkout: Discover stops at "+
				"the root so this is never discovered, and the next reconcile drops "+
				"it without re-queueing", p)
		}
	}
}
