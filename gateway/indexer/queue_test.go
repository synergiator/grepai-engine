package indexer

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// TestQueueEnqueueIsIdempotentByPath checks that a repository already waiting
// is not queued twice and does not lose its place, its attempt count or the
// error it is carrying.
func TestQueueEnqueueIsIdempotentByPath(t *testing.T) {
	q := &Queue{}
	if !q.enqueue("/proj/one", "discover") {
		t.Fatal("first enqueue must report a new item")
	}
	if q.enqueue("/proj/one", "event") {
		t.Fatal("second enqueue of the same path must not report a new item")
	}
	if len(q.Items) != 1 {
		t.Fatalf("len(Items) = %d, want 1", len(q.Items))
	}
	if pos, ok := q.position("/proj/one"); !ok || pos != 1 {
		t.Fatalf("position = %d, %v; want 1, true", pos, ok)
	}
	item := q.Items[0]
	if item.Attempts != 0 || item.LastError != "" {
		t.Fatalf("existing item was rewritten: %+v", item)
	}
	if item.Reason != "discover" {
		t.Fatalf("Reason = %q, want the reason it was first queued with", item.Reason)
	}
}

// TestQueuePrioritiseMovesToFrontAndDedupes checks that a jump moves an
// already-queued repository to the head without duplicating it.
func TestQueuePrioritiseMovesToFrontAndDedupes(t *testing.T) {
	q := &Queue{}
	q.enqueue("/proj/a", "discover")
	q.enqueue("/proj/b", "discover")
	q.enqueue("/proj/c", "discover")

	if !q.prioritise("/proj/c", "priority") {
		t.Fatal("prioritise must report that the head changed")
	}
	if len(q.Items) != 3 {
		t.Fatalf("len(Items) = %d, want 3", len(q.Items))
	}
	head, ok := q.head()
	if !ok {
		t.Fatal("queue has no head")
	}
	if head.Path != "/proj/c" {
		t.Fatalf("head = %q, want /proj/c", head.Path)
	}
	if head.Reason != "priority" {
		t.Fatalf("head Reason = %q, want priority", head.Reason)
	}
}

// TestQueueSurvivesMissingFile checks the first run of the process: no queue
// file yet is an empty queue, not an error.
func TestQueueSurvivesMissingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "queue.json")
	q, err := readQueue(path)
	if err != nil {
		t.Fatalf("readQueue: %v", err)
	}
	if q == nil {
		t.Fatal("readQueue returned a nil queue")
	}
	if len(q.Items) != 0 {
		t.Fatalf("len(Items) = %d, want 0", len(q.Items))
	}
}

// TestQueueRemoveDropsOnlyThatPath checks removal keeps the order of the rest
// and reports an absent path as not removed.
func TestQueueRemoveDropsOnlyThatPath(t *testing.T) {
	q := &Queue{}
	q.enqueue("/proj/a", "discover")
	q.enqueue("/proj/b", "discover")
	q.enqueue("/proj/c", "discover")

	if !q.remove("/proj/b") {
		t.Fatal("remove(/proj/b) must report the path was there")
	}
	if q.remove("/proj/b") {
		t.Fatal("remove of an absent path must report false")
	}
	if len(q.Items) != 2 {
		t.Fatalf("len(Items) = %d, want 2", len(q.Items))
	}
	if q.Items[0].Path != "/proj/a" || q.Items[1].Path != "/proj/c" {
		t.Fatalf("order = %q,%q; want /proj/a,/proj/c", q.Items[0].Path, q.Items[1].Path)
	}
}

