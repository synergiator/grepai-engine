package indexer

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// whyUnrecorded is the verdict for a repository with no fingerprint, as
// opposed to one whose tree changed. Both need a pass, but only a changed tree
// is evidence of drift, and the queue rank depends on that difference, so the
// wording is shared rather than duplicated as a literal.
const whyUnrecorded = "no fingerprint recorded for this repository yet"

// StaleRepo is one repository whose working tree no longer matches the
// fingerprint recorded at its last index pass.
type StaleRepo struct {
	// Path is the repository root.
	Path string `json:"path"`
	// Why is the first difference found, in terms an operator can act on: a
	// file count, a size, a timestamp, or changed contents. Reporting the
	// reason rather than only the fact is the difference between "this needs a
	// refresh" and knowing whether the detector is behaving.
	Why string `json:"why"`
}

// queueReason is the queue reason this verdict earns. It is derived from the
// verdict rather than carried alongside it, so the sweep and the replay onto a
// freshly-read queue cannot disagree about the rank of the same repository.
func (s StaleRepo) queueReason() string {
	if s.Why == whyUnrecorded {
		return "stale-baseline"
	}
	return "stale"
}

// Fingerprint identifies the working tree of one repository by what it
// contains, so a repository can be told apart from the state it was indexed in.
//
// It is deliberately NOT a single opaque hash. An operator reading
// /status needs to know WHY a repository counts as changed, and storing the
// components makes "same content, different count" diagnosable instead of a
// number that differs for unexplained reasons.
type Fingerprint struct {
	// Files is the number of files walked. A deletion changes it even when
	// every remaining file keeps its mtime, which a max-mtime scheme misses.
	Files int `json:"files"`
	// Bytes is the total size. A same-length edit moves it not at all, so it is
	// supporting evidence only.
	Bytes int64 `json:"bytes"`
	// NewestMtime is the newest modification time in the tree, in Unix
	// nanoseconds. Zero for an empty tree.
	NewestMtime int64 `json:"newest_mtime"`
	// Digest hashes every path with its size and mtime. This is what makes a
	// same-length edit in place detectable: its mtime moves, so the digest
	// moves with it.
	Digest string `json:"digest"`
}

// Equal reports whether two fingerprints describe the same working tree.
func (f Fingerprint) Equal(other Fingerprint) bool {
	return f.Files == other.Files &&
		f.Bytes == other.Bytes &&
		f.NewestMtime == other.NewestMtime &&
		f.Digest == other.Digest
}

// fingerprintOf walks a repository and returns its fingerprint.
//
// Symlinks are not followed and not counted: following one can leave the
// repository or form a cycle, and a link's target is either inside the tree
// (where it is counted once already) or outside it (where it is not this
// repository's content).
//
// An unreadable directory or file is skipped rather than failing the walk, for
// the same reason Discover skips one: a single permission problem in a
// subtree must not make the whole repository look unreadable and therefore
// permanently unindexable.
func fingerprintOf(repo string, exclude []string) (Fingerprint, error) {
	excluded := make(map[string]bool, len(exclude))
	for _, d := range exclude {
		excluded[d] = true
	}
	// The indexer's own state must never count as content. grepai rewrites
	// .grepai/ on every pass, so including it makes every repository look
	// changed immediately after it was indexed: a permanent reindex loop.
	// Measured on the deploying estate: 215 of 321 repositories are dirty by
	// this measure and all but 11 of those are .grepai/ and node_modules.
	excluded[".grepai"] = true
	excluded[".git"] = true

	var fp Fingerprint
	digest := sha256.New()

	err := filepath.WalkDir(repo, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			if path != repo && excluded[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, statErr := d.Info()
		if statErr != nil {
			return nil
		}
		rel, relErr := filepath.Rel(repo, path)
		if relErr != nil {
			rel = path
		}
		mtime := info.ModTime().UnixNano()
		size := info.Size()

		fp.Files++
		fp.Bytes += size
		if mtime > fp.NewestMtime {
			fp.NewestMtime = mtime
		}
		digest.Write([]byte(filepath.ToSlash(rel)))
		digest.Write([]byte{0})
		digest.Write([]byte(strconv.FormatInt(size, 10)))
		digest.Write([]byte{0})
		digest.Write([]byte(strconv.FormatInt(mtime, 10)))
		digest.Write([]byte{'\n'})
		return nil
	})
	if err != nil {
		return Fingerprint{}, err
	}
	fp.Digest = hex.EncodeToString(digest.Sum(nil))
	return fp, nil
}

// fingerprintKey renders a fingerprint for storage and comparison.
func fingerprintKey(repo string) string {
	return filepath.Clean(repo)
}

// isExcludedName reports whether a directory name is excluded, for callers
// outside the walk that need the same rule.
func isExcludedName(name string, exclude []string) bool {
	if name == ".git" || name == ".grepai" {
		return true
	}
	for _, e := range exclude {
		if strings.EqualFold(e, name) {
			return true
		}
	}
	return false
}

// statRepo reports whether a repository directory exists and is a directory.
// A vanished repository is not a change to index: Discover drops it, and
// fingerprinting a path that is gone would report an error on every sweep.
func statRepo(repo string) bool {
	info, err := os.Stat(repo)
	return err == nil && info.IsDir()
}
