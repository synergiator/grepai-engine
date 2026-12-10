package indexer

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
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
