package indexer

import (
	"encoding/json"
	"fmt"
	"os"
	"time"
)

// indexState records the working-tree fingerprint each repository was last
// indexed at, so a repository edited since its pass can be told apart from one
// that is genuinely current.
//
// It is separate from IndexedPath on purpose. IndexedPath answers "was this
// repository ever indexed"; this answers "is the index still describing what
// is on disk". They are recorded at different moments — IndexedPath the
// instant a pass completes, the fingerprint after it, from the same tree the
// pass read — and conflating them would make either question unanswerable.
type indexState struct {
	Path string
	// Repos maps a cleaned repository path to the fingerprint recorded at its
	// last completed pass.
	Repos map[string]recordedFingerprint `json:"repos"`
}

// recordedFingerprint is a fingerprint plus when it was taken, so /status can
// report drift age without re-walking the tree.
type recordedFingerprint struct {
	Fingerprint
	RecordedAt time.Time `json:"recorded_at"`
}

// loadIndexState reads the state file, returning an empty state when it does
// not exist yet. An absent file is normal on a fresh deployment and on the
// first run after this feature ships, not an error: every repository is then
// simply stale until its first pass records a fingerprint.
func loadIndexState(path string) (*indexState, error) {
	st := &indexState{Path: path, Repos: map[string]recordedFingerprint{}}
	if path == "" {
		return st, nil
	}
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return st, nil
	}
	if err != nil {
		return nil, err
	}
	var onDisk indexState
	if err := json.Unmarshal(raw, &onDisk); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if onDisk.Repos != nil {
		st.Repos = onDisk.Repos
	}
	return st, nil
}

// record stores the fingerprint a repository was just indexed at.
func (st *indexState) record(repo string, fp Fingerprint) error {
	if st.Repos == nil {
		st.Repos = map[string]recordedFingerprint{}
	}
	st.Repos[fingerprintKey(repo)] = recordedFingerprint{
		Fingerprint: fp,
		RecordedAt:  time.Now().UTC(),
	}
	return st.save()
}

// stale reports whether the repository's working tree differs from the one
// recorded at its last pass, and why.
//
// A repository with no record is stale: nothing shows it current, and treating
// an absent record as fresh would exempt every index built before this
// check existed.
func (st *indexState) stale(repo string, exclude []string) (bool, string, error) {
	key := fingerprintKey(repo)
	recorded, ok := st.Repos[key]
	if !ok {
		return true, "no fingerprint recorded for this repository yet", nil
	}
	if !statRepo(repo) {
		// A vanished repository is Discover's to drop, not a content change to
		// index. Reporting it stale here would queue a pass for a path that no
		// longer exists.
		return false, "", nil
	}
	current, err := fingerprintOf(repo, exclude)
	if err != nil {
		return false, "", err
	}
	isStale, why := recorded.diff(current)
	return isStale, why, nil
}

// diff reports whether the current tree differs from the recorded one, and the
// first difference in terms an operator can act on.
func (recorded recordedFingerprint) diff(current Fingerprint) (bool, string) {
	switch {
	case current.Files != recorded.Files:
		return true, fmt.Sprintf("file count %d -> %d", recorded.Files, current.Files)
	case current.Bytes != recorded.Bytes:
		return true, fmt.Sprintf("size %d -> %d bytes", recorded.Bytes, current.Bytes)
	case current.NewestMtime != recorded.NewestMtime:
		return true, fmt.Sprintf("newest change %s -> %s",
			time.Unix(0, recorded.NewestMtime).UTC().Format(time.RFC3339),
			time.Unix(0, current.NewestMtime).UTC().Format(time.RFC3339))
	case current.Digest != recorded.Digest:
		return true, "file contents changed since the last pass"
	}
	return false, ""
}

// usable reports whether this state can be persisted at all. Without a path
// the detection has nowhere to record what it saw, so every sweep would report
// the same drift and re-enqueue it forever.
func (st *indexState) usable() bool { return st != nil && st.Path != "" }

// prune drops records for repositories that are no longer admitted, so a
// deleted worktree does not leave a fingerprint behind forever and a path that
// reappears later does not inherit one it never earned.
func (st *indexState) prune(admitted []string) error {
	if len(st.Repos) == 0 {
		return nil
	}
	keep := make(map[string]bool, len(admitted))
	for _, repo := range admitted {
		keep[fingerprintKey(repo)] = true
	}
	changed := false
	for key := range st.Repos {
		if !keep[key] {
			delete(st.Repos, key)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return st.save()
}

// save writes the state atomically, so a crash mid-write cannot leave a
// truncated file that reads as "nothing has ever been indexed" and triggers a
// full reindex of the workspace.
func (st *indexState) save() error {
	if st.Path == "" {
		return fmt.Errorf("no index-state path configured")
	}
	return writeIndexJSON(st.Path, st)
}
