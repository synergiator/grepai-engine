#!/usr/bin/env bash
set -euo pipefail
# Tests for bin/grepai-ctx. Everything here is driven through a mocked `grepai`
# so no container and no embedding backend are needed; the properties under
# test are the wrapper's ordering, refusal and output contract, not the index.
root=$(cd "$(dirname "$0")/.." && pwd -P)
tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

# The wrapper invokes "$root/grepai", i.e. its sibling. Point that at a mock so
# the same tree can be tested without the real binary on PATH.
mock="$tmp/mockbin"; mkdir -p "$mock"
cat > "$mock/grepai" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
# Record the order of calls, so the test can assert refresh happens BEFORE search.
printf '%s\n' "$1" >> "$CALLS"
case "$1" in
  index)
    [ "${MOCK_INDEX_FAIL:-0}" = 1 ] && { echo 'boom: embedding provider unreachable' >&2; exit 1; }
    # Hang mode: a first index of a large checkout never returns. The wrapper
    # must bound this, because an unbounded refresh is indistinguishable from a
    # broken tool to the caller that eventually kills it.
    [ "${MOCK_INDEX_HANG:-0}" = 1 ] && { sleep 30; exit 0; }
    echo "Index up to date: 3 files checked, 0 reindexed (took 4ms)"
    ;;
  search)
    [ "${MOCK_SEARCH_NO_PROJECT:-0}" = 1 ] && { echo "Error: no grepai project found (run 'grepai init' first)" >&2; exit 1; }
    # Measured upstream behaviour: --json exits 0 while printing an error object.
    [ -n "${MOCK_SEARCH_JSON_ERROR:-}" ] && { printf '%s' "$MOCK_SEARCH_JSON_ERROR"; exit 0; }
    cat "$MOCK_RESULTS"
    ;;
esac
MOCK
chmod +x "$mock/grepai"

# The wrapper resolves the index state before deciding whether a refresh is safe.
# Mock it so these tests stay about the wrapper's contract, and so the
# distinguishing states (unindexed vs busy vs workspace) can be driven directly.
cat > "$mock/grepai-state" <<'MOCKSTATE'
#!/usr/bin/env bash
set -euo pipefail
if [ "${1:-}" = "--project-name" ]; then
  printf '%s\n' "${MOCK_PROJECT_NAME:-}"
  exit 0
fi
case "${MOCK_STATE:-project}" in
  project)   echo project;   exit 0 ;;
  workspace) echo workspace; exit 0 ;;
  busy)      echo busy;      exit 4 ;;
  admitted)  echo admitted;  exit 12 ;;
  missing)   echo missing;   exit 10 ;;
  unknown)   echo unknown;   exit 11 ;;
  unindexed) echo unindexed; exit 3 ;;
  *)         echo unknown;   exit 11 ;;
esac
MOCKSTATE
chmod +x "$mock/grepai-state"

ln -s "$mock/grepai" "$tmp/grepai"
# The wrapper looks for grepai-state beside the grepai binary it resolves, which
# in this tree is the copied wrapper's own directory.
ln -s "$mock/grepai-state" "$tmp/grepai-state"
# The real wrapper resolves its own directory and calls "$root/grepai".
cp "$root/bin/grepai-ctx" "$tmp/grepai-ctx"

results() { cat > "$tmp/results.json"; }
export PATH="$tmp:$PATH" CALLS="$tmp/calls" MOCK_RESULTS="$tmp/results.json"
# Default state for the wrapper-contract tests: an existing project index, so a
# refresh is cheap and runs. The state-specific behaviour is tested separately.
export MOCK_STATE=project

# --- ordering: refresh happens before search -------------------------------
results <<JSON
[{"file_path":"a.py","start_line":1,"end_line":2,"score":0.9}]
JSON
: > "$CALLS"
out=$("$tmp/grepai-ctx" "where is the thing")
[ "$(cat "$CALLS")" = "$(printf 'index\nsearch')" ] || fail "expected index then search, got: $(tr '\n' ' ' < "$CALLS")"
case "$out" in *a.py*) ;; *) fail "did not print the result path: $out" ;; esac

# --- a failed refresh must NOT be followed by a search ---------------------
# This is the property that makes the wrapper worth having: if the refresh
# fails, searching would serve exactly the stale index it exists to prevent.
: > "$CALLS"
if MOCK_INDEX_FAIL=1 "$tmp/grepai-ctx" "anything" 2>"$tmp/err"; then
  fail "exit status 0 after a failed index refresh"
