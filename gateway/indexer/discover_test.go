package indexer

import (
	"os"
	"path/filepath"
	"testing"
)

// mkRepo creates a directory that looks like a repository root.
func mkRepo(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(path, ".git"), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
}

// mkWorktree creates a directory whose .git is a FILE, which is how git marks
// a linked worktree and a submodule. Discovery must treat it as a boundary
// exactly like a directory .git.
func mkWorktree(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(filepath.Join(path, ".git"), []byte("gitdir: /elsewhere\n"), 0o644); err != nil {
		t.Fatalf("write .git file: %v", err)
	}
}

func names(repos []Repo) map[string]string {
	out := make(map[string]string, len(repos))
	for _, r := range repos {
		out[r.Path] = r.Name
	}
	return out
}

func TestDiscoverFindsRepositories(t *testing.T) {
	root := t.TempDir()
	a := filepath.Join(root, "alpha")
	b := filepath.Join(root, "nested", "beta")
	mkRepo(t, a)
	mkRepo(t, b)
	// A plain directory is not a repository.
	if err := os.MkdirAll(filepath.Join(root, "notarepo", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}

	got, err := Discover([]Root{{Path: root, Mode: ModeAuto}}, nil, DefaultExcludeDirs)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("found %d repositories, want 2: %v", len(got), names(got))
	}
	n := names(got)
	if n[a] != "alpha" || n[b] != "beta" {
		t.Fatalf("unexpected names: %v", n)
	}
}

// TestDiscoverSkipsNestedRepository is the duplicate-vector defence: a
// worktree inside an indexed repository must not be registered separately,
// because the parent already covers its files.
func TestDiscoverSkipsNestedRepository(t *testing.T) {
	root := t.TempDir()
	parent := filepath.Join(root, "project")
	mkRepo(t, parent)
	nested := filepath.Join(parent, "wt-feature")
	mkWorktree(t, nested)

	got, err := Discover([]Root{{Path: root, Mode: ModeAuto}}, nil, DefaultExcludeDirs)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("want only the outer repository, got %d: %v", len(got), names(got))
	}
	if got[0].Path != parent {
		t.Fatalf("wrong repository: %s", got[0].Path)
	}
}

// TestDiscoverIndexesSiblingWorktree is the requirement's other half: a worktree
// that lives outside its repository is an ordinary directory with its own .git
// and must be indexed in its own right.
func TestDiscoverIndexesSiblingWorktree(t *testing.T) {
	root := t.TempDir()
	main := filepath.Join(root, "repo")
	mkRepo(t, main)
	wt := filepath.Join(root, "repo-wt-feature")
	mkWorktree(t, wt)

	got, err := Discover([]Root{{Path: root, Mode: ModeAuto}}, nil, DefaultExcludeDirs)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("want main and sibling worktree, got %d: %v", len(got), names(got))
	}
}

// TestDuplicateBasenamesGetUniqueNames covers the defect that makes grepai's own
// `workspace add` insufficient: nine real pairs of repositories share a
// basename, and the second is rejected outright.
func TestDuplicateBasenamesGetUniqueNames(t *testing.T) {
	root := t.TempDir()
	a := filepath.Join(root, "team-a", "common")
	b := filepath.Join(root, "team-b", "common")
	mkRepo(t, a)
	mkRepo(t, b)

	got, err := Discover([]Root{{Path: root, Mode: ModeAuto}}, nil, DefaultExcludeDirs)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("want both, got %d", len(got))
	}
	n := names(got)
	if n[a] == n[b] {
		t.Fatalf("names collide: %q==%q", n[a], n[b])
	}
	// The qualifier should say where it lives, not a bare number.
	if n[a] != "team-a-common" || n[b] != "team-b-common" {
		t.Fatalf("expected path-qualified names, got %v", n)
	}
}

// TestRequestModeAdmitsOnlyAllowlisted: a request-mode root contributes nothing
// until a repository is asked for by name.
func TestRequestModeAdmitsOnlyAllowlisted(t *testing.T) {
	root := t.TempDir()
	wanted := filepath.Join(root, "wanted")
	other := filepath.Join(root, "other")
	mkRepo(t, wanted)
	mkRepo(t, other)

	got, err := Discover([]Root{{Path: root, Mode: ModeRequest}}, map[string]bool{wanted: true}, DefaultExcludeDirs)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(got) != 1 || got[0].Path != wanted {
		t.Fatalf("request mode admitted the wrong set: %v", names(got))
	}

	// With nothing allowlisted, a request root is simply empty.
	got, err = Discover([]Root{{Path: root, Mode: ModeRequest}}, nil, DefaultExcludeDirs)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("request mode with an empty allowlist admitted %d", len(got))
	}
}

// TestMissingRootIsNotAnError: /proj/on-demand may not exist yet, and a long-lived
// indexer must not die because a tree has not been created.
func TestMissingRootIsNotAnError(t *testing.T) {
	got, err := Discover([]Root{{Path: "/nonexistent/root/xyz", Mode: ModeAuto}}, nil, DefaultExcludeDirs)
	if err != nil {
		t.Fatalf("missing root must not be fatal: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("found %d under a missing root", len(got))
	}
}

// TestExcludedDirsAreNotWalked keeps node_modules and friends out of the walk;
// they contain no repositories and dominate both time and inotify watches.
func TestExcludedDirsAreNotWalked(t *testing.T) {
	root := t.TempDir()
	mkRepo(t, filepath.Join(root, "real"))
	mkRepo(t, filepath.Join(root, "node_modules", "fakerepo"))

	got, err := Discover([]Root{{Path: root, Mode: ModeAuto}}, nil, DefaultExcludeDirs)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(got) != 1 || filepath.Base(got[0].Path) != "real" {
		t.Fatalf("excluded dir was walked: %v", names(got))
	}
}
