#!/bin/sh
set -eu
cd "$(git rev-parse --show-toplevel)"
exec python3 - <<'PY'
import os
from pathlib import Path
import re
import subprocess
import sys

MAX_FILE_LINES = 850
MAX_FUNC_LINES = 250
MAX_EXTERNAL_OPEN_WRITER = 1
MAX_EXTERNAL_EXPORT_SNAPSHOT = 3
MAX_REAP_SLEEPS = 2

TICKET_FUNC_RE = re.compile(r"^Test(?:B\d+|Issue\d+|Bug\d+|PR\d+)(?:[A-Z_]|$)")
OPEN_WRITER_RE = re.compile(r"\bstore\.OpenWriter\s*\(")
EXPORT_SNAPSHOT_RE = re.compile(r"\.ExportSnapshot\s*\(")
UNIX_LISTEN_RE = re.compile(r'\bnet\.Listen\s*\(\s*"unix"')
SLEEP_RE = re.compile(r"\btime\.Sleep\s*\(")
PARALLEL_RE = re.compile(r"\.Parallel\s*\(")
ENV_OR_CHDIR_RE = re.compile(r"\.(?:Setenv|Chdir)\s*\(|\bos\.(?:Setenv|Unsetenv|Chdir)\s*\(")


def git_paths(*args):
    out = subprocess.check_output(["git", *args, "-z"])
    return {os.fsdecode(p) for p in out.split(b"\0") if p}


def scrub_go(text, keep_strings=False):
    """Replace Go comments (and optionally string/rune literals) with spaces while preserving line numbers."""
    out = []
    i = 0
    n = len(text)
    in_line = in_block = in_raw = in_str = in_char = False
    while i < n:
        ch = text[i]
        nxt = text[i + 1] if i + 1 < n else ""
        if in_line:
            if ch == "\n":
                in_line = False
                out.append("\n")
            else:
                out.append(" ")
            i += 1
            continue
        if in_block:
            if ch == "*" and nxt == "/":
                in_block = False
                out.append("  ")
                i += 2
                continue
            out.append("\n" if ch == "\n" else " ")
            i += 1
            continue
        if in_raw:
            if ch == "`":
                in_raw = False
                out.append("`" if keep_strings else " ")
            else:
                out.append(ch if (keep_strings or ch == "\n") else " ")
            i += 1
            continue
        if in_str:
            if ch == "\\":
                out.append(text[i : i + 2] if keep_strings else "  ")
                i += 2
                continue
            if ch == '"':
                in_str = False
                out.append('"' if keep_strings else " ")
            else:
                out.append(ch if keep_strings else " ")
            i += 1
            continue
        if in_char:
            if ch == "\\":
                out.append("  ")
                i += 2
                continue
            if ch == "'":
                in_char = False
            out.append(" ")
            i += 1
            continue
        if ch == "/" and nxt == "/":
            in_line = True
            out.append("  ")
            i += 2
            continue
        if ch == "/" and nxt == "*":
            in_block = True
            out.append("  ")
            i += 2
            continue
        if ch == "`":
            in_raw = True
            out.append("`" if keep_strings else " ")
            i += 1
            continue
        if ch == '"':
            in_str = True
            out.append('"' if keep_strings else " ")
            i += 1
            continue
        if ch == "'":
            in_char = True
            out.append(" ")
            i += 1
            continue
        out.append(ch)
        i += 1
    return "".join(out)


def top_level_test_funcs(code_only_lines):
    funcs = []
    i = 0
    while i < len(code_only_lines):
        m = re.match(r"^func (Test\w+)\(", code_only_lines[i])
        if not m:
            i += 1
            continue
        name = m.group(1)
        start = i
        depth = 0
        started = False
        j = i
        while j < len(code_only_lines):
            for ch in code_only_lines[j]:
                if ch == "{":
                    depth += 1
                    started = True
                elif ch == "}":
                    depth -= 1
                    if started and depth == 0:
                        funcs.append((name, start + 1, j + 1, "\n".join(code_only_lines[start : j + 1])))
                        i = j
                        j = len(code_only_lines)
                        break
            j += 1
        i += 1
    return funcs


tracked = git_paths("ls-files")
staged = git_paths("diff", "--cached", "--name-only", "--diff-filter=ACMRT")
test_files = sorted(p for p in (tracked | staged) if p.endswith("_test.go") and Path(p).is_file())

errors = []
ext_open_writer = 0
ext_export_snapshot = 0

for rel in test_files:
    raw = Path(rel).read_text(encoding="utf-8", errors="replace")
    raw_lines = raw.splitlines()
    if len(raw_lines) > MAX_FILE_LINES:
        errors.append(f"{rel}: {len(raw_lines)} lines exceeds {MAX_FILE_LINES}-line test file ceiling")

    no_comments_lines = scrub_go(raw, keep_strings=True).splitlines()
    for lineno, line in enumerate(no_comments_lines, 1):
        if UNIX_LISTEN_RE.search(line):
            errors.append(f"{rel}:{lineno}: raw net.Listen(\"unix\", ...) is forbidden in tests; use spinetest.ListenUnixHTTP")

    code_only = scrub_go(raw, keep_strings=False)
    code_lines = code_only.splitlines()

    sleeps = [i + 1 for i, l in enumerate(code_lines) if SLEEP_RE.search(l)]
    if rel == "internal/syncer/reap_test.go":
        if len(sleeps) > MAX_REAP_SLEEPS:
            errors.append(f"{rel}: {len(sleeps)} time.Sleep calls exceeds allowlist ceiling {MAX_REAP_SLEEPS}")
    elif sleeps:
        for ln in sleeps:
            errors.append(f"{rel}:{ln}: time.Sleep is forbidden in tests; inject deterministic clock or barriers")

    if not rel.startswith("internal/store/"):
        ext_open_writer += len(OPEN_WRITER_RE.findall(code_only))
        ext_export_snapshot += len(EXPORT_SNAPSHOT_RE.findall(code_only))

    for name, start_ln, end_ln, body in top_level_test_funcs(code_lines):
        span = end_ln - start_ln + 1
        if span > MAX_FUNC_LINES:
            errors.append(f"{rel}:{start_ln}: {name} is {span} lines (ceiling {MAX_FUNC_LINES}); split or use table-driven helpers")
        if TICKET_FUNC_RE.match(name):
            errors.append(f"{rel}:{start_ln}: {name} uses ticket/bug ID naming; name tests after architectural invariants")
        if PARALLEL_RE.search(body) and ENV_OR_CHDIR_RE.search(body):
            errors.append(f"{rel}:{start_ln}: {name} mixes t.Parallel() with Setenv/Chdir mutation")

if ext_open_writer > MAX_EXTERNAL_OPEN_WRITER:
    errors.append(
        f"ratchet: {ext_open_writer} store.OpenWriter calls outside internal/store/ exceeds ceiling {MAX_EXTERNAL_OPEN_WRITER}; use spinetest.NewEnv"
    )
if ext_export_snapshot > MAX_EXTERNAL_EXPORT_SNAPSHOT:
    errors.append(
        f"ratchet: {ext_export_snapshot} ExportSnapshot calls outside internal/store/ exceeds ceiling {MAX_EXTERNAL_EXPORT_SNAPSHOT}; use spinetest.Env.SeedAndExport"
    )

if errors:
    for e in errors:
        print(e, file=sys.stderr)
    sys.exit(1)
PY
