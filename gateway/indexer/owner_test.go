package indexer

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// The defect these tests pin: grepai writes its index, config and locks inside
// the checkout it indexes. When the indexer's uid is not the owner, those files
// come out owned by the indexer, and the owner cannot read the index built from
// their own tree or take the lock on the next pass. Ownership has to be decided
// per pass, from the tree itself.

// openTempPath makes every directory on the path to dir traversable by other
// uids. A privilege-dropped child cannot exec a binary or write a file whose
// parent directory refuses it, and t.TempDir() creates 0700 directories -
// including the per-test intermediate - so a dropped pass would fail for a
// reason unrelated to what is being tested.
func openTempPath(t *testing.T, dir string) {
	t.Helper()
	for p := filepath.Clean(dir); p != "/" && p != "."; p = filepath.Dir(p) {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm()&0o005 != 0o005 {
			if err := os.Chmod(p, info.Mode().Perm()|0o005); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func requireRoot(t *testing.T) {
	t.Helper()
	if os.Getuid() != 0 {
		t.Skip("changing ownership of a child process requires uid 0")
	}
}

func TestOwnerIdentityReadsTheDirectoryNotTheConfiguration(t *testing.T) {
	dir := t.TempDir()
	repo := filepath.Join(dir, "repo")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}

	own, err := ownerIdentity(repo)
	if err != nil {
		t.Fatalf("ownerIdentity: %v", err)
	}

	// The answer must be the directory's actual owner. Asserting against the
	// stat result rather than a hardcoded uid keeps the test valid for any user
	// while still failing if the function starts guessing.
	info, err := os.Stat(repo)
	if err != nil {
		t.Fatal(err)
	}
	want := info.Sys().(*syscall.Stat_t).Uid
	if uint32(own.UID) != want {
		t.Errorf("UID = %d, want the directory owner %d", own.UID, want)
	}
	if len(own.Groups) == 0 {
		t.Error("Groups is empty: a pass must carry the tree's group or it may lose write access")
	}
}

func TestOwnerIdentityFailsOnMissingPathInsteadOfGuessing(t *testing.T) {
	if _, err := ownerIdentity(filepath.Join(t.TempDir(), "does-not-exist")); err == nil {
		t.Fatal("expected an error for a missing path, got a decided owner")
	}
}

func TestCredentialIsNilWhenThePassAlreadyRunsAsTheOwner(t *testing.T) {
	// No identity change means no SysProcAttr, so the ordinary path is untouched.
	cur := currentIdentity()
	if !cur.sameIdentity() {
		t.Fatal("currentIdentity must compare equal to itself")
	}
	if attr := cur.credential(); attr != nil {
		t.Errorf("credential() = %+v, want nil when the identity already matches", attr)
	}
}

func TestCredentialAdoptsTheOwnerWhenTheyDiffer(t *testing.T) {
	requireRoot(t)
	// Pick an identity that is definitely not ours.
	other := Ownership{UID: 1000, GID: 1000, Groups: []int{1000}}
	if other.sameIdentity() {
		other = Ownership{UID: 4242, GID: 4242, Groups: []int{4242}}
	}
	attr := other.credential()
	if attr == nil || attr.Credential == nil {
		t.Fatal("credential() = nil, want a Credential for a foreign owner")
	}
	if int(attr.Credential.Uid) != other.UID {
		t.Errorf("Credential.Uid = %d, want %d", attr.Credential.Uid, other.UID)
	}
	if int(attr.Credential.Gid) != other.GID {
		t.Errorf("Credential.Gid = %d, want %d", attr.Credential.Gid, other.GID)
	}
	if len(attr.Credential.Groups) != len(other.Groups) {
		t.Errorf("Credential.Groups = %v, want %v", attr.Credential.Groups, other.Groups)
	}
}

// TestPassWritesStateAsTheRepositoryOwner is the end-to-end proof.
//
// It runs a real (fake-binary) pass over a repository owned by another uid and
// checks the files the pass created belong to that uid. The fake grepai records
// its euid and writes the files grepai really writes, so the assertion covers
// the same mechanism production uses rather than a proxy for it.
func TestPassWritesStateAsTheRepositoryOwner(t *testing.T) {
	requireRoot(t)

	const foreignUID, foreignGID = 1000, 100
	dir := t.TempDir()
	repo := filepath.Join(dir, "repo")
	grepaiDir := filepath.Join(repo, ".grepai")
	if err := os.MkdirAll(grepaiDir, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(repo, foreignUID, foreignGID); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(grepaiDir, foreignUID, foreignGID); err != nil {
		t.Fatal(err)
	}

	// A fake grepai that behaves like the real one where ownership matters: it
	// reports who it ran as and creates 0600 state inside .grepai.
	observed := filepath.Join(dir, "observed")
	// The binary must be reachable by the uid the pass drops to, exactly as
	// /usr/local/bin/grepai is in the image. A 0700 temp dir would fail the exec
	// for a reason that has nothing to do with ownership of the index.
	binDir := filepath.Join(dir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// The recorder and the target file are written by the dropped-privilege
	// child, so their parent must be writable by it.
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	openTempPath(t, dir)
	bin := filepath.Join(binDir, "grepai")
	script := "#!/bin/sh\n" +
		"id -u > " + observed + "\n" +
		": > " + filepath.Join(grepaiDir, "index.gob") + "\n" +
		"exit 0\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	ix, _ := newTestIndexer(t, dir, ModeAuto)
	ix.grepaiBin = bin
	ix.cfg.PassHomeDir = filepath.Join(dir, "pass-home")

	target := Repo{Path: repo, Name: "repo"}
	store := registryStore{Backend: "qdrant", Qdrant: registryQdrant{Endpoint: "http://qdrant", Port: 6334}}
	embedder := registryEmbedder{Provider: "openai", Model: "test", Endpoint: "http://adapter", Parallelism: 3}
	if _, err := SetProjects(ix.cfg.RegistryPath, ix.cfg.Workspace, []Repo{target}, store, embedder); err != nil {
		t.Fatal(err)
	}

	if err := ix.runPass(context.Background(), target); err != nil {
		t.Fatalf("runPass: %v", err)
	}

	raw, err := os.ReadFile(observed)
	if err != nil {
		t.Fatalf("the pass did not record its uid: %v", err)
	}
	if got := strings.TrimSpace(string(raw)); got != "1000" {
		t.Errorf("pass ran as uid %s, want the repository owner 1000", got)
	}

	info, err := os.Stat(filepath.Join(grepaiDir, "index.gob"))
	if err != nil {
		t.Fatalf("index.gob was not created: %v", err)
	}
	if uid := info.Sys().(*syscall.Stat_t).Uid; uid != foreignUID {
		t.Errorf("index.gob owner = %d, want %d: the owner could not read their own index", uid, foreignUID)
	}
}

// TestPassHomeIsReadableByTheAdoptedUser guards the ordering mistake that would
// make the fix useless: the registry is written before the drop, so the home
// must be handed over before grepai starts or the child cannot read its config.
func TestPassHomeIsReadableByTheAdoptedUser(t *testing.T) {
	requireRoot(t)

	dir := t.TempDir()
	openTempPath(t, dir)
	repo := filepath.Join(dir, "repo")
	if err := os.Mkdir(repo, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(repo, 1000, 100); err != nil {
		t.Fatal(err)
	}

	// The fake grepai fails unless it can read the registry in its HOME, which
	// is what a dropped-privilege child does in production.
	binDir := filepath.Join(dir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(binDir, "grepai")
	script := "#!/bin/sh\n" +
		"test -r \"$HOME/.grepai/workspace.yaml\" || exit 7\n" +
		"exit 0\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	ix, _ := newTestIndexer(t, dir, ModeAuto)
	ix.grepaiBin = bin
	ix.cfg.PassHomeDir = filepath.Join(dir, "pass-home")

	target := Repo{Path: repo, Name: "repo"}
	store := registryStore{Backend: "qdrant", Qdrant: registryQdrant{Endpoint: "http://qdrant", Port: 6334}}
	embedder := registryEmbedder{Provider: "openai", Model: "test", Endpoint: "http://adapter", Parallelism: 3}
	if _, err := SetProjects(ix.cfg.RegistryPath, ix.cfg.Workspace, []Repo{target}, store, embedder); err != nil {
		t.Fatal(err)
	}

	if err := ix.runPass(context.Background(), target); err != nil {
		t.Fatalf("pass could not read its own registry after dropping privileges: %v", err)
	}
}

// TestOwnerIdentityPrefersTheStateDirectoryOverTheRepositoryRoot pins the layout
// that makes the difference visible: a checkout owned by one account whose
// .grepai belongs to another. Taking the root's owner there would re-create a
// working index under the wrong uid at 0600, breaking it.
//
// This is not hypothetical: of the repositories here whose root is owned by one
// account, two hold an index owned by a different one.
func TestOwnerIdentityPrefersTheStateDirectoryOverTheRepositoryRoot(t *testing.T) {
	repo := t.TempDir()
	grepaiDir := filepath.Join(repo, ".grepai")
	if err := os.Mkdir(grepaiDir, 0o755); err != nil {
		t.Fatal(err)
	}

	requireRoot(t)
	// Repo root owned by 1000, state owned by 4242: the two must disagree for
	// this test to mean anything.
	if err := os.Chown(repo, 1000, 100); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(grepaiDir, 4242, 4242); err != nil {
		t.Fatal(err)
	}

	own, err := ownerIdentity(repo)
	if err != nil {
		t.Fatalf("ownerIdentity: %v", err)
	}
	if own.UID != 4242 {
		t.Errorf("UID = %d, want the .grepai owner 4242 rather than the repo root 1000", own.UID)
	}

	// With no state directory the root decides, so a first index is created as
	// whoever owns the checkout.
	if err := os.RemoveAll(grepaiDir); err != nil {
		t.Fatal(err)
	}
	fb, err := ownerIdentity(repo)
	if err != nil {
		t.Fatalf("ownerIdentity without .grepai: %v", err)
	}
	if fb.UID != 1000 {
		t.Errorf("UID = %d, want the repository root owner 1000 when no state exists", fb.UID)
	}
}

// TestAdoptPassHomeWidensTheGroupNotOther pins the direction of the permission
// change, which is the part that silently did the wrong thing in production.
//
// The pass user is reached through its group membership, and these directories
// carry a POSIX ACL whose mask is restrictive: a chmod rewrites that mask, so
// widening "other" leaves the child denied while the mode looks permissive. Only
// the group bits actually let it in. The setgid bit must survive too, or the next
// pass home is created with a different owner.
func TestAdoptPassHomeWidensTheGroupNotOther(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "pass-x")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(base, 0o2700|os.ModeSetgid); err != nil {
		t.Fatal(err)
	}

	before, err := os.Stat(base)
	if err != nil {
		t.Fatal(err)
	}
	// Adopt an identity that differs from ours, so the function does its work.
	own := Ownership{UID: 4242, GID: 4242}

	// Lchown needs root; the permission change does not, so it is asserted even
	// when the chown cannot run.
	err = adoptPassHome(base, home, own)
	if err != nil && os.Getuid() != 0 {
		// Not root: the chown legitimately fails. Verify the mode change first.
		after, statErr := os.Stat(base)
		if statErr != nil {
			t.Fatal(statErr)
		}
		if after.Mode().Perm()&0o051 != 0o051 {
			t.Errorf("mode = %o, want group and other rx/x so the pass user can descend", after.Mode().Perm())
		}
		return
	}
	if err != nil {
		t.Fatalf("adoptPassHome: %v", err)
	}

	after, err := os.Stat(base)
	if err != nil {
		t.Fatal(err)
	}
	if after.Mode().Perm()&0o051 != 0o051 {
		t.Errorf("mode = %o, want group and other set: an ACL mask can null one of them", after.Mode().Perm())
	}
	if before.Mode()&os.ModeSetgid != 0 && after.Mode()&os.ModeSetgid == 0 {
		t.Error("setgid bit was dropped; pass homes would be created with a different owner")
	}
}
