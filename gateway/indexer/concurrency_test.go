package indexer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// slowGrepai writes a fake grepai that blocks until the named file appears.
// It exists so a reconcile can be held open, deterministically, while another
// goroutine runs. A sleep would work too but would make the test flaky on a
// loaded machine; a file handshake is either satisfied or it is not.
func slowGrepai(t *testing.T, dir, gate string) string {
	t.Helper()
	bin := filepath.Join(dir, "grepai")
	log := filepath.Join(dir, "calls.log")
	script := "#!/bin/sh\n" +
		"echo \"$@\" >> " + log + "\n" +
		"while [ ! -f " + gate + " ]; do sleep 0.01; done\n" +
		"exit 0\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatalf("write slow grepai: %v", err)
	}
	return bin
}

// TestPrioritiseDuringReconcileIsNotLost is the regression test for the
// lost-update race.
//
// Reconcile reads the queue into memory, edits that copy, and writes it back
// after a pass that can take minutes. A Prioritise that read-modify-writes the
// file during that window is overwritten when Reconcile flushes its stale copy,
// so the operator is told "position 1" and then silently loses the jump on the
// very next pass. That is the worst failure shape available here: a success
// reply for work that did not happen.
//
// The interleaving: Reconcile reads [A,B,C], starts indexing A; Prioritise moves
// C to the head and writes [C,A,B]; A's pass completes and Reconcile writes its
// stale view. Without a fix C returns to position 2.
func TestPrioritiseDuringReconcileIsNotLost(t *testing.T) {
	root := t.TempDir()
	gate := filepath.Join(root, "gate")
	a := filepath.Join(root, "aaa")
	b := filepath.Join(root, "bbb")
	c := filepath.Join(root, "ccc")
	for _, p := range []string{a, b, c} {
		mkRepo(t, p)
	}

	ix, _ := newTestIndexer(t, root, ModeAuto)
	// newTestIndexer places its state under a directory it does not create
	// until the first write, so create it before writing the slow fake there.
	stateDir := filepath.Dir(ix.cfg.RegistryPath)
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}
	ix.grepaiBin = slowGrepai(t, stateDir, gate)

	// Seed the queue so the priority target is not merely "not yet queued".
	seed := &Queue{Items: []QueueItem{
		{Path: a, Reason: "discover"},
		{Path: b, Reason: "discover"},
		{Path: c, Reason: "discover"},
	}}
	if err := writeQueue(ix.cfg.QueuePath, seed); err != nil {
		t.Fatalf("seed queue: %v", err)
	}

	done := make(chan ReconcileResult, 1)
	go func() {
		res, _ := ix.Reconcile(context.Background())
		done <- res
	}()

	// Wait until Reconcile is actually inside the pass, which is the window the
	// bug needs. Polling the file the fake writes is the only observable proof
	// without a test-only hook in production code.
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(filepath.Dir(ix.cfg.RegistryPath), "calls.log")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			closeGate(gate)
			t.Fatal("reconcile never started a pass; the test is not exercising the race")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// The pass is now in flight. This is exactly when a human asks to jump.
	moved, err := ix.Prioritise(c)
	if err != nil {
		closeGate(gate)
		t.Fatalf("Prioritise: %v", err)
	}
	if !moved {
		closeGate(gate)
		t.Fatal("Prioritise refused a repo that is queued and on disk")
	}

	closeGate(gate)
	<-done

	after, err := readQueue(ix.cfg.QueuePath)
	if err != nil {
		t.Fatalf("read queue after reconcile: %v", err)
	}
	head, ok := after.head()
	if !ok {
		t.Fatal("queue is empty after reconcile")
	}
	if head.Path != c {
		t.Fatalf("the priority jump was lost: head is %s, want %s (queue: %v)",
			head.Path, c, queuePaths(after))
	}
}

func closeGate(gate string) {
	_ = os.WriteFile(gate, []byte("go"), 0o644)
}

func queuePaths(q *Queue) []string {
	if q == nil {
		return nil
	}
	out := make([]string, 0, len(q.Items))
	for _, it := range q.Items {
		out = append(out, it.Path)
	}
	return out
}

// TestConcurrentPrioritiseKeepsEveryItem is the guard for the lost update
// BETWEEN two priorities, which the reconcile test does not cover.
//
// The detectable failure is item LOSS, not a wrong order. If both targets are
// already in the queue, a stale write still contains both - only the ordering
// differs, and "which of eight simultaneous jumps wins" has no correct answer.
// But when the targets are NOT yet queued (the real first-time case: you ask for
// a repository that has never been indexed), each call ADDS its item to a copy
// it read before the other call wrote. The last writer's copy has only its own
// addition, so the other repositories vanish from the queue entirely - they are
// never indexed and nothing reports it.
//
// The window still has to be widened: the critical section is a whole-file
// read-modify-write, so a few thousand filler entries are what makes the
// goroutines actually interleave. Measured: 6 entries caught the mutant 0/15
// runs.
func TestConcurrentPrioritiseKeepsEveryItem(t *testing.T) {
	root := t.TempDir()
	var real []string
	for _, n := range []string{"aaa", "bbb", "ccc", "ddd", "eee", "fff", "ggg", "hhh"} {
		p := filepath.Join(root, n)
		mkRepo(t, p)
		real = append(real, p)
	}
	ix, _ := newTestIndexer(t, root, ModeAuto)

	// Pad the queue with filler, and deliberately leave the targets OUT of it so
	// each Prioritise has to add its own entry.
	seed := &Queue{}
	for i := 0; i < 4000; i++ {
		seed.Items = append(seed.Items, QueueItem{
			Path: filepath.Join(root, fmt.Sprintf("filler-%05d", i)), Reason: "discover",
		})
	}
	if err := writeQueue(ix.cfg.QueuePath, seed); err != nil {
		t.Fatalf("seed queue: %v", err)
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, p := range real {
		wg.Add(1)
		go func(p string) {
			defer wg.Done()
			<-start
			if _, err := ix.Prioritise(p); err != nil {
				t.Errorf("Prioritise(%s): %v", p, err)
			}
		}(p)
	}
	close(start)
	wg.Wait()

	after, err := readQueue(ix.cfg.QueuePath)
	if err != nil {
		t.Fatalf("read queue: %v", err)
	}
	got := make(map[string]bool, len(after.Items))
	for _, it := range after.Items {
		if got[it.Path] {
			t.Fatalf("duplicate queue entry for %s", it.Path)
		}
		got[it.Path] = true
	}
	for _, p := range real {
		if !got[p] {
			t.Fatalf("%s was LOST from the queue by a concurrent priority write "+
				"(it will never be indexed and nothing reports it)", p)
		}
	}
}
