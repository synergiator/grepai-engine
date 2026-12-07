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
ln -s "$mock/grepai" "$tmp/grepai"
# The real wrapper resolves its own directory and calls "$root/grepai".
cp "$root/bin/grepai-ctx" "$tmp/grepai-ctx"

results() { cat > "$tmp/results.json"; }
export PATH="$tmp:$PATH" CALLS="$tmp/calls" MOCK_RESULTS="$tmp/results.json"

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

# --- usage errors ----------------------------------------------------------
if "$tmp/grepai-ctx" >/dev/null 2>&1; then fail "no query should be a usage error"; else [ "$?" -eq 2 ] || fail "expected exit 2 for a missing query"; fi

echo 'grepai-ctx tests passed'
