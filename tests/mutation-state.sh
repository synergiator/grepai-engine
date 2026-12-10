#!/usr/bin/env bash
set -uo pipefail
# Mutation checks for bin/grepai-state and the state gate in bin/grepai-ctx.
#
# Each case is a change that SHOULD break tests/state.sh or tests/ctx.sh. The
# behaviours chosen are the ones a later edit is most likely to "simplify" back
# out, and each one caused or would have caused a real failure:
#
#   - lock detection by file existence (reports every repo busy during a backfill)
#   - fuser instead of flock (same, plus it misses flock-only holders)
#   - symbols.gob counted as an index (an unindexed checkout looks searchable)
#   - the held/free exit-code confusion (a locked project reports "refreshable")
#   - admitted folded into unindexed (a queued repo is reported as never indexed)
#   - the workspace fallback removed (a repo locked by a backfill becomes unusable)
#   - the miss-level threshold ignored (weak matches presented as answers)
#   - searching the workspace without --project (sibling projects at top scores)
#
# A shell script has no importable units, so this applies each mutant to the real
# file, runs the suite, requires failure, and restores the file.
root=$(cd "$(dirname "$0")/.." && pwd -P)
probe="$root/bin/grepai-state"
ctx="$root/bin/grepai-ctx"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

failures=0
total=0

mutate() {
  local target=$1 script=$2 suite=$3 desc=$4
  total=$((total+1))
  cp "$target" "$work/backup"
  if ! python3 -c "$script" "$target" 2>"$work/err"; then
    echo "  !! mutation script failed: $desc"
    sed 's/^/     /' "$work/err"
    failures=$((failures+1))
    cp "$work/backup" "$target"
    return
  fi
  if (cd "$root" && bash "$suite" >/dev/null 2>&1); then
    echo "  SURVIVED: $desc"
    echo "            ($suite passed with the mutation applied)"
    failures=$((failures+1))
  else
    echo "  killed:   $desc"
  fi
  cp "$work/backup" "$target"
}

echo "grepai-state / grepai-ctx mutation checks"

# Lock detection by existence alone: the original bug. grepai leaves writer.lock
# behind after every clean run, so this reports "busy"/"stale" forever.
mutate "$probe" '
import sys
p=sys.argv[1]; t=open(p).read()
old="""  if command -v flock >/dev/null 2>&1; then
    flock -n -E 75 \"$lock\" -c true 2>/dev/null || rc=$?
    case \"$rc\" in
      0)  return 1 ;;
      75) return 0 ;;
      *)  return 2 ;;
    esac
  fi
  return 2"""
new="""  return 0"""
assert old in t, "flock probe not found"
open(p,"w").write(t.replace(old,new))
' tests/state.sh "a lock file is treated as a live holder"

# Invert the lock verdict: held reports as free. This is the `|| held=$?` bug.
mutate "$probe" '
import sys
p=sys.argv[1]; t=open(p).read()
old="""      0)  return 1 ;;
      75) return 0 ;;"""
new="""      0)  return 0 ;;
      75) return 1 ;;"""
assert old in t, "lock verdict branch not found"
open(p,"w").write(t.replace(old,new))
' tests/state.sh "held and free lock verdicts swapped"

# Count symbols.gob as an index.
mutate "$probe" '
import sys
p=sys.argv[1]; t=open(p).read()
old="""if [[ -f \"$state_dir/index.gob\" ]]; then
  has_own_index=1
fi"""
new="""if compgen -G \"$state_dir/*.gob\" >/dev/null 2>&1; then
  has_own_index=1
fi"""
assert old in t, "index.gob test not found"
open(p,"w").write(t.replace(old,new))
' tests/state.sh "any .gob is treated as the index"

# Fold admitted into unindexed: the queued window becomes invisible.
mutate "$probe" '
import sys
p=sys.argv[1]; t=open(p).read()
old="""if admitted; then
  emit \"admitted\"
  exit 12
fi

"""
assert old in t, "admitted branch not found"
open(p,"w").write(t.replace(old,""))
' tests/state.sh "admitted-but-queued reported as unindexed"

# Drop the workspace fallback for a project whose lock is held. The measured
# consequence: every /proj/repos repo is unusable for the length of a backfill.
mutate "$probe" '
import sys
p=sys.argv[1]; t=open(p).read()
old="""      if in_workspace; then
        emit \"workspace\"
        exit 0
      fi
      emit \"busy\""""
new="""      emit \"busy\""""
assert old in t, "workspace fallback not found"
open(p,"w").write(t.replace(old,new))
' tests/state.sh "workspace fallback removed, locked repos reported busy"

# The ctx gate: fall through to indexing when the state cannot be read. This is
# the bug that made the original hang possible again.
mutate "$ctx" '
import sys
p=sys.argv[1]; t=open(p).read()
old="""  *)
    echo \"grepai-ctx: could not determine the index state; refusing to guess\" >&2
    exit 3
    ;;"""
new="""  *) ;;"""
assert old in t, "unknown-state refusal not found"
open(p,"w").write(t.replace(old,new))
' tests/ctx.sh "unreadable state falls through to indexing"

# The ctx gate: treat unindexed as searchable, so the hours-long first index is
# run silently - the reported defect.
mutate "$ctx" '
import sys
p=sys.argv[1]; t=open(p).read()
old="""  unindexed|missing)"""
new="""  unindexed_missing_disabled)"""
assert old in t, "unindexed branch not found"
open(p,"w").write(t.replace(old,new))
' tests/ctx.sh "unindexed checkout is searched instead of refused"

# The miss-level threshold inverted: weak matches reported as confident.
mutate "$ctx" '
import sys
p=sys.argv[1]; t=open(p).read()
old="""if top < threshold:"""
new="""if top >= threshold:"""
assert old in t, "threshold comparison not found"
open(p,"w").write(t.replace(old,new))
' tests/ctx.sh "low-confidence threshold inverted"

# Workspace search without --project: sibling projects win the top scores.
mutate "$ctx" '
import sys
p=sys.argv[1]; t=open(p).read()
old="""        --workspace code --project \"$project\" --json -n \"$limit\" \"$query\" 2>&1)\"; then"""
new="""        --workspace code --json -n \"$limit\" \"$query\" 2>&1)\"; then"""
assert old in t, "scoped workspace search not found"
open(p,"w").write(t.replace(old,new))
' tests/ctx.sh "workspace search not scoped to the current project"

# The refresh timeout removed: a pathological refresh blocks the caller forever,
# which is the 180 s hang reported in the first place.
mutate "$ctx" '
import sys
p=sys.argv[1]; t=open(p).read()
old="index_out=\"$(timeout \"$refresh_budget\" \"$grepai\" index 2>&1)\""
new="index_out=\"$(\"$grepai\" index 2>&1)\""
assert old in t, "bounded refresh not found"
open(p,"w").write(t.replace(old,new))
' tests/ctx.sh "refresh runs unbounded"

echo
if [[ $failures -eq 0 ]]; then
  echo "all $total mutants killed"
else
  echo "$failures of $total mutants SURVIVED"
  exit 1
fi
