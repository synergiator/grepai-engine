// Package indexer keeps a grepai Qdrant workspace in step with the
// repositories that exist on disk.
//
// Two things make this necessary rather than convenient:
//
//  1. grepai derives a project name from the directory basename and REJECTS a
//     duplicate. Measured 2026-12-09: a second directory named "common" is
//     refused with `project "common" already exists`, and nine such pairs
//     exist under /proj/repos. Left to `grepai workspace add`, those
//     repositories would silently never be indexed. The registry is therefore
//     written by this package, with names that are unique by construction.
//
//  2. grepai indexes everything under a project path, including a nested git
//     worktree. Measured: creating a worktree inside an indexed repository
//     re-embedded the parent's files under the nested path, so the same code
//     was returned twice by search. Only the OUTERMOST repository of a tree is
//     registered; a nested worktree is covered by its parent instead.
//
// A worktree that lives outside its repository is its own directory with its
// own .git, so it is discovered as an ordinary repository and indexed
// independently. That is the case the lifecycle requirement asks for.
package indexer

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Mode says how repositories under a root are admitted.
type Mode string

const (
	// ModeAuto admits every repository found under the root.
	ModeAuto Mode = "auto"
	// ModeRequest admits only repositories listed in the allowlist. This is
	// for trees where an index is wanted on request rather than by default.
	ModeRequest Mode = "request"
)

// EmbedderConfig is the workspace embedder grepai is told to use.
type EmbedderConfig struct {
	Provider    string
	Model       string
	Endpoint    string
	APIKey      string
	Parallelism int
}

// Root is one tree of repositories and the policy that governs it.
type Root struct {
	Path string
	Mode Mode
}

// Config is the indexer's complete runtime contract.
type Config struct {
	// Workspace is the grepai workspace name to maintain.
	Workspace string
	// Roots are searched in order. A repository found under several roots
	// belongs to the first.
	Roots []Root

	// RegistryPath is the workspace registry this process owns. It must be
	// the same file grepai reads, which is $HOME/.grepai/workspace.yaml.
	RegistryPath string
	// PassHomeDir holds the private scratch HOME for each repository pass.
	PassHomeDir string
	// AllowlistPath records repositories admitted on request, so a rebuild of
	// the registry does not lose them.
	AllowlistPath string
	// StatePath records which project set was indexed to the end, so an
	// interrupted backfill resumes instead of being treated as complete.
	StatePath string
	// IndexedPath and QueuePath persist completed and pending repository passes.
	IndexedPath string
	QueuePath   string
	// StateRecordPath holds the working-tree fingerprint each repository was
	// last indexed at, so a repository edited after its pass can be told apart
	// from one whose index is still current. Absent, every repository is stale
	// once and then records itself: the cost of shipping this feature is one
	// full sweep of passes, not a permanent one.
	StateRecordPath string
	// MaxPassAttempts is the number of failures before a pass yields its rank.
	MaxPassAttempts int

	// PassTimeout bounds one repository pass. Without it a grepai child that
	// never returns cannot be cancelled and never produces an error, so the
	// retry/defer machinery is bypassed entirely and the whole reconcile loop
	// stalls for the life of the process. It must be generous enough for the
	// largest repository (the interface checkout is 478 MB), because exceeding
	// it kills the pass and spends an attempt.
	PassTimeout time.Duration

	// Embedder is what grepai must use for the workspace. It points at the
	// in-container adapter: the real provider credentials live in the adapter,
	// so the registry carries a placeholder key. Leaving this empty on a fresh
	// registry makes grepai fail with "unknown embedding provider" and index
	// nothing, which is a silent green service.
	Embedder EmbedderConfig

	// QdrantEndpoint and QdrantPort locate the vector store, so the collection
	// can be created at the right width before grepai would create it wrongly.
	QdrantEndpoint string
	QdrantPort     int
	// VectorSize is the embedding width the collection must have. grepai
	// would otherwise create it at 1536 and every write would fail with a
	// dimension error.
	VectorSize int

	// ReconcileInterval bounds how long an out-of-band change (an on-request
	// repository, a missed event) can go unnoticed.
	ReconcileInterval time.Duration
	// Debounce coalesces a burst of filesystem events into one reconcile.
	Debounce time.Duration
	// WatchRoots enables the inotify fast path. Without it the process still
	// reconciles on ReconcileInterval, just later.
	WatchRoots bool

	// ExcludeDirs are directory names never descended into while looking for
	// repositories. They contain no repositories and cost a great deal to walk.
	ExcludeDirs []string
}

