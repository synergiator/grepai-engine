package indexer

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// registryDoc is the on-disk shape of $HOME/.grepai/workspace.yaml, as grepai
// writes it. Only the fields this process reads or writes are modelled; grepai
// tolerates their absence, and rewriting the whole document would fight it.
type registryDoc struct {
	Version    int                       `yaml:"version"`
	Workspaces map[string]registryWS     `yaml:"workspaces"`
}

type registryWS struct {
	Name     string           `yaml:"name"`
	Store    registryStore    `yaml:"store"`
	Embedder registryEmbedder `yaml:"embedder"`
	Projects []registryProj   `yaml:"projects"`
}

type registryStore struct {
	Backend string         `yaml:"backend"`
	Qdrant  registryQdrant `yaml:"qdrant"`
}

type registryQdrant struct {
	Endpoint string `yaml:"endpoint"`
	Port     int    `yaml:"port"`
}

type registryEmbedder struct {
	Provider    string `yaml:"provider"`
	Model       string `yaml:"model"`
	Endpoint    string `yaml:"endpoint"`
	APIKey      string `yaml:"api_key,omitempty"`
	// Parallelism is written by grepai and preserved here.
	Parallelism int `yaml:"parallelism,omitempty"`
	// Dimensions is deliberately absent: setting it makes grepai send a
	// `dimensions` field, and the configured model rejects it. Measured: the
	// provider answers 400 "does not support Matryoshka embeddings".
}

type registryProj struct {
	Name string `yaml:"name"`
	Path string `yaml:"path"`
}

// readRegistry loads the workspace registry, returning an empty document when
// it does not exist yet.
func readRegistry(path string) (*registryDoc, error) {
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return &registryDoc{Version: 1, Workspaces: map[string]registryWS{}}, nil
	}
	if err != nil {
		return nil, err
	}
	doc := &registryDoc{}
	if err := unmarshalYAML(raw, doc); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if doc.Workspaces == nil {
		doc.Workspaces = map[string]registryWS{}
	}
	if doc.Version == 0 {
		doc.Version = 1
	}
	return doc, nil
}

// writeRegistry replaces the registry atomically.
//
// A partial write here loses every registered project, and the failure looks
// like "search returns nothing" rather than a corrupt file, so the write goes
// through a temporary file and a rename.
func writeRegistry(path string, doc *registryDoc) error {
	if err := ensureDirs(path); err != nil {
		return err
	}
	raw, err := marshalYAML(doc)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".workspace-*.yaml")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return err
	}
	// grepai writes this file 0600 and it can carry an api_key.
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

// SetProjects makes the workspace's project list exactly repos, preserving the
// store and embedder configuration grepai owns.
//
// It returns whether anything changed, so a caller can avoid an index run that
// would do nothing.
func SetProjects(path, workspace string, repos []Repo, store registryStore, embedder registryEmbedder) (bool, error) {
	doc, err := readRegistry(path)
	if err != nil {
		return false, err
	}

	want := make([]registryProj, 0, len(repos))
	for _, r := range repos {
		want = append(want, registryProj{Name: r.Name, Path: r.Path})
	}
	sort.Slice(want, func(i, j int) bool { return want[i].Name < want[j].Name })

	existing, ok := doc.Workspaces[workspace]

	ws := registryWS{
		Name:     workspace,
		Store:    store,
		Embedder: embedder,
		Projects: want,
	}
	// Prefer the existing values when they are usable, so a reconcile never
	// blanks a configuration grepai wrote. But "existing" is not automatically
	// good: a registry written before the embedder was seeded holds an empty
	// block, and preserving that keeps the workspace permanently unable to
	// index. An empty existing value therefore loses to the supplied one.
	if ok {
		if ws.Store.Backend == "" && existing.Store.Backend != "" {
			ws.Store = existing.Store
		}
		if ws.Embedder.Provider != "" {
			// Supplied config wins: it is the deployment contract. This is
			// what repairs a registry left with an empty embedder.
		} else if existing.Embedder.Provider != "" {
			ws.Embedder = existing.Embedder
		}
	}

	// The change test must cover the whole workspace, not just the project
	// list: a registry with an empty embedder has the right projects and still
	// cannot index, and an early return on the project comparison alone leaves
	// that condition in place forever while every reconcile reports no change.
	if ok && workspaceEqual(existing, ws) {
		return false, nil
	}

	doc.Workspaces[workspace] = ws
	return true, writeRegistry(path, doc)
}

// ProjectsOf returns the workspace's configured project paths, for callers
// that need to know what is currently registered.
func ProjectsOf(path, workspace string) ([]string, error) {
	doc, err := readRegistry(path)
	if err != nil {
		return nil, err
	}
	ws, ok := doc.Workspaces[workspace]
	if !ok {
		return nil, nil
	}
	out := make([]string, 0, len(ws.Projects))
	for _, p := range ws.Projects {
		out = append(out, p.Path)
	}
	sort.Strings(out)
	return out, nil
}

// workspaceEqual reports whether two workspace definitions are the same in
// every field that affects indexing.
func workspaceEqual(a, b registryWS) bool {
	if a.Store.Backend != b.Store.Backend ||
		a.Store.Qdrant.Endpoint != b.Store.Qdrant.Endpoint ||
		a.Store.Qdrant.Port != b.Store.Qdrant.Port {
		return false
	}
	if a.Embedder.Provider != b.Embedder.Provider ||
		a.Embedder.Model != b.Embedder.Model ||
		a.Embedder.Endpoint != b.Embedder.Endpoint ||
		a.Embedder.APIKey != b.Embedder.APIKey ||
		a.Embedder.Parallelism != b.Embedder.Parallelism {
		return false
	}
	return sameProjects(a.Projects, b.Projects)
}

func sameProjects(a, b []registryProj) bool {
	if len(a) != len(b) {
		return false
	}
	as := append([]registryProj(nil), a...)
	bs := append([]registryProj(nil), b...)
	sort.Slice(as, func(i, j int) bool { return as[i].Name < as[j].Name })
	sort.Slice(bs, func(i, j int) bool { return bs[i].Name < bs[j].Name })
	for i := range as {
		if as[i].Name != bs[i].Name || as[i].Path != bs[i].Path {
			return false
		}
	}
	return true
}

// readAllowlist returns the set of repository paths admitted on request.
func readAllowlist(path string) (map[string]bool, error) {
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return map[string]bool{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		out[line] = true
	}
	return out, nil
}

// writeAllowlist replaces the allowlist atomically.
func writeAllowlist(path string, allow map[string]bool) error {
	entries := make([]string, 0, len(allow))
	for p := range allow {
		entries = append(entries, p)
	}
	sort.Strings(entries)
	var buf bytes.Buffer
	buf.WriteString("# Repositories admitted to the index on request.\n")
	buf.WriteString("# One absolute path per line. Delete a line and reconcile to drop it.\n")
	for _, p := range entries {
		buf.WriteString(p)
		buf.WriteByte('\n')
	}
	if err := ensureDirs(path); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".allowlist-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(buf.Bytes()); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}
