#!/usr/bin/env bash
set -euo pipefail
# Tests for scripts/purge-excluded-vectors.py.
#
# The script deletes vectors by prefix against a live collection, so the
# properties worth pinning are the ones that decide WHAT it deletes:
#   - the prefix comes from the registered project NAME, not the directory
#     basename. Measured on the deploying estate, 38 of 340 projects have a
#     name that differs from their path basename, so a basename guess matches
#     nothing for those and the purge silently skips them;
#   - paging is honoured: a directory with more chunks than one scroll returns
#     would otherwise be half-purged while the script reported success;
#   - a dry run deletes nothing, and --apply deletes exactly the ids found;
#   - an unreadable project list is fatal rather than a reported zero.
#
# Qdrant is mocked over HTTP rather than stubbed in-process, so the script's
# real request shapes are exercised.
root=$(cd "$(dirname "$0")/.." && pwd -P)
script="$root/scripts/purge-excluded-vectors.py"
tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

[ -f "$script" ] || fail "missing $script"

port=$(python3 - <<'PY'
import socket
s = socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1]); s.close()
PY
)

# Mock Qdrant. Serves paged scroll and delete, and records every request.
cat > "$tmp/mock-qdrant.py" <<'PY'
import json, sys
from http.server import BaseHTTPRequestHandler, HTTPServer

LOG, PORT = sys.argv[1], int(sys.argv[2])
STORE = {
    "code/proj-x/.beads/": ["id-a", "id-b"],
    "code/proj-x/vendor/": ["id-c"],
    "code/other/.beads/": ["id-d"],
    # Decoy: proj-x's path basename. A basename guess lands here and deletes
    # vectors that belong to no project the caller asked about.
    "code/different-basename/.beads/": ["id-decoy"],
}

class H(BaseHTTPRequestHandler):
    def log_message(self, *a):
        pass

    def _json(self, code, body):
        raw = json.dumps(body).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def do_POST(self):
        n = int(self.headers.get("Content-Length") or 0)
        body = json.loads(self.rfile.read(n) or b"{}")
        # Query strings (e.g. ?wait=true) are part of the path here; the script
        # asks for a synchronous delete, which real Qdrant honours.
        path = self.path.split("?", 1)[0]
        with open(LOG, "a") as fh:
            fh.write(json.dumps({"path": self.path, "body": body}) + "\n")

        if path.endswith("/points/scroll"):
            must = (body.get("filter") or {}).get("must") or []
            prefix = ((must[0] or {}).get("match") or {}).get("prefix", "\0")
            ids = STORE.get(prefix, [])
            offset = body.get("offset")
            # One id per page with a cursor, so aggregation across pages is
            # what produces the full count.
            start = int(offset.split("-")[1]) if offset else 0
            page = ids[start:start + 1]
            nxt = f"cursor-{start + 1}" if len(ids) > start + 1 else None
            self._json(200, {"result": {"points": [{"id": i} for i in page],
                                        "next_page_offset": nxt}, "status": "ok"})
            return
        if path.endswith("/points/delete"):
            self._json(200, {"result": {"status": "completed"}, "status": "ok"})
            return
        self._json(404, {"status": {"error": "unexpected path " + path}})

HTTPServer(("127.0.0.1", PORT), H).serve_forever()
PY

# Mock grepai. The project names deliberately differ from their basenames, which
# is the estate condition that a basename guess would get wrong.
mkdir -p "$tmp/mockbin"
cat > "$tmp/mockbin/grepai" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
[ "${1:-}" = workspace ] && [ "${2:-}" = show ] || { echo "unexpected args $*" >&2; exit 2; }
[ "${MOCK_GREPAI_FAIL:-0}" = 1 ] && { echo 'no workspace found' >&2; exit 1; }
cat <<'OUT'
Workspace: code

Store:
  Backend: qdrant

Projects (2):
  - proj-x: /elsewhere/different-basename
  - other: /somewhere/other
OUT
MOCK
chmod 0755 "$tmp/mockbin/grepai"

requests="$tmp/requests.jsonl"; : > "$requests"
python3 "$tmp/mock-qdrant.py" "$requests" "$port" & mock=$!
trap 'kill '"$mock"' 2>/dev/null || true; rm -rf "$tmp"' EXIT
for _ in $(seq 1 50); do
  python3 -c "import socket,sys;s=socket.socket();sys.exit(0 if s.connect_ex(('127.0.0.1',$port))==0 else 1)" 2>/dev/null && break
  sleep 0.1
done

run_purge() {
  PATH="$tmp/mockbin:$PATH" QDRANT_ENDPOINT="http://127.0.0.1:$port" \
  COLLECTION=ws INDEXER_WORKSPACE=code python3 "$script" "$@" 2>&1
}

# --- dry run: aggregates both pages, deletes nothing ----------------------
out=$(run_purge --exclude .beads) || fail "dry run exited non-zero: $out"
# id-a + id-b are two pages of one prefix: a non-paging scan would report 2.
echo "$out" | grep -q "total points to delete: 3" \
  || fail "dry run did not report the 3 .beads points across both pages: $out"
echo "$out" | grep -qi "DRY RUN" || fail "dry run did not say it was a dry run: $out"
grep -q "/points/delete" "$requests" && fail "a dry run issued a delete"

# --- the prefix came from the registered NAME, not the basename -----------
grep -q 'code/proj-x/.beads/' "$requests" \
  || fail "prefix not taken from the registered project name (basename was guessed)"
grep -q 'code/different-basename/' "$requests" \
  && fail "the basename of the project's path was used as the prefix: it selected another project's vectors"

# --- apply: deletes exactly the ids the scroll returned -------------------
: > "$requests"
out=$(run_purge --exclude .beads --apply) || fail "apply exited non-zero: $out"
echo "$out" | grep -q "total points deleted: 3" || fail "apply did not report 3 deleted: $out"

deleted=$(python3 - "$requests" <<'PY'
import json, sys
ids = []
for line in open(sys.argv[1]):
    rec = json.loads(line)
    if rec["path"].split("?", 1)[0].endswith("/points/delete"):
        ids.extend(rec["body"].get("points") or [])
print(" ".join(sorted(set(ids))))
PY
)
[ "$deleted" = "id-a id-b id-d" ] \
  || fail "deleted the wrong ids (expected id-a id-b id-d, got: ${deleted:-none})"

# --- an unreachable collection is fatal, not a silent zero ---------------
out=$(QDRANT_ENDPOINT="http://127.0.0.1:1" PATH="$tmp/mockbin:$PATH" \
      COLLECTION=ws INDEXER_WORKSPACE=code python3 "$script" --exclude .beads 2>&1) \
  && rc=0 || rc=$?
[ "${rc:-0}" -ne 0 ] || fail "an unreachable collection was reported as success"

# --- an unreadable project list is fatal --------------------------------
out=$(MOCK_GREPAI_FAIL=1 PATH="$tmp/mockbin:$PATH" QDRANT_ENDPOINT="http://127.0.0.1:$port" \
      COLLECTION=ws INDEXER_WORKSPACE=code python3 "$script" --exclude .beads 2>&1) \
  && rc=0 || rc=$?
[ "${rc:-0}" -ne 0 ] || fail "a failed project listing was reported as zero work"
echo "$out" | grep -q "failed" || fail "the failure was not named: $out"

echo "purge-excluded-vectors tests passed"
