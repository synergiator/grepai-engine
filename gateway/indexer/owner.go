package indexer

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// Ownership is the decision to run one repository pass as the user who owns
// that repository, rather than as whoever started the indexer.
//
// The problem it solves is not permission to read. It is permission to keep the
// state a pass writes. grepai opens .grepai/writer.lock in place and writes
// index.gob, symbols.gob and config.yaml at 0600. When the indexer runs as root
// over a checkout owned by someone else every one of those files comes out
// root-owned and mode 0600, which leaves the actual user unable to read the
// index built from their own tree and unable to take the lock on the next run:
//
//	failed to open writer lock for project X: permission denied
//	failed to open index file: permission denied
//
// Chowning after the fact cannot fix that, because the next pass re-creates the
// files. The owner has to be right at creation, which means the pass must run as
// the owner.
//
// This is decided per repository, not for the process. One process-wide uid
// would fix the user-owned trees and break every repository owned by somebody
// else: those cannot be written by a foreign uid at all, so they would stop
// indexing. Per-pass keeps every repository working.
type Ownership struct {
	// UID and GID are the identity the pass should run as.
	UID int
	GID int
	// Groups are the supplementary groups the pass needs. A checkout is often
	// writable through a shared group rather than by its owner alone, so the
	// group that owns the tree is carried explicitly.
	Groups []int
}

// ownerIdentity resolves the uid/gid a pass must run as for the repository at
// dir.
//
// It reads the filesystem rather than trusting configuration, because the tree is
// what will be written and its owner is the only correct answer.
//
// The .grepai directory decides when it already exists, and only then does the
// repository root. That order matters: state that is already there was created
// by whoever last indexed, which is not necessarily the owner of the checkout.
// A worktree whose root is owned by one account but whose index belongs to
// another is a real layout here, and taking the root's owner would re-create that
// index under a different uid at mode 0600 - which is the exact failure this
// function exists to prevent, applied to a working index.
//
// A stat failure is returned rather than guessed, because guessing an owner
// would write state as the wrong user.
func ownerIdentity(dir string) (Ownership, error) {
	target := dir
	if info, err := os.Stat(filepath.Join(dir, ".grepai")); err == nil && info.IsDir() {
		target = filepath.Join(dir, ".grepai")
	}
	info, err := os.Stat(target)
	if err != nil {
		return Ownership{}, fmt.Errorf("stat %s: %w", target, err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return Ownership{}, fmt.Errorf("stat %s: no ownership on this platform", target)
	}
	uid, gid := int(st.Uid), int(st.Gid)
	return Ownership{UID: uid, GID: gid, Groups: []int{gid}}, nil
}

// currentIdentity is the identity the indexer is already running as.
func currentIdentity() Ownership {
	return Ownership{UID: os.Getuid(), GID: os.Getgid()}
}

// sameIdentity reports whether the pass already runs as the owner, so the common
// case - a checkout owned by whoever runs the indexer - does no extra work.
func (o Ownership) sameIdentity() bool {
	return o.UID == os.Getuid() && o.GID == os.Getgid()
}

// usable reports whether this identity can actually be adopted.
//
// Only root may change uid. A non-root indexer that finds a repository owned by
// somebody else cannot switch to them, so it keeps its own identity and lets the
// pass fail with the permission error it would have produced anyway. Refusing
// the whole reconcile here would turn one unreadable repository into an
// indexer that does nothing.
func (o Ownership) usable() bool {
	if o.sameIdentity() {
		return true
	}
	return os.Getuid() == 0
}

// credential expresses the identity as the SysProcAttr that makes the child run
// as that user. It is nil when the pass already runs as the owner, so the
// default exec path is untouched.
func (o Ownership) credential() *syscall.SysProcAttr {
	if o.sameIdentity() || !o.usable() {
		return nil
	}
	return &syscall.SysProcAttr{
		Credential: &syscall.Credential{
			Uid:    uint32(o.UID),
			Gid:    uint32(o.GID),
			Groups: toUint32(o.Groups),
		},
	}
}

func toUint32(in []int) []uint32 {
	if len(in) == 0 {
		return nil
	}
	out := make([]uint32, len(in))
	for i, v := range in {
		out[i] = uint32(v)
	}
	return out
}

// adoptPassHome hands the private scratch HOME to the pass identity.
//
// The directory is created by the indexer, which may be root, at 0700, and the
// registry inside it is written at 0600. A child that then drops to another uid
// cannot read any of that, so the pass would fail before grepai ever opened the
// repository. The home exists only for the duration of one pass, so transferring
// it costs nothing and leaks nothing.
//
// The parent that holds every pass home needs the same treatment, because the
// child has to traverse it to reach its own. It is opened up for the tree's
// group rather than for "other", and rather than handed over: other passes,
// possibly running as other users, share it, so chowning it would break them.
//
// Granting the group is also the only thing that works here. These directories
// carry a POSIX ACL whose mask is restrictive, and the pass user is reached
// through its group membership, not as "other". A chmod on an ACL-carrying
// directory rewrites the mask - so widening the group bits is what actually
// lets the child in, while setting only the "other" bits leaves it denied even
// though the mode looks permissive.
func adoptPassHome(baseDir, home string, own Ownership) error {
	if own.sameIdentity() {
		return nil
	}
	if baseDir != "" {
		info, err := os.Stat(baseDir)
		if err != nil {
			return fmt.Errorf("stat pass home root: %w", err)
		}
		// Group and other, because which one the pass user is reached through
		// depends on the directory's ACL: on a plain directory the group bit is
		// enough, but an ACL mask can null it while still honouring "other". It
		// costs nothing to satisfy both, and a pass home is a scratch directory
		// that only holds a generated registry for the duration of one pass.
		// The setgid bit is preserved because the parent is group-writable and
		// dropping it would change who owns the pass homes created next.
		want := info.Mode().Perm() | 0o051
		if info.Mode().Perm() != want {
			if err := os.Chmod(baseDir, want|info.Mode()&os.ModeSetgid); err != nil {
				return fmt.Errorf("make pass home root traversable: %w", err)
			}
		}
	}
	uid, gid := own.UID, own.GID
	chown := func(path string) error { return os.Lchown(path, uid, gid) }
	err := filepath.WalkDir(home, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return chown(path)
	})
	if err != nil {
		return fmt.Errorf("hand pass home to %d:%d: %w", uid, gid, err)
	}
	return nil
}
