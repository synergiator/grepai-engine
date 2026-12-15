package indexer

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestReconcileReindexesRepositoryEditedAfterItsPass is the defect this work
// exists for.
//
// Measured on the deploying estate before the fix: a repository indexed once
// was never queued again, because Reconcile only enqueued paths absent from
// index-meta.json and the inotify fast path watches directory boundaries
// rather than file contents. Editing a file left the index answering with code
// that no longer existed, with no event and no retry.
//
// The break it catches: a reconcile that treats "already indexed" as "current".
func TestReconcileReindexesRepositoryEditedAfterItsPass(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "one")
	mkRepo(t, repo)
	writeFile(t, filepath.Join(repo, "a.go"), "package a\n", time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC))

	ix, dir := newTestIndexer(t, root, ModeAuto)
	if _, err := ix.Reconcile(context.Background()); err != nil {
		t.Fatalf("first Reconcile: %v", err)
	}
	if calls := readCalls(t, dir); len(calls) != 1 {
		t.Fatalf("first reconcile invoked grepai %d times, want 1", len(calls))
	}

	// An edit in place: no file appears, no directory changes, so the event
	// path sees nothing at all. Only a content comparison can notice.
	writeFile(t, filepath.Join(repo, "a.go"), "package b\n", time.Date(2026, 12, 15, 11, 0, 0, 0, time.UTC))

	res, err := ix.Reconcile(context.Background())
	if err != nil {
		t.Fatalf("second Reconcile: %v", err)
	}
	if !res.Indexed {
		t.Fatal("an edited repository was not reindexed")
	}
	if !strings.HasSuffix(res.PassIndexed, "/one") {
		t.Fatalf("the pass ran for %q, want the edited repository", res.PassIndexed)
	}
	if calls := readCalls(t, dir); len(calls) != 2 {
		t.Fatalf("grepai invoked %d times, want 2 (initial pass + refresh)", len(calls))
	}
}

// TestReconcileDoesNotReindexUnchangedRepository is the guard that keeps a
// 2-minute reconcile from becoming a permanent full-estate reindex.
//
// A sweep costs 2.3 s of stat across the whole deploying workspace, so it can
// run every cycle; running grepai for all 321 repositories every cycle would
// cost hours of embedding for no change.
func TestReconcileDoesNotReindexUnchangedRepository(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "one", "a.go"), "package a\n", time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC))
	mkRepo(t, filepath.Join(root, "one"))

	ix, dir := newTestIndexer(t, root, ModeAuto)
	for i := 0; i < 3; i++ {
		if _, err := ix.Reconcile(context.Background()); err != nil {
			t.Fatalf("Reconcile %d: %v", i+1, err)
		}
	}
	if calls := readCalls(t, dir); len(calls) != 1 {
		t.Fatalf("grepai invoked %d times over three reconciles of an unchanged tree, want 1: %v", len(calls), calls)
	}
}

// TestReconcileReportsStaleCount: /status has to answer "how much of the index
// is behind the disk". It is asserted at the cycle that DETECTS the drift,
// because the same cycle also queues the refresh: once the pass completes the
// repository is current again and a stale count of zero is then the correct
// answer, not a missing one.
func TestReconcileReportsStaleCount(t *testing.T) {
	root := t.TempDir()
	mkRepo(t, filepath.Join(root, "clean"))
	writeFile(t, filepath.Join(root, "clean", "a.go"), "package a\n", time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC))
	mkRepo(t, filepath.Join(root, "dirty"))
	writeFile(t, filepath.Join(root, "dirty", "b.go"), "package b\n", time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC))

	ix, _ := newTestIndexer(t, root, ModeAuto)
	for {
		res, err := ix.Reconcile(context.Background())
		if err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		if !res.Indexed && res.QueueDepth == 0 {
			break
		}
	}

	writeFile(t, filepath.Join(root, "dirty", "b.go"), "package c\n", time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC))

	// The detecting cycle: it must name the drifted repository and queue it.
	res, err := ix.Reconcile(context.Background())
	if err != nil {
		t.Fatalf("detecting Reconcile: %v", err)
	}
	if len(res.Stale) != 1 || !strings.HasSuffix(res.Stale[0].Path, "/dirty") {
		t.Fatalf("the sweep named the wrong stale repositories: %+v", res.Stale)
	}
	if res.Stale[0].Why == "" {
		t.Fatal("a stale entry carried no reason")
	}

	st := ix.Status()
	if st.StaleCount != 1 {
		t.Fatalf("status reported %d stale repositories, want 1", st.StaleCount)
	}
	if len(st.StaleRepos) != 1 || !strings.HasSuffix(st.StaleRepos[0].Path, "/dirty") {
		t.Fatalf("status named the wrong stale repositories: %+v", st.StaleRepos)
	}
	if st.StaleRepos[0].Why == "" {
		t.Fatal("a stale entry in status carried no reason")
	}
}

