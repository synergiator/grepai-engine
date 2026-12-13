package indexer

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestRepoRootOfPicksLongestPrefix: an event has to name the repository it
// happened in, and the only safe rule is the most specific one. A repository
// nested under another (a worktree, a submodule, a checkout inside a checkout)
// must be attributed to itself: attributing it to the enclosing repository
// enqueues the wrong pass and leaves the change unindexed.
func TestRepoRootOfPicksLongestPrefix(t *testing.T) {
	base := t.TempDir()
	outer := filepath.Join(base, "outer")
	mkRepo(t, outer)
	inner := filepath.Join(outer, "inner")
	mkRepo(t, inner)

	candidates := []string{outer, inner}
	if got := repoRootOf(candidates, filepath.Join(inner, "src", "deep")); got != inner {
		t.Fatalf("repoRootOf(inner/src/deep) = %q, want %q (the longest prefix)", got, inner)
	}
	if got := repoRootOf(candidates, filepath.Join(outer, "elsewhere")); got != outer {
		t.Fatalf("repoRootOf(outer/elsewhere) = %q, want %q", got, outer)
	}
	// The repository directory itself is inside itself: an event on the
	// repository root (a rename into place, .git appearing) belongs to it.
	if got := repoRootOf(candidates, inner); got != inner {
		t.Fatalf("repoRootOf(inner) = %q, want %q", got, inner)
	}
	// Containment is by path segment. A sibling whose name merely starts with a
	// candidate's name is a different directory, and claiming it would enqueue
	// an index pass for a repository that did not change.
	sibling := filepath.Join(base, "outer-two")
	if got := repoRootOf([]string{outer}, sibling); got != "" {
		t.Fatalf("repoRootOf(outer-two) = %q, want no attribution", got)
	}
	if got := repoRootOf(nil, outer); got != "" {
		t.Fatalf("repoRootOf with no candidates = %q, want no attribution", got)
	}
}

// TestNotifyUpgradesAnUnattributedSignal: coalescing must not throw away the
// one thing that makes an event useful. An unattributed event can be pending
// when an attributed one arrives (a repository appearing under a container
// directory fires both), and dropping the attribution there costs a full walk
// whenever it is exactly the case the fast path exists for.
func TestNotifyUpgradesAnUnattributedSignal(t *testing.T) {
	w := &Watcher{signal: make(chan string, 1)}

	w.notify("")
	w.notify("/proj/repos/app")
	if got := <-w.signal; got != "/proj/repos/app" {
		t.Fatalf("pending signal is %q, want the attributed repository", got)
	}

	// The reverse must not happen: an unattributed event cannot overwrite a
	// pending attribution.
	w.notify("/proj/repos/app")
	w.notify("")
	if got := <-w.signal; got != "/proj/repos/app" {
		t.Fatalf("an unattributed event replaced the pending %q with %q", "/proj/repos/app", got)
	}
}

