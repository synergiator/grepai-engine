package indexer

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// mkWorktreeOf builds a worktree of parent with a real .git pointer, so name
// resolution follows the production path rather than a test shortcut.
func mkWorktreeOf(t *testing.T, root, branch string, files int) (parent, wt string) {
	t.Helper()
	parent = filepath.Join(root, "parent")
	mkRepoTree(t, parent, files)
	wt = filepath.Join(root, "parent-worktrees", branch)
	mkRepoTree(t, wt, files)
	if err := os.MkdirAll(filepath.Join(parent, ".git", "worktrees", branch), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(wt, ".git")); err != nil {
		t.Fatal(err)
	}
	pointer := "gitdir: " + filepath.Join(parent, ".git", "worktrees", branch) + "\n"
	if err := os.WriteFile(filepath.Join(wt, ".git"), []byte(pointer), 0o644); err != nil {
		t.Fatal(err)
	}
	return parent, wt
}

// seedProjectPoints puts a parent's chunks in the fake collection, each with the
// content hash adopt checks.
func seedProjectPoints(t *testing.T, fq *fakeQdrant, project, dir string, files int) {
	t.Helper()
	for i := 0; i < files; i++ {
		h, err := fileContentHash(filepath.Join(dir, fmt.Sprintf("f%d.go", i)))
		if err != nil {
			t.Fatal(err)
		}
		fq.seed(map[string]any{
			"id": fmt.Sprintf("%s-%d", project, i), "file_path": fmt.Sprintf("code/%s/f%d.go", project, i), "file_hash": h,
			// A vector, because the point of a copy is that this value travels
			// with it: a copy that dropped the vector would still need embedding
			// and would save nothing.
			"vector": []float64{float64(i), 0.5, 0.25},
		})
	}
}

