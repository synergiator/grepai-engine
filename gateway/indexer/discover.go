package indexer

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Repo is one repository on disk, with the name it will carry in the
// workspace.
type Repo struct {
	// Path is the absolute repository root.
	Path string
	// Name is unique within the workspace. It defaults to the directory
	// basename, which keeps results readable, and gains a qualifier only when
	// the basename is ambiguous.
	Name string
	// Root is the policy root this repository was found under.
	Root Root
}

// Discover walks the configured roots and returns every repository that should
// be indexed, outermost-first and with names made unique.
//
// A nested repository is not returned: its parent already covers it, and
// registering both makes the same file searchable twice under two paths.
// Measured 2026-12-09: a worktree created inside an indexed repository
// re-embedded the parent's files under the nested path.
func Discover(roots []Root, allow map[string]bool, exclude []string) ([]Repo, error) {
	excluded := make(map[string]bool, len(exclude))
	for _, d := range exclude {
		excluded[d] = true
	}

	var found []Repo
	seenPath := make(map[string]bool)

	for _, root := range roots {
		info, err := os.Stat(root.Path)
		if err != nil {
			// A root that does not exist yet is not an error: /proj/on-demand may
			// appear later, and the indexer is long-lived.
			continue
		}
		if !info.IsDir() {
			continue
		}

		err = filepath.WalkDir(root.Path, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				// An unreadable directory is skipped, not fatal: a single
				// permission problem must not stop the whole walk.
				if d != nil && d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if !d.IsDir() {
				return nil
			}
			name := d.Name()
			if excluded[name] {
				return filepath.SkipDir
			}
			// .git is a directory in a normal clone and a file in a worktree
			// and submodule. Either marks a repository boundary.
			if _, statErr := os.Stat(filepath.Join(path, ".git")); statErr == nil {
				if !seenPath[path] {
					seenPath[path] = true
					found = append(found, Repo{Path: path, Root: root})
				}
				// Do NOT descend: anything inside belongs to this repository,
				// and registering it separately would duplicate its content.
				return filepath.SkipDir
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}

	// The allowlist is an admission filter, not a discovery source: a
	// repository only becomes indexable by existing under a request root and
	// having been asked for.
	admitted := found[:0]
	for _, r := range found {
		if r.Root.Mode == ModeAuto || allow[r.Path] {
			admitted = append(admitted, r)
		}
	}

	assignNames(admitted)

	sort.Slice(admitted, func(i, j int) bool { return admitted[i].Path < admitted[j].Path })
	return admitted, nil
}

// assignNames gives every repository a name unique within the workspace.
//
// The basename is kept when it is unambiguous, because that is what a reader
// expects to see in a search result. A collision is resolved with the shortest
// trailing path segments that distinguish the pair, so `a/common` and
// `b/common` become `a-common` and `b-common` rather than numbers that say
// nothing about where the code lives.
func assignNames(repos []Repo) {
	byBase := make(map[string][]int)
	for i := range repos {
		base := filepath.Base(repos[i].Path)
		byBase[base] = append(byBase[base], i)
	}

	used := make(map[string]bool)
	for _, base := range sortedKeysOf(byBase) {
		idxs := byBase[base]
		if len(idxs) == 1 {
			repos[idxs[0]].Name = base
			used[base] = true
		}
	}
	for _, base := range sortedKeysOf(byBase) {
		idxs := byBase[base]
		if len(idxs) == 1 {
			continue
		}
		for _, i := range idxs {
			repos[i].Name = qualify(repos[i].Path, base, used)
			used[repos[i].Name] = true
		}
	}
}

// qualify builds a unique name from up to three trailing path segments joined
// by '-' and falls back to a numeric suffix if even that collides.
func qualify(path, base string, used map[string]bool) string {
	parts := strings.Split(filepath.ToSlash(path), "/")
	// Start with the immediate parent and extend only as far as needed.
	for depth := 2; depth <= 4 && depth <= len(parts); depth++ {
		tail := parts[len(parts)-depth:]
		candidate := sanitiseName(strings.Join(tail, "-"))
		if candidate == "" {
			continue
		}
		if !used[candidate] {
			return candidate
		}
	}
	for n := 2; ; n++ {
		candidate := sanitiseName(base) + "-" + itoa(n)
		if !used[candidate] {
			return candidate
		}
	}
}

// sanitiseName turns a path fragment into a name safe for a workspace entry
// and for a Prometheus label: lower case, alphanumerics and dashes only.
func sanitiseName(s string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			lastDash = false
		case r == '-' || r == '_' || r == '.' || r == ' ':
			if !lastDash && b.Len() > 0 {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	return strings.Trim(b.String(), "-")
}

func sortedKeysOf(m map[string][]int) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}