else
  [ "$?" -eq 3 ] || fail "expected exit 3 on refresh failure"
fi
if grep -qx search "$CALLS"; then fail "searched anyway after the index refresh failed"; fi
grep -q 'refusing to search' "$tmp/err" || fail "did not explain why it refused: $(cat "$tmp/err")"

# --- no project / no index: distinguishable from 'no matches' --------------
results <<JSON
[]
JSON
: > "$CALLS"
if MOCK_SEARCH_NO_PROJECT=1 "$tmp/grepai-ctx" "anything" 2>"$tmp/err2"; then
  fail "exit status 0 when the project has no index"
else
  [ "$?" -eq 4 ] || fail "expected exit 4 for a missing index"
fi
grep -q 'has no index' "$tmp/err2" || fail "missing-index message not actionable: $(cat "$tmp/err2")"

# An INDEXED project that genuinely returns nothing is a different state and
# must not be reported as a missing index.
if ! "$tmp/grepai-ctx" "anything" >"$tmp/out3" 2>&1; then
  fail "empty result set from an indexed project should still succeed"
fi
grep -q 'no results' "$tmp/out3" || fail "empty results not reported plainly: $(cat "$tmp/out3")"
grep -q 'has no index' "$tmp/out3" && fail "reported an empty result as a missing index"

# --- an error payload must never read as 'no results' ----------------------
# Measured upstream behaviour: `grepai search --json` exits 0 while printing
# {"error": "..."} to stdout, where the non-json form exits 1 on stderr. A
# caller that only branches on the exit status therefore reports a total
# embedder outage as an empty corpus - the exact failure this wrapper exists to
# prevent. The guard must read the payload, not just the status.
results <<JSON
[]
JSON
: > "$CALLS"
rc=0
MOCK_SEARCH_JSON_ERROR='{"error": "OpenAI returned status 401: invalid_api_key"}' \
  "$tmp/grepai-ctx" "anything" >"$tmp/out5" 2>"$tmp/err5" || rc=$?
[ "$rc" -ne 0 ] || fail "exit 0 when search printed an error payload: $(cat "$tmp/out5")"
[ "$rc" -eq 5 ] || fail "expected exit 5 for a provider error payload, got $rc"
case "$(cat "$tmp/out5")" in *'no results'*) fail "an error payload was reported as an empty corpus: $(cat "$tmp/out5")" ;; esac
grep -q '401' "$tmp/err5" || fail "the provider's message was not surfaced: $(cat "$tmp/err5")"
grep -q 'search failed' "$tmp/err5" || fail "the failure was not named as a search failure: $(cat "$tmp/err5")"

# The live shape that misled us: the tree is ALREADY up to date, so the refresh
# legitimately succeeds ("0 reindexed") and only the search hits the dead
# embedder. An up-to-date index must not turn an outage into an empty result.
: > "$CALLS"
rc=0
MOCK_SEARCH_JSON_ERROR='{"error": "OpenAI returned status 401: invalid_api_key"}' \
  "$tmp/grepai-ctx" "refuse writes" >"$tmp/out6" 2>"$tmp/err6" || rc=$?
[ "$rc" -ne 0 ] || fail "up-to-date tree + dead embedder exited 0: $(cat "$tmp/out6")"
[ "$rc" -eq 5 ] || fail "expected exit 5 with an up-to-date tree and a dead embedder, got $rc"
[ "$(cat "$CALLS")" = "$(printf 'index\nsearch')" ] || fail "expected the refresh to still run first, got: $(tr '\n' ' ' < "$CALLS")"
case "$(cat "$tmp/out6")" in *'no results'*) fail "an up-to-date index masked the outage as 'no results': $(cat "$tmp/out6")" ;; esac

# A well-formed payload that is not a list and carries no error key stays a
# plain empty result - the guard must not turn every unexpected shape into a
# failure.
results <<JSON
{"results": []}
JSON
: > "$CALLS"
if ! "$tmp/grepai-ctx" "anything" >"$tmp/out7" 2>&1; then
  fail "a {\"results\": []} payload should still succeed: $(cat "$tmp/out7")"
fi
grep -q 'no results' "$tmp/out7" || fail "{\"results\": []} not reported as empty: $(cat "$tmp/out7")"

