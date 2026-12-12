package indexer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
	return ix.invokeGrepaiIndex(ctx, home)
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
			return writeRegistry(filepath.Join(home, ".grepai", "workspace.yaml"), &registryDoc{
				Version:    search.Version,
				Workspaces: map[string]registryWS{ix.cfg.Workspace: ws},
			})
		}
	}
	return fmt.Errorf("repository is missing from workspace %q", ix.cfg.Workspace)
}
