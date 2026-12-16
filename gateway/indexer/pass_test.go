package indexer

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunPassUsesSingleProjectRegistry(t *testing.T) {
	ix, dir := newTestIndexer(t, t.TempDir(), ModeAuto)
	ix.cfg.PassHomeDir = filepath.Join(dir, "passes")
	workspace := ix.cfg.Workspace
	repo := Repo{Path: filepath.Join(dir, "left", "common"), Name: "left-common"}
	other := Repo{Path: filepath.Join(dir, "right", "common"), Name: "right-common"}
	store := registryStore{Backend: "qdrant", Qdrant: registryQdrant{Endpoint: "http://qdrant", Port: 6334}}
	embedder := registryEmbedder{Provider: "openai", Model: "test", Endpoint: "http://adapter", Parallelism: 3}
	if _, err := SetProjects(ix.cfg.RegistryPath, workspace, []Repo{repo, other}, store, embedder); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(ix.cfg.RegistryPath)
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("PASS_CAPTURE", dir)
	script := `#!/bin/sh
set -eu
printf '%s\n' "$*" > "$PASS_CAPTURE/pass-args"
printf '%s' "$HOME" > "$PASS_CAPTURE/pass-home"
cp "$HOME/.grepai/workspace.yaml" "$PASS_CAPTURE/pass-registry.yaml"
`
	if err := os.WriteFile(ix.grepaiBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := ix.runPass(context.Background(), repo); err != nil {
		t.Fatal(err)
	}

	passed, err := readRegistry(filepath.Join(dir, "pass-registry.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	ws, ok := passed.Workspaces[workspace]
	if !ok || len(passed.Workspaces) != 1 || ws.Name != workspace || ws.Store != store || ws.Embedder != embedder ||
		len(ws.Projects) != 1 || ws.Projects[0] != (registryProj{Name: repo.Name, Path: repo.Path}) {
		t.Fatalf("unexpected pass registry: %+v", passed)
	}
	args, err := os.ReadFile(filepath.Join(dir, "pass-args"))
	if err != nil || string(args) != "index --workspace "+workspace+"\n" {
		t.Fatalf("unexpected grepai arguments %q: %v", args, err)
	}
	home, err := os.ReadFile(filepath.Join(dir, "pass-home"))
	if err != nil || filepath.Dir(string(home)) != ix.cfg.PassHomeDir {
		t.Fatalf("unexpected pass HOME %q: %v", home, err)
	}
	if _, err := os.Stat(string(home)); !os.IsNotExist(err) {
		t.Fatalf("pass HOME should be removed, stat error: %v", err)
	}
	after, err := os.ReadFile(ix.cfg.RegistryPath)
	if err != nil || !bytes.Equal(after, before) {
		t.Fatalf("search registry changed: %v", err)
	}
}

func TestRunPassRejectsUnregisteredRepository(t *testing.T) {
	ix, dir := newTestIndexer(t, t.TempDir(), ModeAuto)
	ix.cfg.PassHomeDir = filepath.Join(dir, "passes")
	if err := ix.runPass(context.Background(), Repo{Path: dir, Name: "unregistered"}); err == nil {
		t.Fatal("pass accepted a repository missing from the search registry")
	}
	if calls := readCalls(t, dir); len(calls) != 0 {
		t.Fatalf("grepai invoked without a registered project: %v", calls)
	}
}

// TestPassIgnoreListMatchesTheFingerprint is the divergence that made a
// repository permanently stale.
//
// The fingerprint walks with the gateway's ExcludeDirs; the pass indexes
// whatever grepai's own ignore list allows. Those were two independent lists,
// and they disagreed. A directory the fingerprint skipped but the pass indexed
// is content the fingerprint never sees, so editing it never registers as
// drift -- and, more expensively, a directory the pass skipped but the
// fingerprint counted makes a repository look changed by files that were never
// indexed.
//
// Measured on the deploying estate: one repository contained .beads, whose
// embedded Dolt database rewrites .beads/embeddeddolt/*.idx every few seconds.
// grepai indexed those files and the fingerprint counted them, so the
// repository was permanently "changed" and took a pass every other cycle --
// about half of all index capacity spent re-indexing one repository that had
// not changed a line.
//
// Both must therefore use one list, and the pass is the side that has to carry
// it: grepai reads its ignore rules from the config in HOME, so the pass home
// has to contain a config that names every directory the fingerprint skips.
func TestPassIgnoreListMatchesTheFingerprint(t *testing.T) {
	ix, dir := newTestIndexer(t, t.TempDir(), ModeAuto)
	ix.cfg.PassHomeDir = filepath.Join(dir, "passes")
	workspace := ix.cfg.Workspace
	repo := Repo{Path: filepath.Join(dir, "left", "common"), Name: "left-common"}
	store := registryStore{Backend: "qdrant", Qdrant: registryQdrant{Endpoint: "http://qdrant", Port: 6334}}
	embedder := registryEmbedder{Provider: "openai", Model: "test", Endpoint: "http://adapter", Parallelism: 3}
	if _, err := SetProjects(ix.cfg.RegistryPath, workspace, []Repo{repo}, store, embedder); err != nil {
		t.Fatal(err)
	}

	t.Setenv("PASS_CAPTURE", dir)
	script := `#!/bin/sh
set -eu
cp "$HOME/.grepai/config.yaml" "$PASS_CAPTURE/pass-config.yaml" 2>/dev/null || echo "NO CONFIG" > "$PASS_CAPTURE/pass-config.yaml"
`
	if err := os.WriteFile(ix.grepaiBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := ix.runPass(context.Background(), repo); err != nil {
		t.Fatal(err)
	}

	raw, err := os.ReadFile(filepath.Join(dir, "pass-config.yaml"))
	if err != nil {
		t.Fatalf("read the config the pass gave grepai: %v", err)
	}
	if string(raw) == "NO CONFIG\n" {
		t.Fatal("the pass gave grepai no config, so grepai falls back to its own ignore list and the two lists drift apart again")
	}

	ignored := map[string]bool{}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "- ") {
			ignored[strings.TrimSpace(strings.TrimPrefix(line, "- "))] = true
		}
	}
	// Every directory the fingerprint skips must also be ignored by the pass,
	// or the fingerprint describes a tree the pass did not read.
	for _, dir := range ix.cfg.ExcludeDirs {
		if !ignored[dir] {
			t.Errorf("the pass indexes %q but the fingerprint skips it: drift in that directory is invisible, and files there that churn make the repository permanently stale", dir)
		}
	}
	// The two the fingerprint has always handled itself rather than through
	// config, and which grepai would otherwise index.
	for _, dir := range []string{".git", ".grepai"} {
		if !ignored[dir] {
			t.Errorf("the pass does not ignore %q", dir)
		}
	}
}

// TestBeadsIsExcluded pins the specific directory that caused the loop.
func TestBeadsIsExcluded(t *testing.T) {
	for _, dir := range DefaultExcludeDirs {
		if dir == ".beads" {
			return
		}
	}
	t.Fatal(".beads is not excluded: it can contain a live embedded database that rewrites its journal continuously, which makes any repository holding one permanently stale")
}