# --- low scores are labelled, not presented as an answer -------------------
# Vector search never returns an empty set, so a weak match and a strong one
# have the same shape. The wrapper must say so.
results <<JSON
[{"file_path":"z.py","start_line":1,"end_line":2,"score":0.31},
 {"file_path":"y.py","start_line":3,"end_line":4,"score":0.30}]
JSON
out=$("$tmp/grepai-ctx" "sourdough bread")
case "$out" in *'NO CONFIDENT MATCH'*) ;; *) fail "weak match not flagged: $out" ;; esac

# And a strong one must NOT be flagged, or the warning means nothing.
results <<JSON
[{"file_path":"s.py","start_line":1,"end_line":2,"score":0.71},
 {"file_path":"t.py","start_line":3,"end_line":4,"score":0.40}]
JSON
out=$("$tmp/grepai-ctx" "real question")
case "$out" in *'NO CONFIDENT MATCH'*) fail "strong match wrongly flagged as weak: $out" ;; esac
case "$out" in *'matched:'*) ;; *) fail "strong match not reported as matched: $out" ;; esac

# --- a close margin is called out, because rank 1 differs from rank 1-3 ---
# NOTE: the wrapper echoes the query in its output, so this assertion must not
# look for a word that appears in the query itself - that matches its own input
# and passes vacuously regardless of the code.
results <<JSON
[{"file_path":"p.py","start_line":1,"end_line":2,"score":0.6000},
 {"file_path":"q.py","start_line":3,"end_line":4,"score":0.5990}]
JSON
out=$("$tmp/grepai-ctx" "top two are close")
case "$out" in *'NOT distinguished'*) ;; *) fail "close margin between the top two not surfaced: $out" ;; esac
# And a wide margin must NOT carry that warning.
results <<JSON
[{"file_path":"p.py","start_line":1,"end_line":2,"score":0.6000},
 {"file_path":"q.py","start_line":3,"end_line":4,"score":0.3000}]
JSON
out=$("$tmp/grepai-ctx" "top two are close")
case "$out" in *'NOT distinguished'*) fail "wide margin wrongly reported as close: $out" ;; *) ;; esac

# --- an unindexed checkout must refuse in seconds, never hang --------------
# Reported 2026-12-09: `grepai-ctx` in a large unindexed checkout produced no
# output for 180 s and was killed (exit 124). The refresh was being run
# unconditionally, so the caller paid for a first index nobody asked for. The
# wrapper must instead explain the cost and exit, and must NOT invoke index.
results <<JSON
[]
JSON
: > "$CALLS"
rc=0
MOCK_STATE=unindexed "$tmp/grepai-ctx" "anything" >"$tmp/out_un" 2>"$tmp/err_un" || rc=$?
[ "$rc" -eq 7 ] || fail "expected exit 7 for an unindexed checkout, got $rc"
if grep -qx index "$CALLS"; then fail "started indexing an unindexed checkout instead of asking"; fi
if grep -qx search "$CALLS"; then fail "searched an unindexed checkout"; fi
grep -q 'has no grepai index' "$tmp/err_un" || fail "unindexed case not explained: $(cat "$tmp/err_un")"
grep -qE 'files +[0-9]+' "$tmp/err_un" || fail "unindexed case did not state the size: $(cat "$tmp/err_un")"

# --- a queued checkout must not be reported as missing ----------------------
# The registry is rewritten at the end of a reconcile pass, so there is a real
# window where a repository has been admitted on request and nothing indicates
# it. Reporting "no index" there invites the caller to ask again, or to build a
# duplicate private index, for work already queued.
: > "$CALLS"
rc=0
MOCK_STATE=admitted "$tmp/grepai-ctx" "anything" >"$tmp/out_ad" 2>"$tmp/err_ad" || rc=$?
[ "$rc" -eq 9 ] || fail "expected exit 9 for an admitted-but-queued checkout, got $rc"
grep -q 'queued for indexing' "$tmp/err_ad" || fail "queued case not named: $(cat "$tmp/err_ad")"
grep -q 'no grepai index' "$tmp/err_ad" && fail "queued checkout reported as never indexed"
if grep -qx index "$CALLS"; then fail "indexed a queued checkout again"; fi

