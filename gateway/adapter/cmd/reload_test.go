package main

import (
	"context"
	"errors"
	"os"
	"sync"
	"syscall"
	"testing"
	"time"
)

// TestReloadLoopCallsReloadOnSIGHUP is the wiring this feature was missing: the
// pacer could reload, but nothing told it to. A SIGHUP must call reload and must
// NOT stop the process.
func TestReloadLoopCallsReloadOnSIGHUP(t *testing.T) {
	ch := make(chan os.Signal, 1)
	var mu sync.Mutex
	calls := 0
	reload := func() error {
		mu.Lock()
		defer mu.Unlock()
		calls++
		return nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		reloadLoop(ctx, ch, reload)
	}()

	ch <- syscall.SIGHUP

	// Poll rather than sleep a fixed time: the loop is async by design.
	deadline := time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		got := calls
		mu.Unlock()
		if got == 1 {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			<-done
			t.Fatalf("reload called %d times after one SIGHUP, want 1", got)
		}
		time.Sleep(time.Millisecond)
	}

	// A second signal reloads again: it is not a one-shot.
	ch <- syscall.SIGHUP
	deadline = time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		got := calls
		mu.Unlock()
		if got == 2 {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			<-done
			t.Fatalf("reload called %d times after two SIGHUPs, want 2", got)
		}
		time.Sleep(time.Millisecond)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("reloadLoop did not return after its context was cancelled")
	}
}

// TestReloadLoopSurvivesAFailedReload: a rejected config must leave the process
// running. Exiting on a typo would turn an operator mistake into an outage of
// the embedding path.
func TestReloadLoopSurvivesAFailedReload(t *testing.T) {
	ch := make(chan os.Signal, 2)
	var mu sync.Mutex
	var errs []error
	reload := func() error {
		mu.Lock()
		defer mu.Unlock()
		errs = append(errs, errors.New("bad config"))
		return errors.New("bad config")
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		reloadLoop(ctx, ch, reload)
	}()

	ch <- syscall.SIGHUP
	ch <- syscall.SIGHUP

	deadline := time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		n := len(errs)
		mu.Unlock()
		if n == 2 {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			<-done
			t.Fatalf("reload ran %d times after two failed SIGHUPs, want 2 (the loop must keep serving)", n)
		}
		time.Sleep(time.Millisecond)
	}

	cancel()
	<-done
}

// TestReloadLoopIgnoresOtherSignals: only SIGHUP means reload. A SIGINT arriving
// on this channel must not be swallowed here, because the shutdown path owns it.
func TestReloadLoopIgnoresOtherSignals(t *testing.T) {
	ch := make(chan os.Signal, 2)
	var mu sync.Mutex
	calls := 0
	reload := func() error {
		mu.Lock()
		defer mu.Unlock()
		calls++
		return nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		reloadLoop(ctx, ch, reload)
	}()

	ch <- syscall.SIGTERM
	time.Sleep(50 * time.Millisecond)

	mu.Lock()
	got := calls
	mu.Unlock()
	if got != 0 {
		t.Fatalf("reload ran %d times on SIGTERM, want 0", got)
	}

	cancel()
	<-done
}
