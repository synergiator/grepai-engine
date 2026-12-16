package indexer

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
)

func (ix *Indexer) runPass(ctx context.Context, repo Repo) (err error) {
	// Bound the pass. Everything below can block indefinitely inside grepai,
	// so the deadline has to exist before the child is started: a hung child
	// never returns, produces no error, and therefore never reaches the retry
	// path in Reconcile.
	if ix.cfg.PassTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, ix.cfg.PassTimeout)
		defer cancel()
	}
	if err := os.MkdirAll(ix.cfg.PassHomeDir, 0o700); err != nil {
		return fmt.Errorf("create pass home directory: %w", err)
	}
	// The pass runs as the owner of the repository it will write, so the state
	// it creates belongs to the user who will use it. Resolution happens here
	// rather than once per reconcile because two repositories in the same pass
	// can be owned by different users.
	//
	// An unresolvable owner is not fatal: the pass keeps the indexer's own
	// identity and grepai reports whatever the filesystem says, which is the
	// behaviour before ownership was considered at all. Failing here would turn
	// a path that vanished between discovery and execution into an error about
	// ownership, hiding the real cause.
	own, err := ownerIdentity(repo.Path)
	if err != nil {
		log.Printf("indexer: %v; indexing as the current user", err)
		own = currentIdentity()
	}
	home, err := os.MkdirTemp(ix.cfg.PassHomeDir, "pass-")
	if err != nil {
		return fmt.Errorf("create pass home: %w", err)
	}
	defer func() {
		if cleanupErr := os.RemoveAll(home); cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("remove pass home: %w", cleanupErr))
		}
	}()
	if err := ix.writePassRegistry(home, repo); err != nil {
		return fmt.Errorf("prepare pass for %s: %w", repo.Path, err)
	}
	if err := adoptPassHome(ix.cfg.PassHomeDir, home, own); err != nil {
		return fmt.Errorf("prepare pass for %s: %w", repo.Path, err)
	}
	return ix.invokeGrepaiIndex(ctx, home, own)
}

func (ix *Indexer) writePassRegistry(home string, repo Repo) error {
	search, err := readRegistry(ix.cfg.RegistryPath)
	if err != nil {
		return err
	}
	ws, ok := search.Workspaces[ix.cfg.Workspace]
	if !ok {
		return fmt.Errorf("workspace %q is missing from the search registry", ix.cfg.Workspace)
	}
	for _, project := range ws.Projects {
		if project.Path == repo.Path {
			// Keep the workspace and project names that identify stored vectors.
			ws.Projects = []registryProj{project}
			if err := writePassConfig(home, ix.cfg.ExcludeDirs); err != nil {
				return err
			}
			return writeRegistry(filepath.Join(home, ".grepai", "workspace.yaml"), &registryDoc{
				Version:    search.Version,
				Workspaces: map[string]registryWS{ix.cfg.Workspace: ws},
			})
		}
	}
	return fmt.Errorf("repository is missing from workspace %q", ix.cfg.Workspace)
}

// writePassConfig gives grepai the ignore list the fingerprint walks with.
//
// The pass home is the only config grepai reads in this mode, so writing it
// here is what keeps the two sets of exclusions identical. Without it grepai
// applies its own stock list, which is a different list: measured against this
// gateway's defaults it indexed `vendor` and `bin` (invisible to the
// fingerprint) and skipped `target`, `venv` and `.terraform` (counted by the
// fingerprint). Either direction is a defect -- the first hides drift, the
// second reports drift that was never indexed.
//
// The gateway's own state directories are unconditional: grepai rewrites
// .grepai/ on every pass, so leaving it indexable makes every repository look
// changed immediately after it was indexed.
func writePassConfig(home string, exclude []string) error {
	ignore := make([]string, 0, len(exclude)+2)
	ignore = append(ignore, ".git", ".grepai")
	for _, dir := range exclude {
		if dir == ".git" || dir == ".grepai" {
			continue
		}
		ignore = append(ignore, dir)
	}
	var b strings.Builder
	b.WriteString("version: 1\nignore:\n")
	for _, dir := range ignore {
		fmt.Fprintf(&b, "    - %s\n", dir)
	}
	path := filepath.Join(home, ".grepai", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create pass config directory: %w", err)
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		return fmt.Errorf("write pass config: %w", err)
	}
	return nil
}
