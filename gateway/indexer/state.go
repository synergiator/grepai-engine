package indexer

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"
)

func readIndexed(path string) (map[string]time.Time, error) {
	indexed := make(map[string]time.Time)
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return indexed, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &indexed); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if indexed == nil {
		return nil, fmt.Errorf("invalid completion map in %s", path)
	}
	return indexed, nil
}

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