# --- busy is distinct from unindexed: retry, do not rebuild ----------------
: > "$CALLS"
rc=0
MOCK_STATE=busy "$tmp/grepai-ctx" "anything" >"$tmp/out_bz" 2>"$tmp/err_bz" || rc=$?
[ "$rc" -eq 6 ] || fail "expected exit 6 when another writer holds the lock, got $rc"
grep -q 'being indexed' "$tmp/err_bz" || fail "busy case not named: $(cat "$tmp/err_bz")"
if grep -qx index "$CALLS"; then fail "fought a writer that already holds the lock"; fi

# --- an unreadable state must refuse, not fall through to indexing ---------
# This was a real bug: the state probe printed its verdict AND exited non-zero,
# so `|| echo unknown` produced two lines, matched no case branch, and fell
# through to a full index run - the exact failure the check exists to prevent.
: > "$CALLS"
rc=0
MOCK_STATE=unknown "$tmp/grepai-ctx" "anything" >"$tmp/out_uk" 2>"$tmp/err_uk" || rc=$?
[ "$rc" -eq 3 ] || fail "expected exit 3 for an unreadable state, got $rc"
if grep -qx index "$CALLS"; then fail "fell through to indexing after failing to read the state"; fi

# --- a workspace-scoped search must scope to this project ------------------
# An unscoped workspace search answers with sibling projects at the top scores
# (measured: an example-project question returned an unrelated frontend file), which is the
# wrong scope for "where in THIS codebase". The wrapper must pass --project.
cat > "$tmp/scoped" <<'SCOPED'
#!/usr/bin/env bash
printf '%s\n' "$*" >> "$SCOPE_CALLS"
printf '[{"file_path":"code/me/a.py","start_line":1,"end_line":2,"score":0.8}]\n'
SCOPED
chmod +x "$tmp/scoped"
# One-shot docker stub: the workspace path shells out to docker exec grepai.
cat > "$tmp/docker" <<'DOCKER'
#!/usr/bin/env bash
shift 2  # drop "exec <container>"
if [ "${1:-}" = env ]; then shift 2; fi
exec "$SCOPE_BIN" "$@"
DOCKER
chmod +x "$tmp/docker"
: > "$tmp/scope_calls"
rc=0
MOCK_STATE=workspace MOCK_PROJECT_NAME=myproj SCOPE_BIN="$tmp/scoped" SCOPE_CALLS="$tmp/scope_calls" \
  PATH="$tmp:$PATH" "$tmp/grepai-ctx" -n 2 "where" >"$tmp/out_ws" 2>&1 || rc=$?
[ "$rc" -eq 0 ] || fail "workspace search failed unexpectedly ($rc): $(cat "$tmp/out_ws")"
grep -q -- '--project myproj' "$tmp/scope_calls" || fail "workspace search was not scoped to the project: $(cat "$tmp/scope_calls")"
grep -q "project 'myproj'" "$tmp/out_ws" || fail "scope not stated in output: $(cat "$tmp/out_ws")"

# --- a hanging refresh must be bounded, and must not be followed by search --
# Reported 2026-12-09: no output for 180 s, killed at 124. An unbounded refresh
# re-creates exactly that. The bound must fire, the search must not run, and the
# exit code must say which failure it was.
results <<JSON
[{"file_path":"should-not-appear.py","score":0.9}]
JSON
: > "$CALLS"
rc=0
start=$(date +%s)
MOCK_STATE=project MOCK_INDEX_HANG=1 GREPAI_CTX_REFRESH_TIMEOUT=2 \
  "$tmp/grepai-ctx" "anything" >"$tmp/out_to" 2>"$tmp/err_to" || rc=$?
elapsed=$(( $(date +%s) - start ))
[ "$rc" -eq 8 ] || fail "expected exit 8 on refresh timeout, got $rc"
[ "$elapsed" -lt 15 ] || fail "refresh was not bounded: took ${elapsed}s despite a 2s budget"
if grep -qx search "$CALLS"; then fail "searched after the refresh timed out"; fi
grep -q 'exceeded 2s' "$tmp/err_to" || fail "timeout not reported with the budget: $(cat "$tmp/err_to")"
grep -q 'GREPAI_CTX_REFRESH_TIMEOUT' "$tmp/err_to" || fail "timeout message did not say how to raise the budget: $(cat "$tmp/err_to")"

# --- usage errors ----------------------------------------------------------
if "$tmp/grepai-ctx" >/dev/null 2>&1; then fail "no query should be a usage error"; else [ "$?" -eq 2 ] || fail "expected exit 2 for a missing query"; fi

echo 'grepai-ctx tests passed'
