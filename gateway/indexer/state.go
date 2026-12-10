package indexer

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Completion state: which project set has actually been indexed to the end.
//
// Why this exists. The indexer originally ran an index pass only when the
// project set changed, which conflated two different facts: "the registry now
// lists these projects" and "those projects have been indexed". Measured
// 2026-12-09, an interrupted backfill then never resumed - the registry was
// already correct, so every reconcile reported no change, and the workspace sat
// at 1 of 320 projects through four redeploys while reporting healthy.
//
// The distinction is cheap to record. A pass that returns successfully writes
// the fingerprint of the set it completed; a reconcile runs a pass when the set
// changed OR the recorded fingerprint is not the current one. Because grepai's
// embedding is incremental and persisted (measured: a re-run over indexed
// content issues zero embed requests), re-running after an interruption costs
// only the files that were not finished.

// fingerprint identifies a project set by path only: names are derived from
// paths, so a name change is not a reason to re-index, while a path appearing or
// disappearing is.
func fingerprint(repos []Repo) string {
	paths := make([]string, 0, len(repos))
	for _, r := range repos {
		paths = append(paths, r.Path)
	}
	sort.Strings(paths)
	h := sha256.New()
	for _, p := range paths {
		h.Write([]byte(p))
		h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// completedFingerprint returns the fingerprint of the last set indexed to the
// end, or "" when no pass has ever completed.
func completedFingerprint(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	if !sc.Scan() {
		return ""
	}
	return strings.TrimSpace(sc.Text())
}

// recordCompletion stores the fingerprint by rename, so a crash mid-write cannot
// leave a truncated value that matches no set and forces an endless loop of
// re-indexing.
func recordCompletion(path, fp string) error {
	if path == "" {
		return fmt.Errorf("no completion-state path configured")
	}
	// The state directory may not exist on a fresh deployment; creating it here
	// keeps a first run from failing on a path nobody remembered to pre-create.
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(fp+"\n"), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