// TestPassAdoptsAWorktreeBeforeEmbeddingIt is the point of the composition.
//
// A newly discovered worktree is queued as "discover" and then passed like any
// other project: grepai re-embeds every file. adopt exists precisely because
// those files are usually byte-identical to the parent, so the pass that runs
// for a fresh worktree should first copy what the parent already holds and only
// embed the remainder. Measured on the live indexer: a pass over an
// already-indexed repository reports "0 reindexed", so points that are already
// in the collection ARE skipped - the copy is what makes a worktree cheap.
func TestPassAdoptsAWorktreeBeforeEmbeddingIt(t *testing.T) {
	root := t.TempDir()
	parent, wt := mkWorktreeOf(t, root, "FEATURE-1", 2)

	fq := &fakeQdrant{}
	seedProjectPoints(t, fq, "parent", parent, 2)
	srv := httptest.NewServer(fq.handler())
	t.Cleanup(srv.Close)

	ix, _ := newTestIndexer(t, root, ModeAuto)
	ix.cfg.QdrantEndpoint = srv.URL
	ix.qd = newQdrantClient(srv.URL, 6334)

	// Diverge one file: the copy can cover only one of the two.
	if err := os.WriteFile(filepath.Join(wt, "f1.go"), []byte("package main\n\nfunc Changed() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// First reconcile discovers the worktree. The pass it runs must adopt.
	if _, err := ix.Reconcile(context.Background()); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	// Drain any further queued passes so the copy is not still pending.
	for i := 0; i < 4; i++ {
		if _, err := ix.Reconcile(context.Background()); err != nil {
			t.Fatalf("reconcile %d: %v", i+2, err)
		}
	}

	copied := fq.projectPoints("code/" + filepath.Base(wt) + "/")
	if len(copied) == 0 {
		t.Fatalf("the pass embedded the worktree without adopting first: 0 copied points under %q", "code/"+filepath.Base(wt)+"/")
	}
	// Exactly the identical file was copied. The diverged one must NOT appear as
	// a copy: its parent vector describes bytes the worktree does not contain,
	// so serving it would be the original defect in reverse.
	var paths []string
	for _, p := range copied {
		fp, _ := p["file_path"].(string)
		paths = append(paths, filepath.Base(fp))
		if p["vector"] == nil {
			t.Errorf("%s: copied point has no vector, so the pass would still have to embed it", fp)
		}
	}
	if len(copied) != 1 {
		t.Fatalf("copied %d point(s) %v, want only the identical file: the diverged f1.go must be left for the pass", len(copied), paths)
	}
	if paths[0] != "f0.go" {
		t.Errorf("copied %v, want f0.go (f1.go diverged and cannot be copied)", paths)
	}
}

// TestAdoptRunsBeforeThePassThatWouldEmbedTheSameFiles pins the ORDER, which is
// the whole mechanism rather than an implementation detail.
//
// adopt copies the parent's vectors onto the worktree. If it ran after the
// pass, those copies would land on top of points the pass had just embedded -
// same file paths, parent hashes, parent vectors - so the worktree's own
// content would be replaced by its parent's and search would answer with the
// wrong bytes. Nothing else in the suite notices that swap: the copy is
// idempotent, the point count is unchanged, and both orders produce a populated
// collection. So the assertion is on the sequence itself, read from the two
// fakes' shared log.
func TestAdoptRunsBeforeThePassThatWouldEmbedTheSameFiles(t *testing.T) {
	root := t.TempDir()
	parent, _ := mkWorktreeOf(t, root, "FEATURE-1", 2)

	fq := &fakeQdrant{}
	seedProjectPoints(t, fq, "parent", parent, 2)
	srv := httptest.NewServer(fq.handler())
	t.Cleanup(srv.Close)

	ix, dir := newTestIndexer(t, root, ModeAuto)
	ix.cfg.QdrantEndpoint = srv.URL
	ix.qd = newQdrantClient(srv.URL, 6334)
	fq.log = filepath.Join(dir, "calls.log")

	// Parent first: it must own the points the worktree will copy from.
	if _, err := ix.Reconcile(context.Background()); err != nil {
		t.Fatalf("reconcile parent: %v", err)
	}
	// Start the shared timeline fresh at the moment the worktree is passed.
	if err := os.WriteFile(fq.log, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 4; i++ {
		if _, err := ix.Reconcile(context.Background()); err != nil {
			t.Fatalf("reconcile %d: %v", i+2, err)
		}
		if _, err := os.Stat(filepath.Join(dir, "calls.log")); err == nil {
			break
		}
	}

	raw, err := os.ReadFile(fq.log)
	if err != nil {
		t.Fatalf("read timeline: %v", err)
	}
	var lines []string
	for _, l := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if l != "" {
			lines = append(lines, l)
		}
	}
	// The pass is the grepai invocation itself ("index --workspace code"), not
	// an upsert: the grepai fake embeds nothing, so a pass leaves no qdrant
	// traffic of its own. Detecting the pass by "upsert" would have measured the
	// COPY and made this test agree with either ordering (measured: the mutant
	// that calls adopt after the pass survived the first version of this test).
	copyAt, passAt := -1, -1
	for i, l := range lines {
		if strings.HasPrefix(l, "scroll") && copyAt < 0 {
			copyAt = i
		}
		if strings.HasPrefix(l, "index") && passAt < 0 {
			passAt = i
		}
	}
	if copyAt < 0 {
		t.Fatalf("no copy was ever attempted; timeline: %v", lines)
	}
	if passAt < 0 {
		t.Fatalf("no pass ever ran; timeline: %v", lines)
	}
	if copyAt > passAt {
		t.Fatalf("the copy ran at %d, AFTER the pass wrote points at %d: the copied parent vectors would overwrite the worktree's own content (timeline: %v)",
			copyAt, passAt, lines)
	}
}

// TestAdoptDoesNotReScrollTheParentOnEveryPass pins the cost of the feature.
//
// adopt scrolls the parent's whole collection, which on a real parent is many
// pages: measured on the live index, one 1000-point page with vectors takes
// ~0.9s and the largest parent holds 13,468 points, so an unconditional adopt
// would spend ~13s of every worktree pass re-examining a copy that already
// happened. It also has nothing left to do: a file identical to the parent was
// copied on the first pass, and a file that differs can never be copied at all,
// so re-adopting a finished worktree can only reproduce its own work.
//
// The gate is therefore "this worktree has never been passed", which is known
// from the completion record without asking the collection anything.
func TestAdoptDoesNotReScrollTheParentOnEveryPass(t *testing.T) {
	root := t.TempDir()
	parent, wt := mkWorktreeOf(t, root, "FEATURE-1", 2)

	fq := &fakeQdrant{}
	seedProjectPoints(t, fq, "parent", parent, 2)
	srv := httptest.NewServer(fq.handler())
	t.Cleanup(srv.Close)

	ix, _ := newTestIndexer(t, root, ModeAuto)
	ix.cfg.QdrantEndpoint = srv.URL
	ix.qd = newQdrantClient(srv.URL, 6334)

	// Index the parent, then the worktree: the first worktree pass adopts.
	if _, err := ix.Reconcile(context.Background()); err != nil {
		t.Fatalf("reconcile parent: %v", err)
	}
	var adoptedOnFirst bool
	for i := 0; i < 4 && !adoptedOnFirst; i++ {
		if _, err := ix.Reconcile(context.Background()); err != nil {
			t.Fatalf("reconcile %d: %v", i+2, err)
		}
		if st := ix.Status(); st.PassAdopted {
			adoptedOnFirst = true
		}
	}
	if !adoptedOnFirst {
		t.Fatalf("setup wrong: the first worktree pass never adopted, so this test cannot observe a second one")
	}

	// Now make the worktree stale so it earns another pass, and watch the copy
	// path: it must not run again.
	if err := os.WriteFile(filepath.Join(wt, "f0.go"), []byte("package main\n\nfunc Later() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	before := fq.scrolls
	passedAgain := false
	for i := 0; i < 4 && !passedAgain; i++ {
		res, err := ix.Reconcile(context.Background())
		if err != nil {
			t.Fatalf("reconcile after edit: %v", err)
		}
		if filepath.Clean(res.PassIndexed) == filepath.Clean(wt) {
			passedAgain = true
		}
	}
	if !passedAgain {
		t.Fatalf("the edited worktree never earned a second pass; this test cannot observe the cost it is about")
	}
	if got := fq.scrolls - before; got != 0 {
		t.Errorf("the second pass scrolled the collections %d time(s); a finished worktree has nothing left to copy and should not pay for the search", got)
	}
}

// TestAdoptSplitsACopyTooLargeForOneRequest pins the copy against the upload
// limit that made it fail in production.
//
// adopt serialised the whole copy into ONE upsert. Qdrant refuses a body over
// its limit with "JSON payload (519920804 bytes) is larger than allowed (limit:
// 33554432 bytes)", so on a real worktree of a 6,375-chunk parent the copy
// always failed - and because adopt is best-effort by design, the failure was
// logged and the pass then embedded the whole tree anyway. The feature silently
// did nothing on exactly the repositories it exists for, which is the most
// expensive possible way for it to be wrong.
//
// The fake enforces a real body limit here rather than counting batches, so the
// test is tied to the constraint that broke rather than to a chosen chunk size.
func TestAdoptSplitsACopyTooLargeForOneRequest(t *testing.T) {
	root := t.TempDir()
	// Enough files that their serialised total is many times the limit below: a
	// handful of points fit in 2 KB, so a small fixture would not exercise the
	// split at all.
	parent, wt := mkWorktreeOf(t, root, "FEATURE-1", 40)

	// A limit that comfortably fits one point but not all forty, so a
	// single-request copy is refused while a split one succeeds. Too small a
	// limit would trip the "one point exceeds the limit" guard instead, which is
	// a different test.
	fq := &fakeQdrant{maxBodyBytes: 2000}
	seedProjectPoints(t, fq, "parent", parent, 40)
	srv := httptest.NewServer(fq.handler())
	t.Cleanup(srv.Close)

	ix, _ := newTestIndexer(t, root, ModeAuto)
	ix.cfg.QdrantEndpoint = srv.URL
	ix.qd = newQdrantClient(srv.URL, 6334)

	var adopted bool
	// Drive reconciles until an adopt for the worktree has been attempted.
	for i := 0; i < 4 && !adopted; i++ {
		if _, err := ix.Reconcile(context.Background()); err != nil {
			t.Fatalf("reconcile %d: %v", i+1, err)
		}
		if st := ix.Status(); st.PassAdopted {
			adopted = true
		}
	}
	if !adopted {
		t.Fatalf("adopt never succeeded against a server that refuses oversized bodies; "+
			"a copy larger than the upload limit must be split into several requests (upserts accepted: %d)", fq.upserts)
	}

	// The worktree must hold the copied points, which is only possible if the
	// copy was split: one request of this size is refused by the fake.
	child := fq.projectPoints("code/" + filepath.Base(wt) + "/")
	if len(child) == 0 {
		t.Fatalf("no points landed under the worktree, so the copy failed rather than splitting (upserts accepted: %d)", fq.upserts)
	}
	if fq.upserts < 2 {
		t.Errorf("the copy used %d upsert request(s); a copy larger than the limit must be split into more than one", fq.upserts)
	}
}

// TestPassReportsHowMuchItCopied is the observability half of the composition.
//
// The saving is the whole reason adopt exists, and it is invisible: a pass that
// copied 900 of 1000 files and embedded 100 looks identical, from outside, to a
// pass that embedded all 1000 slowly. An operator asking "is the worktree path
// actually saving anything" would have no way to answer, so the pass reports
// both numbers on the status surface where the other pass facts already live.
func TestPassReportsHowMuchItCopied(t *testing.T) {
	root := t.TempDir()
	parent, wt := mkWorktreeOf(t, root, "FEATURE-1", 2)

	fq := &fakeQdrant{}
	seedProjectPoints(t, fq, "parent", parent, 2)
	srv := httptest.NewServer(fq.handler())
	t.Cleanup(srv.Close)

	ix, _ := newTestIndexer(t, root, ModeAuto)
	ix.cfg.QdrantEndpoint = srv.URL
	ix.qd = newQdrantClient(srv.URL, 6334)

	// Index the parent first, so there is something to adopt.
	if _, err := ix.Reconcile(context.Background()); err != nil {
		t.Fatalf("reconcile parent: %v", err)
	}
	// Diverge one file: the pass after this must copy one and embed one.
	if err := os.WriteFile(filepath.Join(wt, "f1.go"), []byte("package main\n\nfunc Changed() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var saw bool
	for i := 0; i < 4 && !saw; i++ {
		if _, err := ix.Reconcile(context.Background()); err != nil {
			t.Fatalf("reconcile %d: %v", i+2, err)
		}
		if st := ix.Status(); st.PassAdopted {
			saw = true
			if st.PassCopiedPoints != 1 {
				t.Errorf("status reports PassCopiedPoints=%d, want 1: only the identical file can be copied", st.PassCopiedPoints)
			}
			// Adopt's own pending count, in FILES. It must be non-zero here
			// because one file diverged and still needs a real pass; reporting
			// zero would claim a complete copy.
			if st.PassAdoptPendingFiles == 0 {
				t.Errorf("status reports PassCopiedPoints=%d but PassAdoptPendingFiles=0; the diverged file still needs embedding, and reporting zero would claim a complete copy", st.PassCopiedPoints)
			}
		}
	}
	if !saw {
		t.Fatalf("no reconcile reported PassAdopted on the status surface; the saving is unobservable (last status: %+v)", ix.Status())
	}
}

// TestAdoptBeforePassYieldsToShutdown covers the cancellation guard.
//
// adopt scrolls the whole parent collection, which on a large project is
// minutes of work. During shutdown that work is worthless and it competes with
// the pass that is trying to stop, so a cancelled context must skip it entirely
// rather than start and be interrupted. The guard is cheap and invisible, which
// is exactly why it needs a test: nothing else would notice its removal
// (measured - deleting it left the suite green).
func TestAdoptBeforePassYieldsToShutdown(t *testing.T) {
	root := t.TempDir()
	parent, wt := mkWorktreeOf(t, root, "FEATURE-1", 2)

	fq := &fakeQdrant{}
	seedProjectPoints(t, fq, "parent", parent, 2)
	srv := httptest.NewServer(fq.handler())
	t.Cleanup(srv.Close)

	ix, _ := newTestIndexer(t, root, ModeAuto)
	ix.cfg.QdrantEndpoint = srv.URL
	ix.qd = newQdrantClient(srv.URL, 6334)

	// Prove the SAME setup copies when the context is live, so the assertion
	// below is about the guard rather than about adopt failing for another
	// reason. Without this the test passes even with the guard removed
	// (measured: deleting the guard left the suite green), which means it would
	// have been pinning nothing.
	if _, err := ix.Reconcile(context.Background()); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	// Drain the passes so the parent is registered and its points are reachable.
	for i := 0; i < 3; i++ {
		if _, err := ix.Reconcile(context.Background()); err != nil {
			t.Fatalf("reconcile %d: %v", i+2, err)
		}
	}
	before := len(fq.projectPoints("code/" + filepath.Base(wt) + "/"))

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	ix.adoptBeforePass(cancelled, Repo{Path: wt}, map[string]time.Time{})

	after := fq.projectPoints("code/" + filepath.Base(wt) + "/")
	if len(after) != before {
		t.Fatalf("points under the worktree changed from %d to %d under a cancelled context; adopt must not start work during shutdown", before, len(after))
	}
	// Counting alone cannot see this: the copy is idempotent, so a run with the
	// guard removed writes nothing new either. What DOES differ is the work
	// itself, so assert on it - the parent is scrolled before anything is
	// written, and a scroll is the expensive, uninterruptible part
	// (adoptWorktreeIndex takes no context at all).
	if fq.scrolls == 0 {
		t.Fatal("setup wrong: no scroll was ever issued, so this test cannot observe adopt starting")
	}
	scrollsBefore := fq.scrolls
	ix.adoptBeforePass(cancelled, Repo{Path: wt}, map[string]time.Time{})
	if fq.scrolls != scrollsBefore {
		t.Errorf("adopt scrolled the parent %d time(s) under a cancelled context; it must not start during shutdown",
			fq.scrolls-scrollsBefore)
	}
}

// TestDiscoveryRanksAWorktreeOnlyOnceItsParentIsIndexed is the producer for the
// worktree rank, and the condition it depends on.
//
// The rank is worthless without something that assigns it, and a worktree
// queued as plain "discover" waits behind the backfill exactly as before. It is
// also dangerous without the condition: the first version ranked every new
// worktree at the top, which put a worktree ahead of the very parent it copies
// from - adopt then found an empty parent, copied nothing, and the worktree was
// passed in full anyway. Ranking ahead of the source is worse than not ranking
// at all, so the rank keys on the parent already holding vectors.
func TestDiscoveryRanksAWorktreeOnlyOnceItsParentIsIndexed(t *testing.T) {
	root := t.TempDir()
	parent, wt := mkWorktreeOf(t, root, "FEATURE-1", 2)
	plain := filepath.Join(root, "plain")
	mkRepoTree(t, plain, 1)

	empty := map[string]time.Time{}
	if got := discoveryReason(wt, empty); got != "discover" {
		t.Errorf("worktree with an unindexed parent queued as %q, want plain discovery: there is nothing to copy yet", got)
	}
	if got := discoveryReason(parent, empty); got != "discover" {
		t.Errorf("parent queued as %q, want plain discovery", got)
	}
	if got := discoveryReason(plain, empty); got != "discover" {
		t.Errorf("ordinary repository queued as %q, want plain discovery", got)
	}

	withParent := map[string]time.Time{parent: time.Now()}
	if got := discoveryReason(wt, withParent); got != "worktree" {
		t.Errorf("worktree whose parent is indexed queued as %q, want the worktree rank so it does not wait behind the backfill", got)
	}
	// Indexed means pass-completed for THAT path: an unrelated indexed
	// repository must not be read as evidence for anything else.
	if got := discoveryReason(plain, withParent); got != "discover" {
		t.Errorf("ordinary repository queued as %q while an unrelated path was indexed", got)
	}
}

// TestALowerRankedSweepCannotDowngradeAWorktreeCheckout pins why the second
// enqueue site in Reconcile is safe even though it asks for a lower rank than
// the first.
//
// That pair writes the same intent twice - once before the pass and once under
// queueMu against a fresh read - so it is fair to ask whether the later write
// relabels a worktree as plain discovery. It cannot: admit refuses to move an
// item DOWN a rank. That is a property of admit as much as of this feature, and
// it is asserted here because the composition now relies on it rather than
// merely happening to survive it.
func TestALowerRankedSweepCannotDowngradeAWorktreeCheckout(t *testing.T) {
	q := &Queue{}
	q.enqueue("/x/wt", "worktree")
	q.enqueue("/x/wt", "discover")
	if got := q.Items[0].Reason; got != "worktree" {
		t.Errorf("a later discovery sweep downgraded the checkout to %q, so it would drop behind the backfill it was ranked ahead of", got)
	}
	// A priority request ties with worktree rather than outranking it, so it
	// keeps the existing label and the item's place. That is the intended
	// semantics of equal rank (arrival order decides), and it means a human
	// request on an already-top-ranked checkout changes nothing visible - which
	// is correct, because the checkout is already first.
	q.enqueue("/x/wt", "priority")
	if got := q.Items[0].Reason; got != "worktree" {
		t.Errorf("a tied-rank request relabelled the item to %q; equal ranks must keep arrival order and the existing label", got)
	}
	if got := rankOf("priority"); got != rankOf("worktree") {
		t.Errorf("priority rank %d != worktree rank %d: a human request must never be ranked below a checkout", got, rankOf("worktree"))
	}
	// The floor must not be a freeze: a higher rank still promotes.
	q2 := &Queue{}
	q2.enqueue("/y/wt", "discover")
	q2.enqueue("/y/wt", "worktree")
	if got := q2.Items[0].Reason; got != "worktree" {
		t.Errorf("a worktree stuck at %q: a higher rank must still promote a queued discovery", got)
	}
}

// TestReconcileLabelsANewWorktreeAtTheWorktreeRank drives the reason through a
// real reconcile rather than calling the helper.
//
// The unit test above proves the decision; this proves the decision is WIRED -
// that discovery actually asks for it and the label survives the write. Those
// are separate failures and the second one is silent: a correct helper nobody
// calls leaves every new checkout waiting behind the backfill.
//
// The queue's head is seeded with an unrelated repository so the worktree's
// entry is not the one consumed by the pass, which is what makes its label
// readable afterwards.
func TestReconcileLabelsANewWorktreeAtTheWorktreeRank(t *testing.T) {
	root := t.TempDir()
	parent, wt := mkWorktreeOf(t, root, "FEATURE-1", 2)
	mkRepoTree(t, filepath.Join(root, "head-of-queue"), 1)

	fq := &fakeQdrant{}
	seedProjectPoints(t, fq, "parent", parent, 2)
	srv := httptest.NewServer(fq.handler())
	t.Cleanup(srv.Close)

	ix, _ := newTestIndexer(t, root, ModeAuto)
	ix.cfg.QdrantEndpoint = srv.URL
	ix.qd = newQdrantClient(srv.URL, 6334)

	// First reconcile discovers the estate and indexes the parent, so a later
	// sweep has a parent with vectors to copy from.
	if _, err := ix.Reconcile(context.Background()); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	// Drain until the parent is the repository that has been passed.
	var parentPassed bool
	for i := 0; i < 4 && !parentPassed; i++ {
		res, err := ix.Reconcile(context.Background())
		if err != nil {
			t.Fatalf("reconcile %d: %v", i+2, err)
		}
		if filepath.Clean(res.PassIndexed) == filepath.Clean(parent) {
			parentPassed = true
		}
	}
	if !parentPassed {
		t.Fatalf("the parent was never passed, so the worktree has nothing to rank ahead of")
	}

	// Drop both worktree and parent out of the completion record so the next
	// sweep sees only a brand-new checkout - the state a human's `git worktree
	// add` actually produces.
	idx, err := readIndexed(ix.cfg.IndexedPath)
	if err != nil {
		t.Fatal(err)
	}
	delete(idx, wt)
	if err := writeIndexJSON(ix.cfg.IndexedPath, idx); err != nil {
		t.Fatal(err)
	}
	// Seed an unrelated head so the worktree is not the consumed entry.
	if err := writeQueue(ix.cfg.QueuePath, &Queue{Items: []QueueItem{
		{Path: filepath.Join(root, "head-of-queue"), Reason: "discover", Queued: time.Now()},
	}}); err != nil {
		t.Fatal(err)
	}

	// The pass that follows is the evidence, not the queue file: a worktree
	// ranked at the top is consumed by the pass immediately, so reading the
	// queue afterwards shows an empty entry and proves nothing. Which repository
	// the pass chose is exactly the rank decision made observable - the seeded
	// head is what gets passed if the worktree is merely plain discovery.
	res, err := ix.Reconcile(context.Background())
	if err != nil {
		t.Fatalf("reconcile after the checkout appeared: %v", err)
	}
	if !res.Indexed || filepath.Clean(res.PassIndexed) != filepath.Clean(wt) {
		t.Fatalf("the pass ran for %q (indexed=%v), want the new worktree: as plain discovery it waits behind the seeded head and then the whole backfill",
			res.PassIndexed, res.Indexed)
	}
	// And it was an adopting pass, which is the composition working end to end.
	if res.PassCopiedPoints == 0 {
		t.Errorf("the worktree's first pass copied nothing from its indexed parent (copied=%d pending=%d)", res.PassCopiedPoints, res.PassAdoptPendingFiles)
	}
}

// TestPassAdoptIsSkippedForAnOrdinaryProject guards the blast radius: a
// repository that is not a worktree must be passed exactly as before.
func TestPassAdoptIsSkippedForAnOrdinaryProject(t *testing.T) {
	root := t.TempDir()
	mkRepoTree(t, filepath.Join(root, "plain"), 2)

	fq := &fakeQdrant{}
	srv := httptest.NewServer(fq.handler())
	t.Cleanup(srv.Close)

	ix, dir := newTestIndexer(t, root, ModeAuto)
	ix.cfg.QdrantEndpoint = srv.URL
	ix.qd = newQdrantClient(srv.URL, 6334)

	if _, err := ix.Reconcile(context.Background()); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if calls := readCalls(t, dir); len(calls) == 0 {
		t.Fatal("the plain project was never passed")
	}
	if got := len(fq.projectPoints("code/plain/")); got != 0 {
		t.Errorf("a copy was attempted for a non-worktree: %d copied points", got)
	}
}

// TestWorktreeReasonOutranksDiscoveredWork pins the queue rank of the new
// reason, because the reason is what decides when the copy happens.
//
// A worktree is a human who just created a checkout and is about to search it,
// so it must not sit behind the ~167-entry backfill like an ordinary discovery.
// It must still not outrank an explicit priority request, which is a stronger
// statement of the same intent.
func TestWorktreeReasonOutranksDiscoveredWork(t *testing.T) {
	if got, want := rankOf("worktree"), rankOf("stale"); got <= want {
		t.Errorf("worktree rank %d must exceed stale rank %d: a new checkout is waiting now", got, want)
	}
	if got, want := rankOf("worktree"), rankOf("priority"); got > want {
		t.Errorf("worktree rank %d must not exceed priority rank %d", got, want)
	}
	// A worktree must beat the backfill it would otherwise sit behind.
	q := &Queue{}
	q.enqueue("/x/discovered", "discover")
	q.enqueue("/x/new-worktree", "worktree")
	if q.Items[0].Path != "/x/new-worktree" {
		t.Errorf("head: got %q want the new worktree ahead of plain discovery", q.Items[0].Path)
	}

	// But it must never displace an explicit request that is already waiting:
	// the two share the top rank, and insertByRank preserves arrival order
	// within a rank, so the human who asked first is served first.
	q2 := &Queue{}
	q2.enqueue("/x/asked-for", "priority")
	q2.enqueue("/x/new-worktree", "worktree")
	if q2.Items[0].Path != "/x/asked-for" {
		t.Errorf("head: got %q want the queued priority request to keep its place", q2.Items[0].Path)
	}

	// And one arriving after it waits behind, rather than jumping ahead.
	if got := rankOf("worktree"); got != rankOf("priority") {
		t.Errorf("worktree rank %d != priority rank %d: they must tie so arrival order decides", got, rankOf("priority"))
	}
}
