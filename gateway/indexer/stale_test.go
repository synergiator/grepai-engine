package indexer

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// writeFile writes content and, when mtime is non-zero, sets the file's
// modification time. Tests need to control mtime because the fingerprint is
// built from it: writing two files in the same nanosecond is otherwise not
// guaranteed, and a test that depended on the clock would be flaky.
func writeFile(t *testing.T, path, content string, mtime time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	if !mtime.IsZero() {
		if err := os.Chtimes(path, mtime, mtime); err != nil {
			t.Fatalf("chtimes %s: %v", path, err)
		}
	}
}

// TestFingerprintChangesWhenFileContentChanges is the whole reason this
// function exists: a file edited in place must produce a different
// fingerprint, or the index is never refreshed for the commonest edit there is.
//
// The break it catches: a fingerprint built only from paths and sizes, which
// is unchanged when an edit keeps the byte count (renaming a variable).
func TestFingerprintChangesWhenFileContentChanges(t *testing.T) {
	repo := t.TempDir()
	at := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)

	writeFile(t, filepath.Join(repo, "a.go"), "package a\n", at)
	before, err := fingerprintOf(repo, DefaultExcludeDirs)
	if err != nil {
		t.Fatalf("fingerprintOf: %v", err)
	}

	// Same length, same name, newer mtime: only an edit in place.
	writeFile(t, filepath.Join(repo, "a.go"), "package b\n", at.Add(time.Minute))
	after, err := fingerprintOf(repo, DefaultExcludeDirs)
	if err != nil {
		t.Fatalf("fingerprintOf: %v", err)
	}

	if before == after {
		t.Fatalf("an edited file left the fingerprint unchanged: %+v", before)
	}
}

// TestFingerprintDetectsEditThatKeepsTheNewestMtime pins the per-file mtime
// inside the digest, which max-mtime tracking alone cannot cover.
//
// The break it catches: a digest built from paths and sizes only. The edited
// file is not the newest one, its size is unchanged and no file was added or
// removed, so every other component of the fingerprint stays equal. Only one
// file's mtime pair moving reveals the edit.
//
// This case is real, not contrived: `git checkout`, `cp -p` and rsync all
// restore mtimes from elsewhere, so an edit can land with an mtime older than
// a file indexed earlier in the same tree.
func TestFingerprintDetectsEditThatKeepsTheNewestMtime(t *testing.T) {
	repo := t.TempDir()
	newest := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	older := newest.Add(-time.Hour)

	writeFile(t, filepath.Join(repo, "a.go"), "package a\n", newest)
	writeFile(t, filepath.Join(repo, "z.go"), "package z\n", older)

	before, err := fingerprintOf(repo, DefaultExcludeDirs)
	if err != nil {
		t.Fatalf("fingerprintOf: %v", err)
	}

	// Same length, still older than a.go, so NewestMtime and Bytes hold.
	writeFile(t, filepath.Join(repo, "z.go"), "package y\n", older.Add(30*time.Minute))
	after, err := fingerprintOf(repo, DefaultExcludeDirs)
	if err != nil {
		t.Fatalf("fingerprintOf: %v", err)
	}

	if before.Files != after.Files || before.Bytes != after.Bytes || before.NewestMtime != after.NewestMtime {
		t.Fatalf("test setup is wrong: only the digest should differ, got %+v then %+v", before, after)
	}
	if before.Equal(after) {
		t.Fatalf("an edit in a non-newest file left the fingerprint equal: %+v", before)
	}
}

// TestFingerprintChangesWhenFileAppearsOrGoes: adding or deleting a file must
// move the fingerprint. The break it catches: a fingerprint that only tracks
// the newest mtime, which a deletion does not change.
func TestFingerprintChangesWhenFileAppearsOrGoes(t *testing.T) {
	repo := t.TempDir()
	at := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	writeFile(t, filepath.Join(repo, "keep.go"), "package keep\n", at)

	base, err := fingerprintOf(repo, DefaultExcludeDirs)
	if err != nil {
		t.Fatalf("fingerprintOf: %v", err)
	}

	writeFile(t, filepath.Join(repo, "added.go"), "package added\n", at.Add(-time.Hour))
	withFile, err := fingerprintOf(repo, DefaultExcludeDirs)
	if err != nil {
		t.Fatalf("fingerprintOf: %v", err)
	}
	// The added file is OLDER than the existing one, so only the file count
	// can reveal it. A max-mtime fingerprint passes this by accident and
	// fails the deletion half below.
	if base == withFile {
		t.Fatalf("an older added file left the fingerprint unchanged: %+v", base)
	}

	if err := os.Remove(filepath.Join(repo, "added.go")); err != nil {
		t.Fatal(err)
	}
	afterDelete, err := fingerprintOf(repo, DefaultExcludeDirs)
	if err != nil {
		t.Fatalf("fingerprintOf: %v", err)
	}
	if withFile == afterDelete {
		t.Fatalf("a deletion left the fingerprint unchanged: %+v", withFile)
	}
}