// TestQueueDeferToTailAfterMaxAttempts checks the retry policy: a failing
// repository keeps its place with an incremented attempt count until it has
// spent maxAttempts, and only then moves behind the rest.
func TestQueueDeferToTailAfterMaxAttempts(t *testing.T) {
	q := &Queue{}
	q.enqueue("/proj/a", "discover")
	q.enqueue("/proj/b", "discover")
	q.enqueue("/proj/c", "discover")

	fail := errors.New("boom")
	for attempt := 1; attempt <= 3; attempt++ {
		moved := q.deferToTail("/proj/a", fail, 3)
		if attempt < 3 && moved {
			t.Fatalf("attempt %d moved /proj/a to the tail early", attempt)
		}
		if attempt == 3 && !moved {
			t.Fatal("attempt 3 must move /proj/a to the tail")
		}
		pos, ok := q.position("/proj/a")
		if !ok {
			t.Fatalf("attempt %d: /proj/a left the queue", attempt)
		}
		if attempt < 3 && pos != 1 {
			t.Fatalf("attempt %d: position = %d, want 1", attempt, pos)
		}
		if q.Items[pos-1].Attempts != attempt {
			t.Fatalf("attempt %d: Attempts = %d", attempt, q.Items[pos-1].Attempts)
		}
		if q.Items[pos-1].LastError != "boom" {
			t.Fatalf("attempt %d: LastError = %q", attempt, q.Items[pos-1].LastError)
		}
	}

	if pos, _ := q.position("/proj/a"); pos != 3 {
		t.Fatalf("position = %d, want 3 after moving to the tail", pos)
	}
	head, _ := q.head()
	if head.Path != "/proj/b" {
		t.Fatalf("head = %q, want /proj/b", head.Path)
	}
}

// TestQueuePositionIsOneBased checks the reported position is what a human
// reads in a numbered list, and that a path not queued is reported absent.
func TestQueuePositionIsOneBased(t *testing.T) {
	q := &Queue{}
	q.enqueue("/proj/a", "discover")
	q.enqueue("/proj/b", "discover")

	if pos, ok := q.position("/proj/a"); !ok || pos != 1 {
		t.Fatalf("position(/proj/a) = %d, %v; want 1, true", pos, ok)
	}
	if pos, ok := q.position("/proj/b"); !ok || pos != 2 {
		t.Fatalf("position(/proj/b) = %d, %v; want 2, true", pos, ok)
	}
	if pos, ok := q.position("/proj/missing"); ok || pos != 0 {
		t.Fatalf("position(/proj/missing) = %d, %v; want 0, false", pos, ok)
	}
}

// TestQueuePrioritySurvivesReload checks the anti-goal: a jump requested while
// a pass is running reaches disk, so a restart does not silently undo it.
func TestQueuePrioritySurvivesReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "queue.json")

	q := &Queue{}
	q.enqueue("/proj/a", "discover")
	q.enqueue("/proj/b", "discover")
	q.enqueue("/proj/c", "discover")
	q.prioritise("/proj/c", "priority")
	if err := writeQueue(path, q); err != nil {
		t.Fatalf("writeQueue: %v", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("mode = %o, want 600", mode)
	}

	reloaded, err := readQueue(path)
	if err != nil {
		t.Fatalf("readQueue: %v", err)
	}
	head, ok := reloaded.head()
	if !ok {
		t.Fatal("reloaded queue has no head")
	}
	if head.Path != "/proj/c" {
		t.Fatalf("head = %q after reload, want /proj/c", head.Path)
	}
	if len(reloaded.Items) != 3 {
		t.Fatalf("len(Items) = %d after reload, want 3", len(reloaded.Items))
	}
	if head.Queued.IsZero() {
		t.Fatal("Queued was not persisted")
	}
}

// TestQueueEnqueueBurstIsOneItem checks a burst of triggers for one repository
// collapses into the single pass it needs.
func TestQueueEnqueueBurstIsOneItem(t *testing.T) {
	q := &Queue{}
	added := 0
	for i := 0; i < 500; i++ {
		if q.enqueue("/proj/hot", "event") {
			added++
		}
	}
	if added != 1 {
		t.Fatalf("new items = %d, want 1", added)
	}
	if len(q.Items) != 1 {
		t.Fatalf("len(Items) = %d, want 1", len(q.Items))
	}
	if pos, ok := q.position("/proj/hot"); !ok || pos != 1 {
		t.Fatalf("position = %d, %v; want 1, true", pos, ok)
	}
}

