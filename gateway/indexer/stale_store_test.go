package indexer

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// newStaleStore returns a store backed by a temp file, which is the only thing
// the decision needs; the reconcile-level tests cover the wiring.
func newStaleStore(t *testing.T) *indexState {
	t.Helper()
	return &indexState{Path: filepath.Join(t.TempDir(), "index-state.json")}
}

// TestStaleDecidesFromStoredFingerprint is the contract the reconcile uses: a
// repository whose working tree still matches the fingerprint recorded at its
// last pass is not stale, and one that differs is.
//
// The break it catches: a check that compares against a fingerprint of the
// tree as it is now (always equal), or one that treats "has a record" as
// "is current".
func TestStaleDecidesFromStoredFingerprint(t *testing.T) {
	repo := t.TempDir()
	at := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	writeFile(t, filepath.Join(repo, "a.go"), "package a\n", at)

	st := newStaleStore(t)
	current, err := fingerprintOf(repo, DefaultExcludeDirs)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.record(repo, current); err != nil {
		t.Fatalf("record: %v", err)
	}

	stale, why, err := st.stale(repo, DefaultExcludeDirs)
	if err != nil {
		t.Fatalf("stale: %v", err)
	}
	if stale {
		t.Fatalf("a freshly recorded repository reported stale: %s", why)
	}

	writeFile(t, filepath.Join(repo, "a.go"), "package b\n", at.Add(time.Minute))
	stale, why, err = st.stale(repo, DefaultExcludeDirs)
	if err != nil {
		t.Fatalf("stale: %v", err)
	}
	if !stale {
		t.Fatal("an edited repository did not report stale")
	}
	if why == "" {
		t.Fatal("a stale verdict carried no reason, so /status cannot explain it")
	}
}

// TestStaleWithNoRecordIsStale: a repository that has never had a fingerprint
// recorded cannot be shown current, so it is stale. Returning false here would
// make every pre-existing index silently exempt from the check.
func TestStaleWithNoRecordIsStale(t *testing.T) {
	repo := t.TempDir()
	writeFile(t, filepath.Join(repo, "a.go"), "package a\n", time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC))

	st := newStaleStore(t)
	stale, why, err := st.stale(repo, DefaultExcludeDirs)
	if err != nil {
		t.Fatalf("stale: %v", err)
	}
	if !stale {
		t.Fatal("a repository with no recorded fingerprint reported current")
	}
	if why == "" {
		t.Fatal("an unrecorded repository gave no reason")
	}
}

// TestRecordSurvivesReload: the fingerprint has to persist, or every restart
// reindexes the whole workspace. This is the difference between a detector and
// a permanent backfill.
func TestRecordSurvivesReload(t *testing.T) {
	repo := t.TempDir()
	at := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	writeFile(t, filepath.Join(repo, "a.go"), "package a\n", at)

	path := filepath.Join(t.TempDir(), "index-state.json")
	first := &indexState{Path: path}
	fp, err := fingerprintOf(repo, DefaultExcludeDirs)
	if err != nil {
		t.Fatal(err)
	}
	if err := first.record(repo, fp); err != nil {
		t.Fatalf("record: %v", err)
	}

	reloaded, err := loadIndexState(path)
	if err != nil {
		t.Fatalf("loadIndexState: %v", err)
	}
	stale, why, err := reloaded.stale(repo, DefaultExcludeDirs)
	if err != nil {
		t.Fatalf("stale after reload: %v", err)
	}
	if stale {
		t.Fatalf("a persisted fingerprint did not survive the reload: %s", why)
	}
}

// TestRecordDropsVanishedRepositories keeps the state file from growing
// forever with deleted worktrees, and stops a resurrected path from inheriting
// an old fingerprint it never earned.
func TestRecordDropsVanishedRepositories(t *testing.T) {
	st := newStaleStore(t)
	gone := "/nonexistent/repo-that-is-gone"
	if err := st.record(gone, Fingerprint{Files: 3, Digest: "x"}); err != nil {
		t.Fatalf("record: %v", err)
	}

	if err := st.prune([]string{}); err != nil {
		t.Fatalf("prune: %v", err)
	}

	raw, err := os.ReadFile(st.Path)
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	if len(raw) > 0 && containsFold(string(raw), "repo-that-is-gone") {
		t.Fatalf("a pruned repository is still recorded:\n%s", raw)
	}
}

func containsFold(haystack, needle string) bool {
	return len(needle) > 0 && len(haystack) >= len(needle) && indexFold(haystack, needle) >= 0
}

func indexFold(haystack, needle string) int {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if equalFoldAt(haystack[i:i+len(needle)], needle) {
			return i
		}
	}
	return -1
}

func equalFoldAt(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if 'A' <= ca && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if 'A' <= cb && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}
