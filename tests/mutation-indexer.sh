#!/usr/bin/env bash
# Mutation checks for the index lifecycle service.
#
# Each case is a change that SHOULD break the suite. The behaviours chosen are
# the ones a later edit is most likely to "simplify" back out: the nested-repo
# skip (duplicate vectors), the duplicate-name qualifier (silently dropped
# repositories), the collection width (every write fails), the index-on-change
# guard (a full reindex every interval), the atomic write, and the request-mode
# admission gate.
#
# Each mutant is applied to a copy of the real file, the named test is run, and
# the mutant must be killed.
set -uo pipefail

root=$(cd "$(dirname "$0")/.." && pwd -P)
pkg="$root/gateway/indexer"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

failures=0

mutate() {
  local file=$1 script=$2 test=$3 desc=$4
  local target="$pkg/$file"
  cp "$target" "$work/backup"
  python3 -c "$script" "$target" || { echo "  !! mutation script failed: $desc"; failures=$((failures+1)); cp "$work/backup" "$target"; return; }

  if (cd "$pkg" && go test -run "$test" ./ >/dev/null 2>&1); then
    echo "  SURVIVED: $desc"
    echo "            ($test passed with the mutation applied)"
    failures=$((failures+1))
  else
    echo "  killed:   $desc"
  fi
  cp "$work/backup" "$target"
}

echo "indexer mutation checks"

mutate discover.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""				// Do NOT descend: anything inside belongs to this repository,
				// and registering it separately would duplicate its content.
				return filepath.SkipDir"""
assert old in t, "nested skip not found"
open(p,"w").write(t.replace(old,"""				return nil"""))
' TestDiscoverSkipsNestedRepository "nested repository registered separately (duplicate vectors)"

mutate discover.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""		for _, i := range idxs {
			repos[i].Name = qualify(repos[i].Path, base, used)
			used[repos[i].Name] = true
		}"""
assert old in t, "qualify loop not found"
open(p,"w").write(t.replace(old,"""		for _, i := range idxs {
			repos[i].Name = base
		}"""))
' TestDuplicateBasenamesGetUniqueNames "duplicate basenames keep colliding names"