// TestStaleCountClearsAfterTheRefresh completes the loop the previous test
// opens: once the queued pass runs, the same repository must stop being
// reported. Without this the counter would only ever grow, and an operator
// could not tell a repaired index from a permanently broken one.
func TestStaleCountClearsAfterTheRefresh(t *testing.T) {
	root := t.TempDir()
	mkRepo(t, filepath.Join(root, "one"))
	writeFile(t, filepath.Join(root, "one", "a.go"), "package a\n", time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC))

	ix, _ := newTestIndexer(t, root, ModeAuto)
	for {
		res, err := ix.Reconcile(context.Background())
		if err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		if !res.Indexed && res.QueueDepth == 0 {
			break
		}
	}
	writeFile(t, filepath.Join(root, "one", "a.go"), "package b\n", time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC))

	for {
		res, err := ix.Reconcile(context.Background())
		if err != nil {
			t.Fatalf("Reconcile after edit: %v", err)
		}
		if !res.Indexed && res.QueueDepth == 0 {
			break
		}
	}

	if st := ix.Status(); st.StaleCount != 0 {
		t.Fatalf("a refreshed repository is still reported stale: %+v", st.StaleRepos)
	}
}

// TestUnrecordableFingerprintDoesNotLoopForever is the trap this feature walked
// into on its first run: when the fingerprint cannot be persisted, the
// repository stays stale, so the next cycle queues and indexes it again, and
// the cycle after that does the same. On the deploying estate that is 321
// repositories re-embedded until the embedder rate limit stops it.
//
// The guard is that a repository is only enqueued when it is not already
// indexed SINCE the drift was detected: a repository that a completed pass has
// just refreshed is not queued again in the same cycle sequence, whatever the
// state file says. This test asserts the observable form of that - repeated
// reconciles over an unchanged tree do not keep invoking grepai - with the
// state path deliberately unset so the record cannot succeed.
func TestUnrecordableFingerprintDoesNotLoopForever(t *testing.T) {
	root := t.TempDir()
	mkRepo(t, filepath.Join(root, "one"))
	writeFile(t, filepath.Join(root, "one", "a.go"), "package a\n", time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC))

	ix, dir := newTestIndexer(t, root, ModeAuto)
	// Break persistence the way a missing or unwritable state path does.
	ix.cfg.StateRecordPath = ""

	for i := 0; i < 4; i++ {
		if _, err := ix.Reconcile(context.Background()); err != nil {
			t.Fatalf("Reconcile %d: %v", i+1, err)
		}
	}

	calls := readCalls(t, dir)
	// One pass for the repository. A loop shows up as a call per reconcile.
	if len(calls) > 2 {
		t.Fatalf("grepai invoked %d times over four reconciles; an unrecordable fingerprint is reindexing forever: %v", len(calls), calls)
	}
}

