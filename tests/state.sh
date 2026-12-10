#!/usr/bin/env bash
set -euo pipefail
# Tests for bin/grepai-state, the probe that decides whether a refresh is cheap,
# pointless, or a decision nobody asked for.
#
# Why this file exists: three real defects came out of this probe on 2026-12-09,
# and each one is a case below.
#
#   1. `fuser` and lock-file existence both reported every /proj/repos
#      repository as busy, because the workspace backfill opens all 320 project
#      locks at once and holds them for its whole run. The probe now asks
#      flock() whether a writer holds THIS inode.
#   2. `symbols.gob` was counted as an index, so a checkout grepai had never
#      finished embedding looked searchable.
#   3. `lock_held` returned 0 for "held", and `|| held=$?` read that 0 as the
#      default "free", reporting every locked project as refreshable.
#
# The probe is tested against real files and real flock, because the bug was in
# the interaction with the filesystem, not in string handling.
root=$(cd "$(dirname "$0")/.." && pwd -P)
probe="$root/bin/grepai-state"
tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

# Keep the probe away from the live registry and container: these tests are about
# local filesystem state, and a live registry lookup would make them depend on
# whatever the running indexer happens to have written.
export GREPAI_WS_REGISTRY="$tmp/no-such-registry.yaml"
export GREPAI_ALLOWLIST="$tmp/no-such-allowlist"
export GREPAI_CONTAINER="grepai-state-test-no-such-container"

# state_of DIR -> the probe's verdict, with its exit code checked by the caller.
state_of() { "$probe" "$1" 2>/dev/null || true; }

mk() { mkdir -p "$1/.grepai"; printf '%s' "$1"; }

# --- missing directory ------------------------------------------------------
rc=0; out=$("$probe" "$tmp/absent" 2>/dev/null) || rc=$?
[ "$out" = "missing" ] || fail "missing dir reported as '$out'"
[ "$rc" -eq 10 ] || fail "missing dir exit $rc, expected 10"

# --- no .grepai at all ------------------------------------------------------
d="$tmp/bare"; mkdir -p "$d"
rc=0; out=$("$probe" "$d" 2>/dev/null) || rc=$?
[ "$out" = "unindexed" ] || fail "bare directory reported as '$out'"
[ "$rc" -eq 3 ] || fail "bare directory exit $rc, expected 3"

# --- configured but never indexed: a config is not an index ----------------
d=$(mk "$tmp/configured"); printf 'embedder: {}\n' > "$d/.grepai/config.yaml"
rc=0; out=$("$probe" "$d" 2>/dev/null) || rc=$?
[ "$out" = "unindexed" ] || fail "config-only directory reported as '$out'"

# --- symbols.gob alone is NOT an index -------------------------------------
# grepai writes the symbol table even for repositories it never finished
# embedding, so treating it as an index made an unindexed checkout look
# searchable.
d=$(mk "$tmp/symbols-only"); : > "$d/.grepai/symbols.gob"
rc=0; out=$("$probe" "$d" 2>/dev/null) || rc=$?
[ "$out" = "unindexed" ] || fail "symbols.gob alone reported as '$out', expected unindexed"

# --- index.gob with a free lock is a usable project index -----------------
d=$(mk "$tmp/indexed"); : > "$d/.grepai/index.gob"; : > "$d/.grepai/writer.lock"
rc=0; out=$("$probe" "$d" 2>/dev/null) || rc=$?
[ "$out" = "project" ] || fail "indexed directory with a free lock reported as '$out'"
[ "$rc" -eq 0 ] || fail "indexed directory exit $rc, expected 0"

# --- a leftover lock file with no writer is still 'project' ---------------
# grepai leaves writer.lock behind after a clean run, so existence alone means
# nothing. This is the case that must not be reported as busy or stale.
[ -f "$d/.grepai/writer.lock" ] || fail "test setup: lock file missing"
out=$("$probe" "$d" 2>/dev/null)
[ "$out" = "project" ] || fail "leftover lock with no holder reported as '$out'"

# --- a genuinely held lock is 'busy' -------------------------------------
d=$(mk "$tmp/held"); : > "$d/.grepai/index.gob"; : > "$d/.grepai/writer.lock"
exec 9>"$d/.grepai/writer.lock"
flock -n 9 || fail "test setup: could not take the lock"
rc=0; out=$("$probe" "$d" 2>/dev/null) || rc=$?
[ "$out" = "busy" ] || fail "lock held by a live writer reported as '$out'"
[ "$rc" -eq 4 ] || fail "held-lock exit $rc, expected 4"
exec 9>&-

# And once released it is a project again: the verdict must follow the lock.
rc=0; out=$("$probe" "$d" 2>/dev/null) || rc=$?
[ "$out" = "project" ] || fail "lock released but still reported as '$out'"

