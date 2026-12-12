package indexer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A hung grepai child used to occupy the reconcile loop for the life of the
// process: it produced no error, so deferToTail was never reached and the one
// repository was never deferred. Measured 2026-12-11 on atlas-rolling-zip04,
// 61 of 62 threads parked on futex with zero CPU and no exit.
//
// This test is the regression: with a 1s pass deadline the hung child is
// killed, the pass returns an error, and Reconcile treats it exactly like the
// class that does return (attempts increments, the repository is deferred).
func TestReconcileKillsAHungPassAtTheDeadline(t *testing.T) {
	root := t.TempDir()
	hung := filepath.Join(root, "hung")
	mkRepo(t, hung)
	ix, _ := newTestIndexer(t, root, ModeAuto)
	ix.cfg.PassTimeout = 300 * time.Millisecond

	// A child that never returns. The deadline is what kills it; nothing else
	// in the pass path can.
	t.Setenv("HUNG_REPO", hung)
	script := `#!/bin/sh
if grep -Fq "$HUNG_REPO" "$HOME/.grepai/workspace.yaml"; then
  sleep 600
fi
`
	if err := os.WriteFile(ix.grepaiBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	var res ReconcileResult
	var err error
	go func() {
		res, err = ix.Reconcile(context.Background())
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("reconcile never returned: a hung child still stalls the loop")
	}

	if err == nil {
		t.Fatalf("a timed-out pass was reported as success: %+v", res)
	}
	if res.PassFailed != hung {
		t.Fatalf("timed-out repository not named in the result: %+v", res)
	}
	if got := ix.Status().LastError; !strings.Contains(got, "deadline") {
		t.Fatalf("timeout not visible in status, got %q", got)
	}
	// The failure must reach the queue, or the repository keeps its head rank
	// forever and blocks everything behind it.
	queue, qErr := readQueue(ix.cfg.QueuePath)
	if qErr != nil {
		t.Fatal(qErr)
	}
	if len(queue.Items) != 1 || queue.Items[0].Attempts != 1 {
		t.Fatalf("timeout did not spend an attempt: %+v", queue.Items)
	}
	if !strings.Contains(queue.Items[0].LastError, "deadline") {
		t.Fatalf("queue lost the timeout reason: %+v", queue.Items[0])
	}
}

// A cancelled parent is a shutdown, not a fault: the loop must stop rather
// than spend an attempt and defer the repository. The pass deadline derives
// from the parent context, so the two cancellations are only distinguishable
// at this call site - which is exactly the thing a naive implementation gets
// wrong by treating every cancelled pass as a broken repository.
func TestReconcileTreatsParentCancellationAsShutdown(t *testing.T) {
	root := t.TempDir()
	mkRepo(t, filepath.Join(root, "one"))
	ix, _ := newTestIndexer(t, root, ModeAuto)
	ix.cfg.PassTimeout = time.Hour

	ix.grepaiBin = writeScript(t, ix.grepaiBin, `#!/bin/sh
sleep 600
`)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(200*time.Millisecond, cancel)

	done := make(chan error, 1)
	go func() {
		_, err := ix.Reconcile(ctx)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("parent cancellation was reported as a pass fault: %v", err)
		}
		// A shutdown must not be described as a timeout: an operator reading
		// "exceeded its deadline" goes hunting for a timeout that never fired.
		if strings.Contains(err.Error(), "deadline") {
			t.Fatalf("shutdown was reported as a deadline: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("reconcile never returned after the parent was cancelled")
	}

	queue, err := readQueue(ix.cfg.QueuePath)
	if err != nil {
		t.Fatal(err)
	}
	if len(queue.Items) != 1 || queue.Items[0].Attempts != 0 {
		t.Fatalf("shutdown spent an attempt on a healthy repository: %+v", queue.Items)
	}
}

// The deadline must kill the child's process group, not only the direct child.
// Otherwise grepai's helpers survive the pass and keep consuming CPU while the
// pass reports a timeout.
func TestInvokeKillsTheWholeChildProcessGroup(t *testing.T) {
	dir := t.TempDir()
	ix := &Indexer{cfg: Config{Workspace: "code", PassTimeout: 300 * time.Millisecond}}
	ix.grepaiBin = filepath.Join(dir, "grepai")

	// The shell starts a background grandchild that ignores nothing, then
	// blocks. Killing only the shell leaves the grandchild, so a process-group
	// kill is observably different from a single-process kill.
	pidFile := filepath.Join(dir, "grandchild.pid")
	script := `#!/bin/sh
sleep 600 &
echo $! > ` + pidFile + `
sleep 600
`
	if err := os.WriteFile(ix.grepaiBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), ix.cfg.PassTimeout)
	defer cancel()
	err := ix.invokeGrepaiIndex(ctx, dir, currentIdentity())
	if err == nil {
		t.Fatal("hung child reported success")
	}
	if !strings.Contains(err.Error(), "deadline") {
		t.Fatalf("deadline not named in the error: %v", err)
	}

	raw, readErr := os.ReadFile(pidFile)
	if readErr != nil {
		t.Skipf("child did not record its grandchild pid: %v", readErr)
	}
	pid := strings.TrimSpace(string(raw))
	// The group kill is asynchronous; give the kernel a moment to reap it.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if !processAlive(pid) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("grandchild %s survived the pass deadline: only the parent was killed", pid)
}

// The deadline and a parent shutdown both cancel the pass context, because the
// deadline is derived from the parent. They must not share a message: telling
// an operator a shutdown "exceeded its deadline" sends them hunting a timeout
// that never fired. Reconcile discards this error for a shutdown (it returns
// the bare context error), so the distinction is pinned here, at the function
// that produces it.
func TestInvokeDistinguishesShutdownFromDeadline(t *testing.T) {
	dir := t.TempDir()
	ix := &Indexer{cfg: Config{Workspace: "code", PassTimeout: time.Hour}}
	ix.grepaiBin = writeScript(t, filepath.Join(dir, "grepai"), "#!/bin/sh\nsleep 600\n")

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(200*time.Millisecond, cancel)
	err := ix.invokeGrepaiIndex(ctx, dir, currentIdentity())
	if err == nil {
		t.Fatal("cancelled child reported success")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation not preserved in the error: %v", err)
	}
	if strings.Contains(err.Error(), "deadline") {
		t.Fatalf("a shutdown was described as a deadline: %v", err)
	}
}

func writeScript(t *testing.T, path, body string) string {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// SysProcAttr is one field, so two assignments do not combine - the second
// silently wins. The unmerged work/indexer-ownership branch sets Credential
// there, and when these two branches met, git reported "Automatic merge went
// well" while the group kill was gone: the merged tree failed
// TestInvokeKillsTheWholeChildProcessGroup with "grandchild survived the pass
// deadline". A textual merge cannot see this, so the contract is pinned here.
//
// The resolution of that merge is withProcessGroup(own.credential()): this test
// is what tells the resolver that, and what fails if they write two
// assignments instead.
func TestProcessGroupComposesWithACredential(t *testing.T) {
	cred := &syscall.SysProcAttr{
		Credential: &syscall.Credential{Uid: 1234, Gid: 1234},
	}
	got := withProcessGroup(cred)
	if got == nil {
		t.Fatal("withProcessGroup dropped the attributes")
	}
	if !got.Setpgid {
		t.Fatal("group kill lost when composed with a credential: the pass cannot be cancelled")
	}
	if got.Credential == nil || got.Credential.Uid != 1234 {
		t.Fatalf("ownership lost when composed with the group: %+v", got.Credential)
	}
	// Extending in place must not mutate a nil base into a panic, because the
	// indexer runs as the current user when ownership cannot be resolved.
	if nilBase := withProcessGroup(nil); nilBase == nil || !nilBase.Setpgid {
		t.Fatal("withProcessGroup(nil) did not produce a usable attribute")
	}
}