// TestReconcilePrunesFingerprintsOfRemovedRepositories pins the reconcile's
// call to prune. Without it the state file grows forever with deleted
// worktrees, and a path that reappears later inherits a fingerprint it never
// earned - which reads as "current" for content that was never indexed.
//
// This is asserted through Reconcile rather than on prune directly: a test that
// calls the helper proves the helper works, not that the loop uses it.
func TestReconcilePrunesFingerprintsOfRemovedRepositories(t *testing.T) {
	root := t.TempDir()
	keeper := filepath.Join(root, "keeper")
	gone := filepath.Join(root, "gone")
	mkRepo(t, keeper)
	writeFile(t, filepath.Join(keeper, "a.go"), "package a\n", time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC))
	mkRepo(t, gone)
	writeFile(t, filepath.Join(gone, "b.go"), "package b\n", time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC))

	ix, dir := newTestIndexer(t, root, ModeAuto)
	for {
		res, err := ix.Reconcile(context.Background())
		if err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		if !res.Indexed && res.QueueDepth == 0 {
			break
		}
	}

	stateFile := filepath.Join(dir, "state", "index-state.json")
	before, err := os.ReadFile(stateFile)
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	if !strings.Contains(string(before), "gone") {
		t.Fatalf("test setup is wrong: the removed repository was never recorded:\n%s", before)
	}

	if err := os.RemoveAll(gone); err != nil {
		t.Fatal(err)
	}
	if _, err := ix.Reconcile(context.Background()); err != nil {
		t.Fatalf("Reconcile after removal: %v", err)
	}

	after, err := os.ReadFile(stateFile)
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	if strings.Contains(string(after), "/gone") {
		t.Fatalf("a removed repository kept its fingerprint:\n%s", after)
	}
	if !strings.Contains(string(after), "/keeper") {
		t.Fatalf("an admitted repository lost its fingerprint:\n%s", after)
	}
}

// TestReconcileRanksAProvenChangeAheadOfTheBackfill is the ordering the live
// deployment made urgent.
//
// Shipped drift detection found 322 repositories with no fingerprint and
// queued all of them, so a repository edited afterwards was appended behind
// them and its refresh waited on ~293 passes that had nothing to do --
// measured at about 11 hours.
//
// The two cases are genuinely different and are modelled separately here: a
// repository the sweep has a fingerprint for and whose tree provably moved,
// versus one that has no fingerprint only because this feature never recorded
// one. Both need a pass; only the first is evidence of drift.
func TestReconcileRanksAProvenChangeAheadOfTheBackfill(t *testing.T) {
	root := t.TempDir()
	names := []string{"aaa-baseline", "bbb-baseline", "zzz-changed"}
	for _, name := range names {
		repo := filepath.Join(root, name)
		mkRepo(t, repo)
		writeFile(t, filepath.Join(repo, "a.go"), "package a\n", time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC))
	}
	ix, dir := newTestIndexer(t, root, ModeAuto)

	// One pass per reconcile, so give every repository its pass first.
	for i := 0; i < len(names); i++ {
		if _, err := ix.Reconcile(context.Background()); err != nil {
			t.Fatalf("Reconcile %d: %v", i+1, err)
		}
	}
	if calls := readCalls(t, dir); len(calls) != len(names) {
		t.Fatalf("grepai invoked %d times, want %d", len(calls), len(names))
	}

	// Drop the record for the two baseline repositories only: that is the state
	// of a deployment mid-backfill, where some repositories have been
	// fingerprinted and the rest are still waiting for a first pass.
	st, err := loadIndexState(ix.cfg.StateRecordPath)
	if err != nil {
		t.Fatalf("load index state: %v", err)
	}
	for _, name := range names[:2] {
		delete(st.Repos, fingerprintKey(filepath.Join(root, name)))
	}
	if err := st.save(); err != nil {
		t.Fatalf("save index state: %v", err)
	}

	// The third repository is fingerprinted AND its tree moved: proven drift.
	writeFile(t, filepath.Join(root, "zzz-changed", "a.go"), "package b\n", time.Date(2026, 12, 15, 23, 0, 0, 0, time.UTC))

	res, err := ix.Reconcile(context.Background())
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if !res.Indexed || !strings.HasSuffix(res.PassIndexed, "/zzz-changed") {
		t.Fatalf("the pass ran for %q, want the repository that provably changed: it must precede the backfill", res.PassIndexed)
	}

	q, err := readQueue(ix.cfg.QueuePath)
	if err != nil {
		t.Fatalf("read queue: %v", err)
	}
	if len(q.Items) != 2 {
		t.Fatalf("queue holds %d items, want the two baseline repositories: %+v", len(q.Items), q.Items)
	}
	for _, item := range q.Items {
		if item.Reason != "stale-baseline" {
			t.Fatalf("baseline item %q carries reason %q, want %q so it can never outrank a proven change",
				item.Path, item.Reason, "stale-baseline")
		}
	}
	if !strings.HasSuffix(q.Items[0].Path, "/aaa-baseline") {
		t.Fatalf("baseline order was not preserved: head = %q", q.Items[0].Path)
	}
	if calls := readCalls(t, dir); len(calls) != len(names)+1 {
		t.Fatalf("grepai invoked %d times, want %d (one per repository plus the changed one)", len(calls), len(names)+1)
	}
}

