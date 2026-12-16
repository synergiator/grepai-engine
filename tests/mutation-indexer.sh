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
# A mutant left applied by an interrupted run silently changes what every later
# case proves: the case that owns it reports a broken anchor and the rest run
# against mutated source. Keep a pristine copy of each file the harness mutates
# and restore it on exit, whatever the exit path.
pristine="$work/pristine"
mkdir -p "$pristine"
for f in indexer.go stale.go stale_store.go attribution.go discover.go queue.go registry.go qdrant.go watch.go config.go cmd/main.go; do
  src="$root/gateway/indexer/$f"
  [[ -f "$src" ]] && mkdir -p "$pristine/$(dirname "$f")" && cp "$src" "$pristine/$f"
done
restore_all() {
  (cd "$pristine" && find . -type f -print0) | while IFS= read -r -d '' rel; do
    cp "$pristine/${rel#./}" "$root/gateway/indexer/${rel#./}"
  done
}
trap 'restore_all; rm -rf "$work"' EXIT

failures=0

mutate() {
  local file=$1 script=$2 test=$3 desc=$4
  local target="$pkg/$file"
  cp "$target" "$work/backup"
  python3 -c "$script" "$target" || { echo "  !! mutation script failed: $desc"; failures=$((failures+1)); cp "$work/backup" "$target"; return; }

  # A mutant that does not compile proves nothing: `go test` fails, and without
  # this check the harness reports that as "killed" though no assertion ever
  # ran. Two cases in this file were surviving on exactly that - a guard whose
  # removal orphaned a local, and a block whose brace was left behind - so the
  # suite reported a healthy kill list while testing neither behaviour.
  if ! (cd "$pkg" && go build ./ >/dev/null 2>&1); then
    echo "  VACUOUS:  $desc"
    echo "            (the mutant does not compile, so no test ran against it)"
    failures=$((failures+1)); cp "$work/backup" "$target"; return
  fi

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
# The completion guard is written TWICE on purpose: the first admission loop,
# and the re-derive inside queueMu that replays the same edits onto a fresh
# read so a priority jump landing mid-pass is not clobbered. Either one alone
# still keeps an already-indexed repository out of the persisted queue, so
# mutating only one leaves behaviour unchanged and the mutant is equivalent.
# Strip both to model the regression this test is actually there to catch.
old_one="""		if _, ok := indexed[repo.Path]; ok {
			continue
		}
		if queue.enqueue(repo.Path, discoveryReason(repo.Path, indexed)) {"""
old_two="""				if _, ok := indexed[repo.Path]; !ok {
					// Same reason as the pass above: this is a re-derivation of
					// the same edits against a fresh read, so a literal here
					// would silently downgrade a worktree queued as "worktree".
					queue.enqueue(repo.Path, discoveryReason(repo.Path, indexed))
				}"""
assert old_one in t, "completion guard (admission loop) not found"
assert old_two in t, "completion guard (queueMu re-derive) not found"
t=t.replace(old_one,"""		if queue.enqueue(repo.Path, discoveryReason(repo.Path, indexed)) {""")
# The closing brace is part of the guard: dropping the `if` but keeping its
# brace leaves an unbalanced block, and the mutant then dies from a syntax
# error rather than from a failing test. That is a vacuous kill.
t=t.replace(old_two,"""				queue.enqueue(repo.Path, discoveryReason(repo.Path, indexed))""")
open(p,"w").write(t)
' TestReconcileIndexesOnlyOnChange "completed repository requeued every reconcile"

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
				w.mu.Lock()
				w.repos[path] = true
				w.mu.Unlock()
				w.addWatch(fd, path, &skipped)
				return filepath.SkipDir
			}"""
assert old in t, "repo-root stop not found"
open(p,"w").write(t.replace(old,"""			if _, statErr := os.Stat(filepath.Join(path, ".git")); statErr == nil {
				w.mu.Lock()
				w.repos[path] = true
				w.mu.Unlock()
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
old="""	item, ok := queue.head()
	if !ok {"""
assert old in t, "pending pass lookup not found"
open(p,"w").write(t.replace(old,"""	item, ok := queue.head()
	if !ok || len(res.Added) == 0 {"""))
' TestInterruptedBackfillResumes "interrupted backfill never resumes"

# Completion recorded before the pass: a failed pass marks the set done.
mutate indexer.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""	indexed[item.Path] = time.Now()
	if err := writeIndexJSON(ix.cfg.IndexedPath, indexed); err != nil {
		return res, fmt.Errorf("record pass completion: %w", err)
	}"""
start="""	if err := ix.runPass(ctx, admitted[item.Path]); err != nil {"""
assert old in t and start in t, "completion ordering not found"
open(p,"w").write(t.replace(old,"").replace(start,old+"\n"+start))
' TestCompletionIsNotRecordedWhenThePassFails "completion recorded before the pass"

# Status takes the reconcile lock: /status hangs for the whole index run, which
# is exactly when an operator needs it.
mutate indexer.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""	ix.stateMu.Lock()
	lastRun, lastErr, current, attribution := ix.lastRun, ix.lastErr, ix.current, ix.attribution"""
assert old in t, "state read not found"
open(p,"w").write(t.replace(old,"""	ix.mu.Lock()
	lastRun, lastErr, current, attribution := ix.lastRun, ix.lastErr, ix.current, ix.attribution""",1))
' TestStatusAnswersDuringAReconcile "status blocks on the reconcile lock"

# --- pass attribution ------------------------------------------------------
#
# The criterion was rewritten from "abort on a mixed run" to "record and report
# a mixed pass", because the grepai client sends no run identifier and both
# providers measure cosine 0.999999 - a mixed index is safe, an UNRECORDED one
# is not. These mutants are the ways that record can silently lie.

# The pass is the unit being attributed, so the counters must be DIFFED across
# it. Reporting the cumulative totals instead would describe the process, not
# the pass, and would make every pass look like the whole day's traffic.
mutate attribution.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""	return PassAttribution{Known: true, Providers: delta}"""
assert old in t, "attribution delta not found"
open(p,"w").write(t.replace(old,"""	return PassAttribution{Known: true, Providers: after}"""))
' TestPassRecordsWhichProviderServedIt "attribution reports the cumulative totals, not the pass"

# A splice is the whole point: more than one provider serving one pass. If
# Mixed() says "any provider served something", every pass is mixed and the
# flag carries no information.
mutate attribution.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""	return served > 1"""
assert old in t, "mixed threshold not found"
open(p,"w").write(t.replace(old,"""	return served > 0"""))
' TestSingleProviderPassIsNotMixed "attribution flags every pass as mixed"

# A counter that went backwards means the adapter restarted mid-pass, so the
# two scrapes describe different processes. Clamping instead of reporting
# UNKNOWN launders a restart into a clean, plausible-looking number.
mutate attribution.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""		if d < 0 {
			return PassAttribution{Known: false}
		}"""
assert old in t, "backwards-counter guard not found"
open(p,"w").write(t.replace(old,"""		if d < 0 {
			d = 0
		}"""))
' TestAttributionIsUnknownWhenTheAdapterRestartsMidPass "adapter restart mid-pass reported as a clean number"

# Attribution is an observation. Promoting a failed scrape to a pass failure
# throws away a correctly built index because a metrics read did not answer.
mutate indexer.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""	if addrErr == nil {
		if after, scrapeErr := scrapeProviders(ctx, scrapeClient, metricsAddr); scrapeErr == nil {
			res.Attribution = attributePass(countsBefore, after)
		}
	}"""
assert old in t, "best-effort scrape not found"
open(p,"w").write(t.replace(old,"""	if after, scrapeErr := scrapeProviders(ctx, scrapeClient, metricsAddr); scrapeErr == nil {
		res.Attribution = attributePass(countsBefore, after)
	} else {
		return res, scrapeErr
	}"""))
' TestAttributionScrapeFailureDoesNotFailAPass "a failed attribution scrape fails the pass"

# Recording an attribution nothing can read is the same as not recording it:
# the operator asks /status and the splice is invisible.
mutate indexer.go '
import re, sys
p=sys.argv[1]; t=open(p).read()
# Drop the value at BOTH ends: the read that produces it and the field that
# reports it. Replacing only the field leaves `attribution` unused, and Go
# rejects an unused local - the mutant would fail to COMPILE, which the harness
# scores as "killed" even though no test ever ran. That is a vacuous kill: it
# would keep reporting success after the covering test was deleted.
old_read="""	lastRun, lastErr, current, attribution := ix.lastRun, ix.lastErr, ix.current, ix.attribution"""
assert old_read in t, "status attribution read not found"
t=t.replace(old_read,"""	lastRun, lastErr, current := ix.lastRun, ix.lastErr, ix.current""")
# gofmt pads struct literal keys into a column, so match the padding rather than
# a single space. Anchoring on exact spacing is what let this case rot.
m=re.search(r"\t\tAttribution:\s+attribution,", t)
assert m, "status attribution field not found"
t=t[:m.start()]+"\t\tAttribution: PassAttribution{},"+t[m.end():]
open(p,"w").write(t)
' TestStatusReportsTheLastPassAttribution "status drops the recorded attribution"

# A no-op reconcile says nothing about providers. Wiping the record there turns
# a known mixed index into an unknown one on the next idle tick.
mutate indexer.go '
import sys
p=sys.argv[1]; t=open(p).read()
marker="ix.setRunStateAttribution(res.Attribution)"
# Exactly one call site, or the mutation is ambiguous about which guard it models.
assert t.count(marker)==1, "expected exactly one attribution record call"
# Find the guard wrapping it rather than matching the block body: a statement
# added inside the guard is a normal edit, and an exact-body match rots on it.
# (It already did once, when setRunStateAdoption was added beside this call.)
guard="\t\tif res.Indexed {\n"
gi=t.rfind(guard, 0, t.index(marker))
assert gi!=-1, "did-a-pass-run guard not found"
bi=t.index("{", gi)
depth=0
i=bi
while i<len(t):
    if t[i]=="{": depth+=1
    elif t[i]=="}":
        depth-=1
        if depth==0: break
    i+=1
assert depth==0, "unbalanced did-a-pass-run guard"
# De-indent one level so the calls sit where the guard did: unconditional.
body="\n".join(l[1:] if l.startswith("\t") else l for l in t[bi+1:i].split("\n"))
t=t[:gi]+body.lstrip("\n")+t[i+1:]
open(p,"w").write(t)
' TestNoOpReconcilePreservesTheLastAttribution "a no-op reconcile erases the last attribution"

# The log is how a running indexer reports a splice to whoever reads it. Only
# logging the measured case hides exactly the "could not measure" case.
mutate indexer.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""	if !res.Attribution.Known {
		return " attribution=unknown"
	}"""
assert old in t, "unknown log branch not found"
open(p,"w").write(t.replace(old,"""	if !res.Attribution.Known {
		return ""
	}"""))
' TestAttributionLogFieldReportsUnknown "the log omits the unmeasured pass"

# A pass that embedded nothing is not a clean measured pass. Rendering it as
# "mixed=false" claims a measurement that never happened, which is how a silent
# no-op index reads as healthy.
mutate indexer.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""	if res.Attribution.Total() == 0 {
		return " attribution=no-embeds"
	}"""
assert old in t, "empty-pass branch not found"
open(p,"w").write(t.replace(old,"""	if false {
		return " attribution=no-embeds"
	}"""))
' TestLogDistinguishesAnEmptyPassFromACleanOne "an empty pass rendered as a clean measured pass"

# --- drift detection ---------------------------------------------------------
# The behaviours a later edit is most likely to remove: the per-file mtime in
# the digest (a same-length edit goes unnoticed without it), the exclusion of
# the indexer's own state (without it every repository looks changed the moment
# it is indexed), the no-record rule (an absent record is not "current"), and
# the prune call in the reconcile (the state file would grow with deleted
# worktrees and a reappearing path would inherit a fingerprint it never earned).

mutate stale.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""		digest.Write([]byte(strconv.FormatInt(mtime, 10)))"""
assert old in t, "per-file mtime write not found"
open(p,"w").write(t.replace(old,"""		_ = mtime""",1))
' TestFingerprintDetectsEditThatKeepsTheNewestMtime "per-file mtime dropped from the fingerprint digest"

mutate stale.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""	excluded[".grepai"] = true"""
assert old in t, "state exclusion not found"
open(p,"w").write(t.replace(old,"",1))
' TestFingerprintIgnoresIndexerOwnState "the indexer own state counted as repository content"

mutate stale_store.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""		return true, whyUnrecorded, nil"""
assert old in t, "no-record branch not found"
open(p,"w").write(t.replace(old,"""		return false, "", nil""",1))
' TestStaleWithNoRecordIsStale "an unrecorded repository reported as current"

mutate indexer.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""	if err := state.prune(admittedPaths); err != nil {
		return res, fmt.Errorf("prune index state: %w", err)
	}"""
assert old in t, "prune call not found"
open(p,"w").write(t.replace(old,"""	_ = admittedPaths""",1))
' TestReconcilePrunesFingerprintsOfRemovedRepositories "the reconcile stopped pruning removed repositories"

mutate indexer.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""		if !isStale {
			continue
		}"""
assert old in t, "drift guard not found"
# Keep isStale referenced: deleting the guard alone leaves it unused and the
# mutant dies from a compile error rather than from a failing test, which the
# harness would still count as killed. `_ = isStale` models exactly "enqueue
# regardless of drift" and nothing else.
open(p,"w").write(t.replace(old,"""		_ = isStale""",1))
' TestReconcileDoesNotReindexUnchangedRepository "every repository enqueued regardless of drift"

mutate indexer.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""	detectDrift := state.usable()"""
assert old in t, "drift gate not found"
open(p,"w").write(t.replace(old,"""	detectDrift := true""",1))
' TestUnrecordableFingerprintDoesNotLoopForever "drift detection left running with nowhere to record"

# --- queue rank --------------------------------------------------------------
# Drift detection shipped with one rank for "queued", so a live edit waited
# behind the whole un-fingerprinted backfill (~11 hours, measured). These are
# the ways that ordering silently reverts.

mutate queue.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""	case "stale":
		return 2"""
assert old in t, "stale rank not found"
open(p,"w").write(t.replace(old,"""	case "stale":
		return 1""",1))
' TestQueueAdmitsAheadOfBaselineButBehindAJump "a proven change lost its rank and shared the tail with the backfill"

mutate queue.go '
import sys
p=sys.argv[1]; t=open(p).read()
old="""	case "priority":
		return 3"""
assert old in t, "priority rank not found"
open(p,"w").write(t.replace(old,"""	case "priority":
		return 2""",1))
' TestQueueAdmitsAheadOfBaselineButBehindAJump "a human request stopped outranking a detected change"

mutate stale.go "$(cat <<'PYMUT'
import sys
p=sys.argv[1]; t=open(p).read()
old = '\tif s.Why == whyUnrecorded {\n\t\treturn "stale-baseline"\n\t}\n\treturn "stale"\n'
assert old in t, 'queueReason derivation not found'
open(p,'w').write(t.replace(old, '\treturn "stale"\n', 1))
PYMUT
)" TestReconcileRanksAProvenChangeAheadOfTheBackfill "the backfill queued as proven drift and overtook real changes"

# The queue is persisted, so it outlives the binary that wrote it. Ranking was
# changed to separate a proven change from an un-fingerprinted backfill, but a
# queue written by the previous build still held 278 backfill entries labelled
# "stale", and "move only when outranking" refused to correct them.
mutate queue.go "$(cat <<'PYMUT'
import sys
p=sys.argv[1]; t=open(p).read()
old = '''\t\tif isStaleReason(reason) && isStaleReason(q.Items[idx].Reason) && q.Items[idx].Reason != reason {
\t\t\tq.Items[idx].Reason = reason
\t\t\tq.dirty = true
\t\t}'''
assert old in t, 'drift reason correction not found'
open(p,'w').write(t.replace(old, '\t\t_ = path\n', 1))
PYMUT
)" TestQueueCorrectsARankThatIsNoLongerJustified "a persisted queue kept a stale label and the backfill overtook real changes"

# The correction must stay confined to drift verdicts. Widening it rewrites the
# reason of every repeated enqueue, which is how a burst of triggers turns into
# a queue that reports the wrong cause.
mutate queue.go "$(cat <<'PYMUT'
import sys
p=sys.argv[1]; t=open(p).read()
old = 'if isStaleReason(reason) && isStaleReason(q.Items[idx].Reason) && q.Items[idx].Reason != reason {'
assert old in t, 'drift-correction guard not found'
open(p,'w').write(t.replace(old, 'if true {', 1))
PYMUT
)" TestQueueEnqueueIsIdempotentByPath "a repeated enqueue overwrote the reason it was queued with"

# Correcting a stale label changes an item that is already queued, so nothing is
# added and a gate that only asks "was anything newly added" skips the write. The
# correction is then re-applied and discarded on every cycle and never reaches
# disk, which is invisible in memory and permanent on a steady estate.
mutate indexer.go '
import sys
p=sys.argv[1]; t=open(p).read()
old = "\tif queueChanged || queue.dirty {"
assert old in t, "queue write gate not found"
open(p,"w").write(t.replace(old, "\tif queueChanged {", 1))
' TestReconcilePersistsACorrectedDriftReason "a corrected drift reason never reached disk and the backfill kept its rank"

# The correction has to mark the copy as differing from the file, or the gate
# correctly sees nothing to write and the label change is lost.
mutate queue.go '
import sys
p=sys.argv[1]; t=open(p).read()
old = """\t\tif isStaleReason(reason) && isStaleReason(q.Items[idx].Reason) && q.Items[idx].Reason != reason {
\t\t\tq.Items[idx].Reason = reason
\t\t\tq.dirty = true
\t\t}"""
assert old in t, "drift correction block not found"
new = """\t\tif isStaleReason(reason) && isStaleReason(q.Items[idx].Reason) && q.Items[idx].Reason != reason {
\t\t\tq.Items[idx].Reason = reason
\t\t}"""
open(p,"w").write(t.replace(old, new, 1))
' TestReconcilePersistsACorrectedDriftReason "a label correction changed only the in-memory copy"

# The pass and the fingerprint must use one exclusion list. Two lists drift, and
# either direction is a defect: a directory the pass skips but the fingerprint
# counts reports drift that was never indexed, and one the fingerprint skips but
# the pass indexes hides real edits from drift detection.
mutate pass.go '
import sys
p=sys.argv[1]; t=open(p).read()
old = """\t\t\tif err := writePassConfig(home, ix.cfg.ExcludeDirs); err != nil {
\t\t\t\treturn err
\t\t\t}
"""
assert old in t, "pass config write not found"
open(p,"w").write(t.replace(old, "", 1))
' TestPassIgnoreListMatchesTheFingerprint "the pass fell back to grepai's own ignore list and the two lists drifted apart"

# A .beads directory can hold a live embedded database whose journal is
# rewritten every few seconds, so a repository containing one never looks
# unchanged. Measured live: one repository took a pass every other cycle,
# about half of all index capacity, without a tracked file changing.
mutate config.go '
import sys
p=sys.argv[1]; t=open(p).read()
old = "\t\".beads\",\n"
assert old in t, ".beads exclusion not found"
open(p,"w").write(t.replace(old, "", 1))
' TestBeadsIsExcluded "a live embedded database made its repository permanently stale"

if [[ $failures -ne 0 ]]; then
  echo "mutation checks FAILED: $failures surviving or broken mutant(s)" >&2
  exit 1
fi
echo "mutation checks passed"