// DefaultExcludeDirs are directories that never contain a repository worth
// indexing and dominate the walk when present.
//
// This list is used twice, and it has to be the same list both times: the
// fingerprint walks with it, and the pass hands it to grepai as its ignore
// rules. When the two diverged, a directory the pass skipped but the
// fingerprint counted made a repository look changed by files that were never
// indexed, and a directory the fingerprint skipped but the pass indexed hid
// real edits from drift detection.
var DefaultExcludeDirs = []string{
	"node_modules", ".venv", "venv", "__pycache__", ".tox",
	".terraform", ".gradle", ".cargo", "target", "dist", "vendor", "bin",
	// .beads holds a tracker's local state. With an embedded database in it
	// the journal is rewritten every few seconds, so a repository containing
	// one can never look unchanged: measured live, this cost one repository a
	// pass every other cycle, roughly half of all index capacity, while its
	// tracked files did not change.
	".beads",
}

// LoadConfig reads the contract from the environment. Every field has a
// default that makes the process useful with no configuration at all beyond
// the workspace name, so an operator cannot half-configure it into silently
// indexing nothing.
func LoadConfig(getenv func(string) string) (Config, error) {
	cfg := Config{
		Workspace:         strings.TrimSpace(getenv("INDEXER_WORKSPACE")),
		QdrantEndpoint:    strings.TrimSpace(getenv("INDEXER_QDRANT_ENDPOINT")),
		ExcludeDirs:       DefaultExcludeDirs,
		VectorSize:        1024,
		ReconcileInterval: 120 * time.Second,
		Debounce:          3 * time.Second,
		WatchRoots:        true,
		MaxPassAttempts:   3,
		PassTimeout:       45 * time.Minute,
	}
	if cfg.Workspace == "" {
		cfg.Workspace = "code"
	}

	// The registry lives beside the running grepai. Resolving it from HOME
	// rather than hardcoding /root keeps it correct under `docker exec --env
	// HOME=...`, which is how the wrapper runs grepai.
	home := strings.TrimSpace(getenv("HOME"))
	if home == "" {
		return Config{}, fmt.Errorf("HOME is not set: the workspace registry location is unknown")
	}
	cfg.RegistryPath = filepath.Join(home, ".grepai", "workspace.yaml")
	cfg.PassHomeDir = filepath.Join(home, ".grepai", "pass-home")

	if v := strings.TrimSpace(getenv("INDEXER_ALLOWLIST")); v != "" {
		cfg.AllowlistPath = v
	} else {
		cfg.AllowlistPath = filepath.Join(home, ".grepai", "index-allowlist")
	}
	cfg.StatePath = filepath.Join(home, ".grepai", "index-completed")
	cfg.IndexedPath = filepath.Join(home, ".grepai", "index-meta.json")
	cfg.QueuePath = filepath.Join(home, ".grepai", "index-queue.json")
	cfg.StateRecordPath = filepath.Join(home, ".grepai", "index-state.json")

	if v := strings.TrimSpace(getenv("INDEXER_QDRANT_PORT")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 || n > 65535 {
			return Config{}, fmt.Errorf("INDEXER_QDRANT_PORT=%q is not a port", v)
		}
		cfg.QdrantPort = n
	}
	if cfg.QdrantPort == 0 {
		cfg.QdrantPort = 6334
	}
	if v := strings.TrimSpace(getenv("INDEXER_VECTOR_SIZE")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return Config{}, fmt.Errorf("INDEXER_VECTOR_SIZE=%q is not a positive size", v)
		}
		cfg.VectorSize = n
	}
	if v := strings.TrimSpace(getenv("INDEXER_RECONCILE_INTERVAL")); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return Config{}, fmt.Errorf("INDEXER_RECONCILE_INTERVAL=%q is not a duration", v)
		}
		cfg.ReconcileInterval = d
	}
	if v := strings.TrimSpace(getenv("INDEXER_DEBOUNCE")); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < 0 {
			return Config{}, fmt.Errorf("INDEXER_DEBOUNCE=%q is not a duration", v)
		}
		cfg.Debounce = d
	}
	if v := strings.TrimSpace(getenv("INDEXER_WATCH_ROOTS")); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return Config{}, fmt.Errorf("INDEXER_WATCH_ROOTS=%q is not a boolean", v)
		}
		cfg.WatchRoots = b
	}
	// A pass timeout is the only thing that can cancel a hung grepai child. It
	// must be positive: zero would mean "no deadline" and silently restore the
	// stall this field exists to prevent.
	if v := strings.TrimSpace(getenv("INDEXER_PASS_TIMEOUT")); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return Config{}, fmt.Errorf("INDEXER_PASS_TIMEOUT=%q is not a positive duration", v)
		}
		cfg.PassTimeout = d
	}

	// Roots are given as `path:mode` pairs so a single variable carries both,
	// because an operator setting two parallel lists can desynchronise them.
	raw := strings.TrimSpace(getenv("INDEXER_ROOTS"))
	if raw == "" {
		return Config{}, fmt.Errorf("INDEXER_ROOTS is empty: with no roots the indexer would maintain an empty workspace")
	}
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		path, mode := part, ModeAuto
		if i := strings.LastIndex(path, ":"); i > 0 {
			switch m := Mode(strings.TrimSpace(path[i+1:])); m {
			case ModeAuto, ModeRequest:
				mode = m
				path = strings.TrimSpace(path[:i])
			default:
				return Config{}, fmt.Errorf("indexer root %q: unknown mode %q (want auto or request)", part, m)
			}
		}
		if !filepath.IsAbs(path) {
			return Config{}, fmt.Errorf("indexer root %q must be absolute", path)
		}
		cfg.Roots = append(cfg.Roots, Root{Path: filepath.Clean(path), Mode: mode})
	}
	if len(cfg.Roots) == 0 {
		return Config{}, fmt.Errorf("INDEXER_ROOTS named no roots")
	}

	if cfg.QdrantEndpoint == "" {
		return Config{}, fmt.Errorf("INDEXER_QDRANT_ENDPOINT is required: the collection cannot be sized without it")
	}

	// The embedder is required for a fresh registry. It is not optional with a
	// default, because a wrong default would index into the wrong provider
	// silently rather than refusing to start.
	cfg.Embedder = EmbedderConfig{
		Provider:    strings.TrimSpace(getenv("INDEXER_EMBEDDER_PROVIDER")),
		Model:       strings.TrimSpace(getenv("INDEXER_EMBEDDER_MODEL")),
		Endpoint:    strings.TrimSpace(getenv("INDEXER_EMBEDDER_ENDPOINT")),
		APIKey:      strings.TrimSpace(getenv("INDEXER_EMBEDDER_API_KEY")),
		Parallelism: 4,
	}
	if cfg.Embedder.Provider == "" {
		return Config{}, fmt.Errorf("INDEXER_EMBEDDER_PROVIDER is required: without it a fresh workspace registry indexes nothing")
	}
	if cfg.Embedder.Endpoint == "" {
		return Config{}, fmt.Errorf("INDEXER_EMBEDDER_ENDPOINT is required: without it grepai reaches the provider directly")
	}
	if v := strings.TrimSpace(getenv("INDEXER_EMBEDDER_PARALLELISM")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return Config{}, fmt.Errorf("INDEXER_EMBEDDER_PARALLELISM=%q is not a positive number", v)
		}
		cfg.Embedder.Parallelism = n
	}
	return cfg, nil
}

// ensureDirs creates the parent of each path the process will write.
func ensureDirs(paths ...string) error {
	for _, p := range paths {
		if p == "" {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			return fmt.Errorf("create %s: %w", filepath.Dir(p), err)
		}
	}
	return nil
}