// TestFingerprintIsStableAcrossWalks: two walks of an untouched tree must
// agree, or every reconcile would reindex everything. This is the guard that
// keeps the feature from becoming a permanent full-estate reindex loop.
func TestFingerprintIsStableAcrossWalks(t *testing.T) {
	repo := t.TempDir()
	at := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	writeFile(t, filepath.Join(repo, "a.go"), "package a\n", at)
	writeFile(t, filepath.Join(repo, "sub", "b.go"), "package b\n", at.Add(-time.Minute))

	first, err := fingerprintOf(repo, DefaultExcludeDirs)
	if err != nil {
		t.Fatalf("fingerprintOf: %v", err)
	}
	second, err := fingerprintOf(repo, DefaultExcludeDirs)
	if err != nil {
		t.Fatalf("fingerprintOf: %v", err)
	}
	if first != second {
		t.Fatalf("an untouched tree produced two fingerprints: %+v then %+v", first, second)
	}
	if first.Files != 2 {
		t.Fatalf("fingerprint counted %d files, want 2", first.Files)
	}
}

// TestFingerprintIgnoresIndexerOwnState is the measured trap, not a
// hypothetical: 215 of 321 repositories report as git-dirty on this estate and
// all but 11 of those are grepai's own .grepai directory plus node_modules.
// A fingerprint that counted them would enqueue two thirds of the workspace on
// every sweep forever, because grepai rewrites its state on every pass.
func TestFingerprintIgnoresIndexerOwnState(t *testing.T) {
	repo := t.TempDir()
	at := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	writeFile(t, filepath.Join(repo, "a.go"), "package a\n", at)

	base, err := fingerprintOf(repo, DefaultExcludeDirs)
	if err != nil {
		t.Fatalf("fingerprintOf: %v", err)
	}

	// Exactly what grepai writes into a checkout it has indexed, plus the
	// dependency directory DefaultExcludeDirs already names.
	writeFile(t, filepath.Join(repo, ".grepai", "config.yaml"), "version: 1\n", at.Add(time.Hour))
	writeFile(t, filepath.Join(repo, ".grepai", "stats.json"), "{}\n", at.Add(time.Hour))
	writeFile(t, filepath.Join(repo, "node_modules", "x", "index.js"), "module.exports=1\n", at.Add(time.Hour))
	writeFile(t, filepath.Join(repo, ".git", "HEAD"), "ref: refs/heads/main\n", at.Add(time.Hour))

	after, err := fingerprintOf(repo, DefaultExcludeDirs)
	if err != nil {
		t.Fatalf("fingerprintOf: %v", err)
	}
	if base != after {
		t.Fatalf("the indexer's own state moved the fingerprint: %+v then %+v", base, after)
	}
}

// TestFingerprintSkipsSymlinks: a symlink is not content. Counting it would
// make the fingerprint depend on whether the target happens to exist, and
// following one risks a cycle that walks outside the repository.
func TestFingerprintSkipsSymlinks(t *testing.T) {
	repo := t.TempDir()
	at := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	writeFile(t, filepath.Join(repo, "a.go"), "package a\n", at)

	base, err := fingerprintOf(repo, DefaultExcludeDirs)
	if err != nil {
		t.Fatalf("fingerprintOf: %v", err)
	}
	if err := os.Symlink(repo, filepath.Join(repo, "loop")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	after, err := fingerprintOf(repo, DefaultExcludeDirs)
	if err != nil {
		t.Fatalf("fingerprintOf: %v", err)
	}
	if base != after {
		t.Fatalf("a symlink changed the fingerprint: %+v then %+v", base, after)
	}
}