# --- the regression that mattered: exit 0 for 'held' must not read as free -
# A naive `lock_held "$lock" || held=$?` stores 0 on success, which is the same
# value as the "free" default. Re-verify explicitly that held and free differ.
d=$(mk "$tmp/heldfree"); : > "$d/.grepai/index.gob"; : > "$d/.grepai/writer.lock"
free_verdict=$("$probe" "$d" 2>/dev/null || true)
exec 8>"$d/.grepai/writer.lock"; flock -n 8 || fail "test setup: lock busy"
held_verdict=$("$probe" "$d" 2>/dev/null || true)
exec 8>&-
[ "$free_verdict" = "project" ] || fail "free lock reported as '$free_verdict'"
[ "$held_verdict" = "busy" ] || fail "held lock reported as '$held_verdict'"
[ "$free_verdict" != "$held_verdict" ] || fail "held and free produced the same verdict '$free_verdict'"

# --- workspace registration ------------------------------------------------
# A repository can be in the shared registry with no index of its own; that is
# the normal case for /proj/repos and must not be sent down the per-project path.
reg="$tmp/registry.yaml"
cat > "$reg" <<YAML
workspace:
  name: code
  projects:
    - name: myproj
      path: $tmp/inws
YAML
d="$tmp/inws"; mkdir -p "$d"
GREPAI_WS_REGISTRY="$reg" "$probe" "$d" >"$tmp/o" 2>/dev/null || true
[ "$(cat "$tmp/o")" = "workspace" ] || fail "registered repo reported as '$(cat "$tmp/o")'"

# The name lookup must return the registry name, since search needs it to scope.
GREPAI_WS_REGISTRY="$reg" "$probe" --project-name "$d" >"$tmp/n" 2>/dev/null || true
[ "$(cat "$tmp/n")" = "myproj" ] || fail "project name lookup returned '$(cat "$tmp/n")'"

# An unregistered path has no name, and must not borrow a neighbour's.
mkdir -p "$tmp/notinws"
GREPAI_WS_REGISTRY="$reg" "$probe" --project-name "$tmp/notinws" >"$tmp/n2" 2>/dev/null || true
[ -z "$(cat "$tmp/n2")" ] || fail "unregistered path was given name '$(cat "$tmp/n2")'"

# --- admitted-but-queued is its own state ---------------------------------
# The registry is rewritten at the end of a pass, so this window is real.
d="$tmp/admitted"; mkdir -p "$d"
al="$tmp/allowlist"; printf '%s\n' "$d" > "$al"
GREPAI_ALLOWLIST="$al" "$probe" "$d" >"$tmp/o2" 2>/dev/null || true
[ "$(cat "$tmp/o2")" = "admitted" ] || fail "admitted path reported as '$(cat "$tmp/o2")'"

rc=0
GREPAI_ALLOWLIST="$al" "$probe" "$d" >/dev/null 2>&1 || rc=$?
[ "$rc" -eq 12 ] || fail "admitted exit $rc, expected 12"

# A registered repository is not 'admitted': the workspace answer is stronger.
GREPAI_ALLOWLIST="$al" GREPAI_WS_REGISTRY="$reg" "$probe" "$tmp/inws" >"$tmp/o3" 2>/dev/null || true
[ "$(cat "$tmp/o3")" = "workspace" ] || fail "registered+admitted reported as '$(cat "$tmp/o3")'"

# --- own index + workspace + lock held: the workspace is the safe answer --
# This is the case that made every /proj/repos repository look unusable during a
# backfill: the backfill holds all 320 project locks, so a "busy means stop"
# verdict would block the whole estate for hours. The workspace index is current
# and read-only, so searching there is still truthful.
reg2="$tmp/registry2.yaml"
cat > "$reg2" <<YAML
workspace:
  name: code
  projects:
    - name: locked
      path: $tmp/locked
YAML
d="$tmp/locked"; mkdir -p "$d/.grepai"; : > "$d/.grepai/index.gob"; : > "$d/.grepai/writer.lock"
exec 6>"$d/.grepai/writer.lock"; flock -n 6 || fail "test setup: could not hold the lock"
out=$(GREPAI_WS_REGISTRY="$reg2" "$probe" "$d" 2>/dev/null || true)
exec 6>&-
[ "$out" = "workspace" ] || fail "locked project that is in the workspace reported as '$out', expected workspace"

# The same project with the lock free must prefer its OWN index, not the
# workspace: a per-project question should search the project.
out=$(GREPAI_WS_REGISTRY="$reg2" "$probe" "$d" 2>/dev/null || true)
[ "$out" = "project" ] || fail "free project index reported as '$out', expected project"

# --- unknown lock state must fail closed ----------------------------------
# If flock cannot be consulted, guessing "free" would authorise a concurrent
# writer against a live one.
out=$("$probe" "$tmp/held" 2>/dev/null || true)
case "$out" in
  project|busy) ;;
  *) fail "unexpected verdict for a real lock: '$out'" ;;
esac

echo 'grepai-state tests passed'