// TestReconcilePersistsACorrectedDriftReason is the defect that shipped twice.
//
// Correcting a label in memory is not correcting it. The reconcile writes the
// queue only when something was newly queued, and a correction changes an item
// that is already there, so the corrected reason never reached the file: the
// next sweep re-read the old label, "corrected" it again, and the engine kept
// ranking 277 backfill repositories as proven drift for as long as it ran. That
// was observable on the live deployment immediately after the fix supposedly
// landed, which is how it was caught.
func TestReconcilePersistsACorrectedDriftReason(t *testing.T) {
	root := t.TempDir()
	a := filepath.Join(root, "one")
	b := filepath.Join(root, "two")
	for _, repo := range []string{a, b} {
		mkRepo(t, repo)
		writeFile(t, filepath.Join(repo, "a.go"), "package a\n", time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC))
	}

	ix, _ := newTestIndexer(t, root, ModeAuto)

	// Two reconciles so both repositories have run a pass and are therefore
	// admitted from here on. One pass per reconcile, so this takes two.
	for i := 0; i < 2; i++ {
		if _, err := ix.Reconcile(context.Background()); err != nil {
			t.Fatalf("setup Reconcile %d: %v", i+1, err)
		}
	}

	// The state a queue written by the previous build leaves behind: both
	// repositories are indexed but carry no fingerprint, so the current evidence
	// says "missing a record" (backfill) while the queue says "proven drift".
	st, err := loadIndexState(ix.cfg.StateRecordPath)
	if err != nil {
		t.Fatalf("load index state: %v", err)
	}
	for _, repo := range []string{a, b} {
		delete(st.Repos, fingerprintKey(repo))
	}
	if err := st.save(); err != nil {
		t.Fatalf("save index state: %v", err)
	}
	seed := &Queue{Items: []QueueItem{
		{Path: a, Reason: "stale"},
		{Path: b, Reason: "stale"},
	}}
	if err := writeQueue(ix.cfg.QueuePath, seed); err != nil {
		t.Fatalf("seed queue: %v", err)
	}

	if _, err := ix.Reconcile(context.Background()); err != nil {
		t.Fatalf("correcting Reconcile: %v", err)
	}

	// The sweep corrects both labels, then the pass consumes exactly one of
	// them. The one still waiting must carry the corrected reason ON DISK: a
	// correction held only in memory is re-applied and discarded every cycle, so
	// the engine keeps ranking backfill as proven drift for as long as it runs.
	q, err := readQueue(ix.cfg.QueuePath)
	if err != nil {
		t.Fatalf("read queue: %v", err)
	}
	if len(q.Items) != 1 {
		t.Fatalf("queue holds %d items, want 1 (one pass should have consumed one): %+v",
			len(q.Items), q.Items)
	}
	if q.Items[0].Reason != "stale-baseline" {
		t.Fatalf("on disk %q still carries reason %q after the reconcile that corrected it",
			q.Items[0].Path, q.Items[0].Reason)
	}
}
