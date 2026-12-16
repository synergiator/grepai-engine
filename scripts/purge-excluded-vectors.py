#!/usr/bin/env python3
"""Delete vectors belonging to directories the indexer no longer indexes.

The pass and the fingerprint share one exclusion list, so nothing new arrives
from an excluded directory. Vectors written before that was true are still in
the collection: they are searchable, and their file paths name files the
indexer will never refresh, so a hit can describe content that has not existed
for days.

Matching is by path PREFIX, not by enumerating files. Enumerating was the first
attempt and it has two defects: it misses vectors whose files have since been
deleted (exactly the stale ones most worth removing), and on a live estate it
only finds what is still on disk. Prefix match asks the collection what it
holds. Measured against a 1.08M-point collection: 0.8s per prefix, against a
60s timeout for the full-text filter Qdrant offers for the same job.

    --dry-run   (default) report what would be deleted, change nothing
    --apply     perform the deletion

Project names come from `grepai workspace show`, not from the directory
basename. Measured on the deploying estate: 38 of 340 registered projects have
a name that differs from the basename of their path (worktree projects are
registered as parent-worktree-child), so a basename guess silently matches
nothing for those. Reading the registry through grepai also avoids needing a
YAML parser: the container image has none.
"""

from __future__ import annotations

import argparse
import json
import os
import re
import subprocess
import sys
import urllib.error
import urllib.request

QDRANT = os.environ.get("QDRANT_ENDPOINT", "http://qdrant:6333")
COLLECTION = os.environ.get("COLLECTION", "workspace_code")
GREPAI = os.environ.get("GREPAI_BIN", "grepai")

# Directories the indexer excludes. The gateway owns this list; the default
# here is a convenience for the common case and the caller can override it
# with --exclude. A second copy of the list is a drift risk, which is the very
# defect that made these vectors stale, so the value is printed before any
# deletion to make the copy visible.
DEFAULT_EXCLUDES = [
    ".beads",
    "node_modules", ".venv", "venv", "__pycache__", ".tox",
    ".terraform", ".gradle", ".cargo", "target", "dist", "vendor", "bin",
]

# "  - name: /path" from `grepai workspace show <ws>`.
PROJECT_LINE = re.compile(r"^\s*-\s+([^\s:]+):\s+(\S.*?)\s*$")


def qdrant(path: str, body: dict | None = None, timeout: int = 120) -> dict:
    url = QDRANT.rstrip("/") + path
    data = None if body is None else json.dumps(body).encode()
    method = "POST" if body is not None else "GET"
    req = urllib.request.Request(url, data=data, method=method)
    if body is not None:
        req.add_header("Content-Type", "application/json")
    with urllib.request.urlopen(req, timeout=timeout) as resp:
        return json.loads(resp.read())


def ids_with_prefix(collection: str, prefix: str) -> list[str]:
    """Every point id whose file_path starts with prefix.

    Paged: a directory can hold more chunks than one scroll returns, and a
    truncated scan would leave vectors behind while reporting success.
    """
    ids: list[str] = []
    offset = None
    while True:
        body: dict = {
            "limit": 512,
            "filter": {"must": [{"key": "file_path", "match": {"prefix": prefix}}]},
            "with_payload": ["file_path"],
            "with_vector": False,
        }
        if offset is not None:
            body["offset"] = offset
        result = qdrant(f"/collections/{collection}/points/scroll", body)["result"]
        ids.extend(p["id"] for p in result.get("points") or [])
        offset = result.get("next_page_offset")
        if not offset:
            return ids


def projects(workspace: str) -> list[tuple[str, str]]:
    """(name, path) pairs as registered, read back through grepai itself."""
    try:
        proc = subprocess.run(
            [GREPAI, "workspace", "show", workspace],
            capture_output=True, text=True, timeout=120,
        )
    except (OSError, subprocess.TimeoutExpired) as exc:
        raise SystemExit(f"cannot run {GREPAI} workspace show {workspace}: {exc}") from exc
    if proc.returncode != 0:
        raise SystemExit(
            f"{GREPAI} workspace show {workspace} failed ({proc.returncode}): "
            f"{proc.stderr.strip() or proc.stdout.strip()}"
        )
    found: list[tuple[str, str]] = []
    in_projects = False
    for line in proc.stdout.splitlines():
        if line.strip().startswith("Projects"):
            in_projects = True
            continue
        if not in_projects:
            continue
        match = PROJECT_LINE.match(line)
        if match:
            found.append((match.group(1), match.group(2)))
    if not found:
        raise SystemExit(
            f"no projects parsed from {GREPAI} workspace show {workspace}; "
            "refusing to report zero work as success"
        )
    return found


def main(argv: list[str]) -> int:
    ap = argparse.ArgumentParser(
        description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--apply", action="store_true", help="delete; without it only report")
    ap.add_argument("--dry-run", action="store_true", help="report only (default)")
    ap.add_argument("--exclude", action="append", default=None,
                    help="directory name to purge (repeatable); defaults to the gateway list")
    ap.add_argument("--collection", default=COLLECTION)
    ap.add_argument("--workspace", default=os.environ.get("INDEXER_WORKSPACE", "code"))
    ap.add_argument("--batch", type=int, default=512, help="ids per delete request")
    args = ap.parse_args(argv)

    excludes = args.exclude or DEFAULT_EXCLUDES
    apply = args.apply and not args.dry_run

    registered = projects(args.workspace)

    print(f"workspace : {args.workspace}")
    print(f"projects  : {len(registered)}")
    print(f"collection: {args.collection}")
    print(f"excluding : {', '.join(excludes)}")
    print(f"mode      : {'APPLY' if apply else 'DRY RUN'}")
    print()

    total = 0
    per_exclude: dict[str, int] = {}
    for name, _path in registered:
        for exclude in excludes:
            prefix = f"{args.workspace}/{name}/{exclude}/"
            try:
                ids = ids_with_prefix(args.collection, prefix)
            except (urllib.error.URLError, TimeoutError, json.JSONDecodeError) as exc:
                print(f"  ! {prefix}: {exc}", file=sys.stderr)
                return 1
            if not ids:
                continue
            total += len(ids)
            per_exclude[exclude] = per_exclude.get(exclude, 0) + len(ids)
            print(f"  {len(ids):5} points  {prefix}")
            if apply:
                for start in range(0, len(ids), args.batch):
                    chunk = ids[start:start + args.batch]
                    try:
                        qdrant(
                            f"/collections/{args.collection}/points/delete?wait=true",
                            {"points": chunk},
                        )
                    except (urllib.error.URLError, TimeoutError, json.JSONDecodeError) as exc:
                        print(f"  ! delete failed for {prefix}: {exc}", file=sys.stderr)
                        return 1

    print()
    for exclude, count in sorted(per_exclude.items(), key=lambda kv: -kv[1]):
        print(f"  {count:5} points  in {exclude}/")
    print(f"total points {'deleted' if apply else 'to delete'}: {total}")
    if not apply:
        print("\nNothing was changed. Re-run with --apply to delete.")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