func TestEventsReportsTheRepositoryRoot(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "team", "one")
	mkRepo(t, repo)

	w, err := NewWatcher([]string{root}, DefaultExcludeDirs)
	if err != nil {
		t.Skipf("inotify unavailable: %v", err)
	}
	defer w.Close()
	done := make(chan struct{})
	defer close(done)
	go w.Loop(done)
	time.Sleep(150 * time.Millisecond) // let the loop reach its read

	if err := os.MkdirAll(filepath.Join(repo, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	got, ok := waitForRepo(w.Events(), 3*time.Second)
	if !ok {
		t.Fatal("no event for a directory created inside a repository")
	}
	if got != repo {
		t.Fatalf("event reported %q, want the repository root %q", got, repo)
	}

	// A directory that is in no repository cannot be attributed, and the event
	// path must say so rather than guess: an empty name still triggers the
	// reconcile, which is what notices a repository appearing or vanishing.
	if err := os.MkdirAll(filepath.Join(root, "loose", "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	got, ok = waitForRepo(w.Events(), 3*time.Second)
	if !ok {
		t.Fatal("no event for a directory created outside any repository")
	}
	if got != "" {
		t.Fatalf("event outside every repository reported %q, want no attribution", got)
	}
}

// TestEventBurstCollapsesToOneSignal keeps the coalescing the watcher already
// has: a checkout creates hundreds of directories and each signal costs a
// reconcile walk. The payload must not turn the single slot into a queue.
//
// A count alone cannot prove that. A loop wedged on a blocking send also leaves
// exactly one signal pending, so the test also requires the loop to still be
// alive afterwards: a burst must cost one reconcile, not stop the fast path.
func TestEventBurstCollapsesToOneSignal(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	mkRepo(t, repo)

	w, err := NewWatcher([]string{root}, DefaultExcludeDirs)
	if err != nil {
		t.Skipf("inotify unavailable: %v", err)
	}
	defer w.Close()
	done := make(chan struct{})
	defer close(done)
	go w.Loop(done)
	time.Sleep(150 * time.Millisecond)

	// The directories must be created directly in the WATCHED directory. A
	// nested path would land on a subdirectory the watcher has not watched yet,
	// so most creations would produce no inotify event at all and the test would
	// count a burst of one - passing whatever the coalescing did.
	for i := 0; i < 200; i++ {
		if err := os.MkdirAll(filepath.Join(repo, "d"+itoa(i)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Nobody drains while the burst arrives, so the channel can only ever hold
	// what its buffer allows. Give the loop time to consume every event from
	// the kernel, then count what is pending.
	time.Sleep(500 * time.Millisecond)

	pending := 0
	quiet := time.After(300 * time.Millisecond)
drain:
	for {
		select {
		case <-w.Events():
			pending++
		case <-quiet:
			break drain
		}
	}
	if pending != 1 {
		t.Fatalf("%d signals pending after a 200-directory burst, want 1", pending)
	}

	// The loop must still be delivering: a wedged loop also leaves one signal
	// pending, and it would silently disable the fast path for the whole tree.
	if err := os.MkdirAll(filepath.Join(repo, "after"), 0o755); err != nil {
		t.Fatal(err)
	}
	got, ok := waitForRepo(w.Events(), 3*time.Second)
	if !ok {
		t.Fatal("the watcher stopped delivering events after a burst")
	}
	if got != repo {
		t.Fatalf("post-burst event reported %q, want %q", got, repo)
	}
}

// TestEnqueueEventQueuesTheRepository: the event reason exists so the queue says
// why a pass was requested.
func TestEnqueueEventQueuesTheRepository(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "one")
	mkRepo(t, repo)
	ix, _ := newTestIndexer(t, root, ModeAuto)

	queued, err := ix.EnqueueEvent(repo)
	if err != nil {
		t.Fatalf("EnqueueEvent: %v", err)
	}
	if !queued {
		t.Fatal("EnqueueEvent refused a repository under an auto root")
	}
	q, err := readQueue(ix.cfg.QueuePath)
	if err != nil {
		t.Fatal(err)
	}
	if len(q.Items) != 1 {
		t.Fatalf("queue holds %d items, want 1: %+v", len(q.Items), q.Items)
	}
	if q.Items[0].Path != repo || q.Items[0].Reason != "event" {
		t.Fatalf("queued %+v, want %s with reason \"event\"", q.Items[0], repo)
	}

	// A burst of events for the same repository must not add a second entry.
	if _, err := ix.EnqueueEvent(repo); err != nil {
		t.Fatalf("second EnqueueEvent: %v", err)
	}
	q, err = readQueue(ix.cfg.QueuePath)
	if err != nil {
		t.Fatal(err)
	}
	if len(q.Items) != 1 {
		t.Fatalf("a repeated event added an item: %+v", q.Items)
	}
}

// TestEnqueueEventDoesNotOvertakeAJump: an event is background news and must not
// demote what a human asked for. Reconcile holds the pass lock for minutes, so a
// writer that took it would also stall every event.
func TestEnqueueEventDoesNotOvertakeAJump(t *testing.T) {
	root := t.TempDir()
	wanted := filepath.Join(root, "wanted")
	changed := filepath.Join(root, "changed")
	mkRepo(t, wanted)
	mkRepo(t, changed)
	ix, _ := newTestIndexer(t, root, ModeAuto)

	if ok, err := ix.Prioritise(wanted); err != nil || !ok {
		t.Fatalf("Prioritise(wanted) = %v, %v", ok, err)
	}

	// The pass lock is held by a running reconcile. The event path must not wait
	// on it: that lock is held for the whole pass.
	ix.mu.Lock()
	done := make(chan error, 1)
	go func() {
		_, err := ix.EnqueueEvent(changed)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("EnqueueEvent: %v", err)
		}
	case <-time.After(2 * time.Second):
		ix.mu.Unlock()
		t.Fatal("EnqueueEvent waited for the pass lock")
	}
	ix.mu.Unlock()

	q, err := readQueue(ix.cfg.QueuePath)
	if err != nil {
		t.Fatal(err)
	}
	if len(q.Items) != 2 {
		t.Fatalf("queue holds %d items, want 2: %+v", len(q.Items), q.Items)
	}
	if q.Items[0].Path != wanted {
		t.Fatalf("the event overtook the priority jump: %+v", q.Items)
	}
}

// TestEnqueueEventRefusesADirectoryThatIsNotARepository: the watcher reports what
// it resolved, and the queue is the last place that can refuse an item Reconcile
// would drop. An item that is queued and then silently deleted is exactly the
// "looks healthy, indexed nothing" failure the spec forbids.
func TestEnqueueEventRefusesADirectoryThatIsNotARepository(t *testing.T) {
	root := t.TempDir()
	container := filepath.Join(root, "container")
	if err := os.MkdirAll(container, 0o755); err != nil {
		t.Fatal(err)
	}
	ix, _ := newTestIndexer(t, root, ModeAuto)

	queued, err := ix.EnqueueEvent(container)
	if err != nil {
		t.Fatalf("EnqueueEvent: %v", err)
	}
	if queued {
		t.Fatal("EnqueueEvent queued a directory that is not a repository")
	}
	q, err := readQueue(ix.cfg.QueuePath)
	if err != nil {
		t.Fatal(err)
	}
	if len(q.Items) != 0 {
		t.Fatalf("refused event still queued: %+v", q.Items)
	}
}

// TestEnqueueEventRefusesAnUnadmittedRequestRoot: a request-mode root admits
// nothing by appearing, so Reconcile drops any queued path that is not on the
// allowlist. Queueing one here would be the same "accepted, then silently
// discarded" shape as queueing a container directory.
func TestEnqueueEventRefusesAnUnadmittedRequestRoot(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "one")
	mkRepo(t, repo)
	ix, _ := newTestIndexer(t, root, ModeRequest)

	queued, err := ix.EnqueueEvent(repo)
	if err != nil {
		t.Fatalf("EnqueueEvent: %v", err)
	}
	if queued {
		t.Fatal("EnqueueEvent queued a repository no request root admits")
	}
	q, err := readQueue(ix.cfg.QueuePath)
	if err != nil {
		t.Fatal(err)
	}
	if len(q.Items) != 0 {
		t.Fatalf("refused event still queued: %+v", q.Items)
	}

	// Once asked for, the repository is admitted and its events are queueable.
	if ok, err := ix.Admit(repo); err != nil || !ok {
		t.Fatalf("Admit(%s) = %v, %v", repo, ok, err)
	}
	if queued, err := ix.EnqueueEvent(repo); err != nil || !queued {
		t.Fatalf("EnqueueEvent after Admit = %v, %v", queued, err)
	}
}

// TestReconcileDoesNotDropAnEventQueuedDuringAPass covers the window the pass
// opens by design: a pass runs for minutes, the watcher enqueues during it, and
// the pass must not write a memory copy of the queue over that item.
func TestReconcileDoesNotDropAnEventQueuedDuringAPass(t *testing.T) {
	root := t.TempDir()
	first := filepath.Join(root, "aaa")
	second := filepath.Join(root, "zzz")
	mkRepo(t, first)
	mkRepo(t, second)

	ix, dir := newTestIndexer(t, root, ModeAuto)
	gate := filepath.Join(dir, "gate")
	ix.grepaiBin = slowGrepai(t, dir, gate)

	done := make(chan ReconcileResult, 1)
	go func() {
		res, _ := ix.Reconcile(context.Background())
		done <- res
	}()
	// Wait for the pass to be genuinely in flight before enqueueing.
	deadline := time.Now().Add(5 * time.Second)
	for len(readCalls(t, dir)) == 0 {
		if time.Now().After(deadline) {
			closeGate(gate)
			<-done
			t.Fatal("the pass never started")
		}
		time.Sleep(10 * time.Millisecond)
	}

	if _, err := ix.EnqueueEvent(second); err != nil {
		closeGate(gate)
		<-done
		t.Fatalf("EnqueueEvent during a pass: %v", err)
	}
	closeGate(gate)
	res := <-done
	if !res.Indexed {
		t.Fatalf("reconcile did not index anything: %+v", res)
	}

	q, err := readQueue(ix.cfg.QueuePath)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := q.position(second); !ok {
		t.Fatalf("the event queued during the pass was lost: %+v", q.Items)
	}
	if _, ok := q.position(first); ok {
		t.Fatalf("the completed pass is still queued: %+v", q.Items)
	}
}