// TestQueueAdmitsAheadOfBaselineButBehindAJump pins the three ranks the queue
// has to keep distinct.
//
// The case it exists for was measured on the deploying estate: when drift
// detection shipped, all 322 already-indexed repositories had no fingerprint,
// so the first sweep queued every one of them and a fresh edit arrived at the
// tail -- behind ~11 hours of passes that could only discover they had nothing
// to do. A proven change has to reach the index before work that is merely
// waiting for its turn.
//
// Rank, highest first, and each is pinned by an existing test:
//
//	priority  a human asked for it                 (jump)
//	stale     the tree provably changed since its pass
//	baseline  queued with no evidence either way   (discover, event)
func TestQueueAdmitsAheadOfBaselineButBehindAJump(t *testing.T) {
	q := &Queue{}
	q.enqueue("/proj/discovered", "discover")
	q.enqueue("/proj/baseline", "stale-baseline")
	q.enqueue("/proj/evented", "event")

	if !q.admit("/proj/changed", "stale") {
		t.Fatal("admit reported the changed repository as already queued")
	}
	if got := q.Items[0].Path; got != "/proj/changed" {
		t.Fatalf("head = %q, want the changed repository ahead of the baseline", got)
	}
	if len(q.Items) != 4 {
		t.Fatalf("queue holds %d items, want 4: %+v", len(q.Items), q.Items)
	}

	// A human request still outranks a detected change.
	q.admit("/proj/asked", "priority")
	if got := q.Items[0].Path; got != "/proj/asked" {
		t.Fatalf("head = %q, want the human request ahead of the detected change", got)
	}

	// Baseline items keep the order they arrived in, behind the change.
	var tail []string
	for _, item := range q.Items[2:] {
		tail = append(tail, item.Path)
	}
	want := []string{"/proj/discovered", "/proj/baseline", "/proj/evented"}
	if len(tail) != len(want) {
		t.Fatalf("tail = %v, want %v", tail, want)
	}
	for i := range want {
		if tail[i] != want[i] {
			t.Fatalf("tail = %v, want %v (baseline order must be preserved)", tail, want)
		}
	}
}

// TestQueueCorrectsARankThatIsNoLongerJustified is the case the live
// deployment produced.
//
// The queue is persisted, so it outlives the binary that wrote it. Ranking was
// changed to distinguish a proven change from an un-fingerprinted backfill, but
// a queue written by the previous build already held 278 backfill entries
// labelled "stale" -- and the rule "move an item only when the new reason
// outranks the one it holds" then refused to correct them. They stayed ranked
// as proven drift and kept overtaking real changes.
//
// A reason that no longer matches the evidence is a stale label, not a claim to
// defend: it must be corrected in place, without changing the item's position
// among its peers beyond what the corrected rank implies.
func TestQueueCorrectsARankThatIsNoLongerJustified(t *testing.T) {
	q := &Queue{}
	// A queue written by the previous build: two backfill repositories that
	// were labelled with the reason that outranks them.
	q.Items = []QueueItem{
		{Path: "/proj/backfill-a", Reason: "stale"},
		{Path: "/proj/backfill-b", Reason: "stale"},
	}

	for _, path := range []string{"/proj/backfill-a", "/proj/backfill-b"} {
		if reported := q.admit(path, "stale-baseline"); reported {
			t.Fatalf("correcting %q reported it as newly added", path)
		}
	}
	if len(q.Items) != 2 {
		t.Fatalf("queue holds %d items, want 2: %+v", len(q.Items), q.Items)
	}
	for _, item := range q.Items {
		if item.Reason != "stale-baseline" {
			t.Fatalf("%q still carries reason %q after the evidence no longer justifies it", item.Path, item.Reason)
		}
	}
	// Arrival order is preserved: the correction changes rank, not queue order
	// among items that share the corrected rank.
	if q.Items[0].Path != "/proj/backfill-a" || q.Items[1].Path != "/proj/backfill-b" {
		t.Fatalf("correction reordered peers: %+v", q.Items)
	}

	// A correction must never *promote* work by relabelling it, and a proven
	// change still outranks the corrected items.
	q.admit("/proj/changed", "stale")
	if q.Items[0].Path != "/proj/changed" {
		t.Fatalf("head = %q, want the proven change ahead of the corrected backfill", q.Items[0].Path)
	}
}
