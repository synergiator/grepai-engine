package indexer

import (
	"strings"
	"testing"
	"time"
)

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func baseEnv() map[string]string {
	return map[string]string{
		"HOME":                    "/root",
		"INDEXER_ROOTS":           "/proj/repos:auto,/proj/on-demand:request",
		"INDEXER_QDRANT_ENDPOINT": "http://qdrant",
		"INDEXER_EMBEDDER_PROVIDER": "openai",
		"INDEXER_EMBEDDER_ENDPOINT": "http://127.0.0.1:11436/v1",
	}
}

func TestLoadConfigParsesRootsAndModes(t *testing.T) {
	cfg, err := LoadConfig(env(baseEnv()))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if len(cfg.Roots) != 2 {
		t.Fatalf("roots: %+v", cfg.Roots)
	}
	if cfg.Roots[0].Path != "/proj/repos" || cfg.Roots[0].Mode != ModeAuto {
		t.Fatalf("first root: %+v", cfg.Roots[0])
	}
	if cfg.Roots[1].Path != "/proj/on-demand" || cfg.Roots[1].Mode != ModeRequest {
		t.Fatalf("second root: %+v", cfg.Roots[1])
	}
	if cfg.Workspace != "code" {
		t.Fatalf("default workspace: %q", cfg.Workspace)
	}
	if cfg.VectorSize != 1024 {
		t.Fatalf("default vector size: %d", cfg.VectorSize)
	}
}

// TestLoadConfigFailsClosed: an indexer that cannot index must refuse to start
// rather than report success for every reconcile.
func TestLoadConfigFailsClosed(t *testing.T) {
	cases := map[string]func(map[string]string){
		"no roots":            func(m map[string]string) { delete(m, "INDEXER_ROOTS") },
		"relative root":       func(m map[string]string) { m["INDEXER_ROOTS"] = "proj/gl/ee:auto" },
		"unknown mode":        func(m map[string]string) { m["INDEXER_ROOTS"] = "/p:sometimes" },
		"no qdrant endpoint":  func(m map[string]string) { delete(m, "INDEXER_QDRANT_ENDPOINT") },
		"no HOME":             func(m map[string]string) { delete(m, "HOME") },
		"bad vector size":     func(m map[string]string) { m["INDEXER_VECTOR_SIZE"] = "zero" },
		"bad interval":        func(m map[string]string) { m["INDEXER_RECONCILE_INTERVAL"] = "soon" },
		"bad watch flag":      func(m map[string]string) { m["INDEXER_WATCH_ROOTS"] = "maybe" },
		"no embedder provider": func(m map[string]string) { delete(m, "INDEXER_EMBEDDER_PROVIDER") },
		"no embedder endpoint": func(m map[string]string) { delete(m, "INDEXER_EMBEDDER_ENDPOINT") },
	}
	for name, mutate := range cases {
		m := baseEnv()
		mutate(m)
		if _, err := LoadConfig(env(m)); err == nil {
			t.Fatalf("%s: accepted an invalid configuration", name)
		}
	}
}

// TestLoadConfigRejectsEmptyRootList: "," parses to no roots, which would
// maintain an empty workspace.
func TestLoadConfigRejectsEmptyRootList(t *testing.T) {
	m := baseEnv()
	m["INDEXER_ROOTS"] = " , , "
	if _, err := LoadConfig(env(m)); err == nil {
		t.Fatal("an empty root list was accepted")
	}
}

// TestLoadConfigDurations: a bad duration must be an error, not a silently
// ignored value that leaves the default in place.
// The pass timeout is the only thing that can cancel a hung child, and a zero
// value means "no deadline" - the stall this field exists to prevent. So the
// default must be non-zero and a zero or negative override must be refused
// rather than accepted as a silent disabling.
func TestLoadConfigPassTimeout(t *testing.T) {
	cfg, err := LoadConfig(env(baseEnv()))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.PassTimeout != 45*time.Minute {
		t.Fatalf("default pass timeout: %s, want 45m", cfg.PassTimeout)
	}

	m := baseEnv()
	m["INDEXER_PASS_TIMEOUT"] = "10m"
	cfg, err = LoadConfig(env(m))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.PassTimeout != 10*time.Minute {
		t.Fatalf("parsed pass timeout: %s", cfg.PassTimeout)
	}

	for _, bad := range []string{"0", "0s", "-5m", "soon"} {
		m := baseEnv()
		m["INDEXER_PASS_TIMEOUT"] = bad
		if _, err := LoadConfig(env(m)); err == nil {
			t.Fatalf("INDEXER_PASS_TIMEOUT=%q was accepted; a pass with no deadline is the bug", bad)
		}
	}
}

func TestLoadConfigDurations(t *testing.T) {
	m := baseEnv()
	m["INDEXER_RECONCILE_INTERVAL"] = "5m"
	m["INDEXER_DEBOUNCE"] = "2s"
	cfg, err := LoadConfig(env(m))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.ReconcileInterval != 5*time.Minute {
		t.Fatalf("interval: %s", cfg.ReconcileInterval)
	}
	if cfg.Debounce != 2*time.Second {
		t.Fatalf("debounce: %s", cfg.Debounce)
	}
}

// TestRegistryPathFollowsHome: grepai resolves its registry from HOME, so the
// indexer must too or it writes a file nothing reads.
func TestRegistryPathFollowsHome(t *testing.T) {
	m := baseEnv()
	m["HOME"] = "/proj/state"
	cfg, err := LoadConfig(env(m))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(cfg.RegistryPath, "/proj/state/") {
		t.Fatalf("registry path ignores HOME: %s", cfg.RegistryPath)
	}
	if !strings.HasSuffix(cfg.RegistryPath, "/.grepai/workspace.yaml") {
		t.Fatalf("registry path is not grepai's: %s", cfg.RegistryPath)
	}
}
