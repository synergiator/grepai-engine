package indexer

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// waitForSignal reports whether an event arrives within d.
func waitForSignal(ch <-chan string, d time.Duration) bool {
	select {
	case <-ch:
		return true
	case <-time.After(d):
		return false
	}
}

// waitForRepo returns the next event's repository attribution within d.
func waitForRepo(ch <-chan string, d time.Duration) (string, bool) {
	select {
	case repo := <-ch:
		return repo, true
	case <-time.After(d):
		return "", false
	}
}

// TestWatcherSignalsOnNewDirectory: the fast path exists so a repository that
// appears is noticed in seconds rather than at the next periodic reconcile.
func TestWatcherSignalsOnNewDirectory(t *testing.T) {
	root := t.TempDir()
	w, err := NewWatcher([]string{root}, DefaultExcludeDirs)
	if err != nil {
		t.Skipf("inotify unavailable: %v", err)
	}
	defer w.Close()
	done := make(chan struct{})
	defer close(done)
	go w.Loop(done)
	time.Sleep(150 * time.Millisecond) // let the loop reach its read

	if err := os.MkdirAll(filepath.Join(root, "newrepo"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !waitForSignal(w.Events(), 3*time.Second) {
		t.Fatal("no signal for a new directory")
	}
}

// TestWatcherSignalsOnDeletedDirectory: removing a repository must be noticed
// so its projects can be dropped.
func TestWatcherSignalsOnDeletedDirectory(t *testing.T) {
	root := t.TempDir()
	victim := filepath.Join(root, "victim")
	if err := os.MkdirAll(victim, 0o755); err != nil {
		t.Fatal(err)
	}
	w, err := NewWatcher([]string{root}, DefaultExcludeDirs)
	if err != nil {
		t.Skipf("inotify unavailable: %v", err)
	}
	defer w.Close()
	done := make(chan struct{})
	defer close(done)
	go w.Loop(done)
	time.Sleep(150 * time.Millisecond)

	if err := os.RemoveAll(victim); err != nil {
		t.Fatal(err)
	}
	if !waitForSignal(w.Events(), 3*time.Second) {
		t.Fatal("no signal for a deleted directory")
	}
}

// TestWatcherSkipsMissingRoot: a root that does not exist yet must not stop the
// watcher from covering the roots that do.
func TestWatcherSkipsMissingRoot(t *testing.T) {
	real := t.TempDir()
	w, err := NewWatcher([]string{"/nonexistent/root/xyz", real}, DefaultExcludeDirs)
	if err != nil {
		t.Skipf("inotify unavailable: %v", err)
	}
	defer w.Close()
	done := make(chan struct{})
	defer close(done)
	go w.Loop(done)
	time.Sleep(150 * time.Millisecond)

	if err := os.MkdirAll(filepath.Join(real, "repo"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !waitForSignal(w.Events(), 3*time.Second) {
		t.Fatal("existing root was not watched when a sibling root was missing")
	}
}

// TestWatcherCoalescesBursts: a checkout creates hundreds of directories and
// must not queue hundreds of reconciles. The signal channel holds one slot and
// a burst must not block the loop.
func TestWatcherCoalescesBursts(t *testing.T) {
	root := t.TempDir()
	w, err := NewWatcher([]string{root}, DefaultExcludeDirs)
	if err != nil {
		t.Skipf("inotify unavailable: %v", err)
	}
	defer w.Close()
	done := make(chan struct{})
	defer close(done)
	go w.Loop(done)
	time.Sleep(150 * time.Millisecond)

	for i := 0; i < 200; i++ {
		if err := os.MkdirAll(filepath.Join(root, "d", itoa(i)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if !waitForSignal(w.Events(), 3*time.Second) {
		t.Fatal("no signal for a burst")
	}
	// The loop must still be running: a blocked loop cannot deliver a second
	// event after the channel is drained.
	time.Sleep(100 * time.Millisecond)
	if err := os.MkdirAll(filepath.Join(root, "after"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !waitForSignal(w.Events(), 3*time.Second) {
		t.Fatal("watcher stopped delivering events after a burst")
	}
}

// TestWatcherExcludesNoise keeps node_modules out of the watch set: each
// directory is an inotify watch and the limit is 65536.
func TestWatcherExcludesNoise(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "node_modules", "x", "y"), 0o755); err != nil {
		t.Fatal(err)
	}
	w, err := NewWatcher([]string{root}, DefaultExcludeDirs)
	if err != nil {
		t.Skipf("inotify unavailable: %v", err)
	}
	defer w.Close()

	w.mu.Lock()
	watched := len(w.wds)
	hasNoise := false
	for _, p := range w.wds {
		if filepath.Base(p) == "node_modules" || filepath.Base(p) == "y" {
			hasNoise = true
		}
	}
	w.mu.Unlock()

	if hasNoise {
		t.Fatal("an excluded directory was watched")
	}
	// root and src only.
	if watched != 2 {
		t.Fatalf("watched %d directories, want 2 (root and src)", watched)
	}
}

// TestWatcherDoesNotDescendIntoRepositories is the fix for a real deployment
// failure: watching every directory of every project needed 44,950 watches for
// one root against a 65,536 kernel limit, so 36,536 directories went
// unwatched. Only the directories that CONTAIN repositories are needed, since
// a repository appearing or disappearing fires on its parent.
func TestWatcherDoesNotDescendIntoRepositories(t *testing.T) {
	root := t.TempDir()
	// A container directory with two repositories, each with deep internals.
	container := filepath.Join(root, "team")
	mkRepo(t, filepath.Join(container, "one"))
	mkRepo(t, filepath.Join(container, "two"))
	for _, repo := range []string{"one", "two"} {
		for _, sub := range []string{"src", "src/deep", "src/deep/deeper"} {
			if err := os.MkdirAll(filepath.Join(container, repo, sub), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}

	w, err := NewWatcher([]string{root}, DefaultExcludeDirs)
	if err != nil {
		t.Skipf("inotify unavailable: %v", err)
	}
	defer w.Close()

	w.mu.Lock()
	watched := make(map[string]bool, len(w.wds))
	for _, p := range w.wds {
		watched[p] = true
	}
	w.mu.Unlock()

	// The container and each repository root are watched: a repo's own
	// creation and deletion must be noticed.
	for _, want := range []string{root, container,
		filepath.Join(container, "one"), filepath.Join(container, "two")} {
		if !watched[want] {
			t.Fatalf("expected %s to be watched", want)
		}
	}
	// Nothing inside a repository is watched: that is the 40x saving.
	for p := range watched {
		if strings.Contains(p, "/src") {
			t.Fatalf("descended into a repository: %s", p)
		}
	}
	if len(watched) != 4 {
		t.Fatalf("watched %d directories, want 4 (root, container, two repo roots): %v",
			len(watched), watched)
	}
}
