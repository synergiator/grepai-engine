#!/usr/bin/env bash
set -euo pipefail
# Tests for the ranked-queue CLI surface: `grepai-ws queue`, `grepai-ws priority`,
# and the position/offer behaviour `grepai-ctx` gains on its "queued" path.
#
# Everything is driven through a mocked `docker`, because the indexer's status
# server binds loopback INSIDE the container and is deliberately unpublished. The
# properties under test are the wrappers' argument handling, output shape and
# exit codes - not the indexer.
root=$(cd "$(dirname "$0")/.." && pwd -P)
tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

mock="$tmp/mockbin"; mkdir -p "$mock"

# A docker mock that answers the three endpoints the queue commands use, and
# fails like docker does when the container is not running.
cat > "$mock/docker" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >> "${CAPTURE:-/dev/null}"
case "${MOCK_DOWN:-0}" in
  1) echo "Error: No such container: grepai-engine" >&2; exit 1 ;;
esac
url="${*: -1}"
case "$url" in
  */status*)
    printf '%s' '{"workspace":"code","projects":315,"queue_depth":3,"indexing":true,"current":"/proj/x","position":2}' ;;
  */queue)
    # Order matters and must NOT be alphabetical: head is /proj/zulu, not
    # /proj/alpha. A sorted list would put alpha first, which is the bug.
    # This checkout is third in line, so the ctx wrapper must report a position
    # and offer the jump. pwd is used because grepai-ctx looks itself up by the
    # directory it is run from.
    printf '%s' '{"depth":3,"current":"/proj/x","items":[
      {"position":1,"path":"/proj/zulu","reason":"priority","attempts":0},
      {"position":2,"path":"/proj/mike","reason":"discover","attempts":1},
      {"position":3,"path":"'"$PWD"'","reason":"discover","attempts":0}]}' ;;
  */priority*)
    printf '%s' '{"priority":"/proj/b","action":"queued","position":1}' ;;
  *)
    echo "unexpected url: $url" >&2; exit 1 ;;
esac
MOCK
chmod +x "$mock/docker"
export PATH="$mock:$PATH" CAPTURE="$tmp/args"

ws="$root/bin/grepai-ws"

# --- queue: rows in order, position/reason/attempts visible -------------------
out="$("$ws" queue)" || fail "grepai-ws queue exited non-zero"
grep -q "/proj/zulu" <<<"$out" || fail "queue did not list the head repository: $out"
# The ORDER is the product here. A list that is sorted or reversed is useless.
first=$(printf '%s\n' "$out" | grep -E '^ *[0-9]+  /' | head -1 | awk '{print $2}')
[ "$first" = "/proj/zulu" ] || fail "queue order is wrong; first row is $first, want /proj/zulu"
grep -q "depth" <<<"$out" || fail "queue did not report the depth: $out"

# --- queue --all: no truncation, and the order still holds -------------------
out_all="$("$ws" queue --all)" || fail "queue --all exited non-zero"
first_all=$(printf '%s\n' "$out_all" | grep -E '^ *[0-9]+  /' | head -1 | awk '{print $2}')
[ "$first_all" = "/proj/zulu" ] || fail "queue --all is out of order; first row is $first_all, want /proj/zulu"
# Three rows must be present, and the last is this checkout (see the mock).
count=$(printf '%s\n' "$out_all" | grep -cE '^ *[0-9]+  /')
[ "$count" = 3 ] || fail "queue --all listed $count rows, want 3: $out_all"

# --- priority: posts path= and reports the resulting position ----------------
out="$("$ws" priority /proj/mike)" || fail "grepai-ws priority exited non-zero"
grep -q "POST" "$tmp/args" || fail "priority did not POST: $(tail -3 "$tmp/args")"
grep -q "path=/proj/mike" "$tmp/args" || fail "priority did not send path=: $(tail -3 "$tmp/args")"
grep -q "position 1" <<<"$out" || fail "priority did not report the new position: $out"

# --- priority with no argument is a usage error, not a silent no-op ---------
if "$ws" priority 2>/dev/null; then fail "priority with no PATH succeeded"; fi

# --- unreachable indexer exits 3 on every queue command ---------------------
for cmd in "queue" "priority /proj/mike"; do
  # `set -e` would abort the script at the failing call before `rc=$?` ran,
  # which is how this check first reported "exited 0" against a wrapper that was
  # in fact exiting 3. Capture explicitly, in an if, so the status survives.
  rc=0
  # shellcheck disable=SC2086
  MOCK_DOWN=1 "$ws" $cmd >/dev/null 2>"$tmp/err" || rc=$?
  [ "$rc" = 3 ] || fail "'$cmd' exited $rc while the indexer was down, want 3"
  grep -q "not reachable" "$tmp/err" || fail "'$cmd' did not explain the unreachable indexer: $(cat "$tmp/err")"
done

# --- grepai-ctx must never block on a non-TTY (agents call it) --------------
# The offer is only offered when a human is present. With stdin closed the
# command must proceed without reading, or an agent hangs forever.
ctx="$root/bin/grepai-ctx"
# The ctx wrapper needs a resolvable index state; stub grepai-state beside it.
cat > "$root/bin/grepai-state.teststub" <<'STUB'
#!/usr/bin/env bash
echo "${MOCK_STATE:-admitted}"
STUB
chmod +x "$root/bin/grepai-state.teststub"
# Point the wrapper at the stub without touching the real binary: run a copy of
# the wrapper whose sibling state binary is the stub.
cp "$ctx" "$tmp/ctx-copy"
cp "$root/bin/grepai-state.teststub" "$tmp/grepai-state"
cp "$root/bin/grepai" "$tmp/grepai" 2>/dev/null || true
out="$(MOCK_STATE=admitted timeout 5 "$tmp/ctx-copy" some question < /dev/null 2>&1)" \
  || rc=$?
rc=${rc:-0}
rm -f "$root/bin/grepai-state.teststub"
[ "$rc" = 9 ] || fail "grepai-ctx on a queued checkout exited $rc, want 9"
grep -q "position" <<<"$out" || fail "grepai-ctx did not report the queue position: $out"

echo 'queue.sh: all checks passed'