mutate discover.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""		if r.Root.Mode == ModeAuto || allow[r.Path] {"""
assert old in t, "admission filter not found"
open(p,"w").write(t.replace(old,"""		if true {"""))
' TestRequestModeAdmitsOnlyAllowlisted "request-mode roots admit everything"

mutate qdrant.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""		if actual != 0 && actual != size {"""
assert old in t, "width check not found"
open(p,"w").write(t.replace(old,"""		if false {"""))
' TestEnsureCollectionReportsWidthMismatch "collection width mismatch accepted silently"

mutate qdrant.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""	payload, _ := json.Marshal(map[string]any{
		"vectors": map[string]any{"size": size, "distance": "Cosine"},
	})"""
assert old in t, "create payload not found"
open(p,"w").write(t.replace(old,"""	payload, _ := json.Marshal(map[string]any{
		"vectors": map[string]any{"size": 1536, "distance": "Cosine"},
	})"""))
' TestEnsureCollectionCreatesAtModelWidth "collection created at the wrong width"

mutate indexer.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""	if !needIndex {
		ix.setRunState(nil, false)
		return res, nil
	}"""
assert old in t, "change guard not found"
open(p,"w").write(t.replace(old,"""	if false {
		ix.setRunState(nil, false)
		return res, nil
	}"""))
' TestReconcileIndexesOnlyOnChange "index run on every reconcile regardless of change"

mutate registry.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""		if ws.Store.Backend == "" && existing.Store.Backend != "" {
			ws.Store = existing.Store
		}"""
assert old in t, "preserve block not found"
open(p,"w").write(t.replace(old,"""		_ = existing.Store"""))
' TestSetProjectsPreservesExistingGrepaiConfig "grepai store/embedder config blanked on reconcile"

mutate registry.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""	return os.Rename(tmpName, path)
}

// SetProjects"""
assert old in t, "atomic rename not found"
open(p,"w").write(t.replace(old,"""	return os.WriteFile(path, raw, 0o600)
}

// SetProjects"""))
' TestWriteRegistryIsAtomic "registry rewritten in place instead of by rename"

mutate watch.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""		if ev.Mask&(syscall.IN_CREATE|syscall.IN_DELETE|syscall.IN_MOVED_FROM|syscall.IN_MOVED_TO) != 0 {"""
assert old in t, "event mask check not found"
open(p,"w").write(t.replace(old,"""		if false {"""))
' TestWatcherSignalsOnNewDirectory "watcher never signals on filesystem events"

mutate indexer.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""	embedder := registryEmbedder{
		Provider:    ix.cfg.Embedder.Provider,
		Model:       ix.cfg.Embedder.Model,
		Endpoint:    ix.cfg.Embedder.Endpoint,
		APIKey:      ix.cfg.Embedder.APIKey,
		Parallelism: ix.cfg.Embedder.Parallelism,
	}"""
assert old in t, "embedder seeding not found"
open(p,"w").write(t.replace(old,"""	embedder := registryEmbedder{}"""))
' TestFreshRegistryGetsUsableEmbedder "fresh registry written without an embedder"

mutate watch.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""			if _, statErr := os.Stat(filepath.Join(path, ".git")); statErr == nil {
				w.addWatch(fd, path, &skipped)
				return filepath.SkipDir
			}"""
assert old in t, "repo-root stop not found"
open(p,"w").write(t.replace(old,"""			if _, statErr := os.Stat(filepath.Join(path, ".git")); statErr == nil {
				w.addWatch(fd, path, &skipped)
				return nil
			}"""))
' TestWatcherDoesNotDescendIntoRepositories "watcher descends into repositories (watch starvation)"

mutate registry.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""	if ok && workspaceEqual(existing, ws) {
		return false, nil
	}"""
assert old in t, "workspace change test not found"
open(p,"w").write(t.replace(old,"""	if ok && sameProjects(existing.Projects, want) {
		return false, nil
	}"""))
' TestSetProjectsRepairsConfigWithUnchangedProjects "change test ignores everything but the project list"

# Resume removed: a pass runs only when the project set changes, so an
# interrupted backfill is never retried and the workspace stays half-indexed
# while every reconcile reports "no change".
mutate indexer.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""	needIndex := changed || completedFingerprint(ix.cfg.StatePath) != want"""
assert old in t, "resume condition not found"
open(p,"w").write(t.replace(old,"	needIndex := changed"))
' TestInterruptedBackfillResumes "interrupted backfill never resumes"

# Completion recorded before the pass: a failed pass marks the set done.
mutate indexer.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""	if err := ix.runIndex(ctx); err != nil {
		ix.setRunState(err, false)
		return res, err
	}
	// Only now is the set indexed to the end. Recorded after the pass, so an
	// interrupted run leaves the previous fingerprint in place and is retried.
	if err := recordCompletion(ix.cfg.StatePath, want); err != nil {
		ix.setRunState(err, false)
		return res, fmt.Errorf("record completion: %w", err)
	}"""
assert old in t, "completion ordering not found"
open(p,"w").write(t.replace(old,"""	if err := recordCompletion(ix.cfg.StatePath, want); err != nil {
		ix.setRunState(err, false)
		return res, fmt.Errorf("record completion: %w", err)
	}
	if err := ix.runIndex(ctx); err != nil {
		ix.setRunState(err, false)
		return res, err
	}"""))
' TestCompletionIsNotRecordedWhenThePassFails "completion recorded before the pass"

# Status takes the reconcile lock: /status hangs for the whole index run, which
# is exactly when an operator needs it.
mutate indexer.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""	ix.stateMu.Lock()
	lastRun, lastErr, indexing := ix.lastRun, ix.lastErr, ix.indexing
	ix.stateMu.Unlock()"""
assert old in t, "state read not found"
open(p,"w").write(t.replace(old,"""	ix.mu.Lock()
	lastRun, lastErr, indexing := ix.lastRun, ix.lastErr, ix.indexing
	ix.mu.Unlock()"""))
' TestStatusAnswersDuringAReconcile "status blocks on the reconcile lock"

if [[ $failures -ne 0 ]]; then
  echo "mutation checks FAILED: $failures surviving or broken mutant(s)" >&2
  exit 1
fi
echo "mutation checks passed"
