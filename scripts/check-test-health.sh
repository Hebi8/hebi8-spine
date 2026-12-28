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
MAX_PROD_FILE_LINES = 1200
MAX_EXTERNAL_OPEN_WRITER = 1
MAX_EXTERNAL_EXPORT_SNAPSHOT = 3
MAX_REAP_SLEEPS = 2

PROD_EXTS = (".go", ".ts", ".tsx", ".mjs", ".js")
WEB_EXTS = (".ts", ".tsx", ".mjs", ".js")
LEGACY_PROD_FILE_CEILINGS = {
    "internal/compile/stage1.go": 2320,
    "pkg/opening/opening.go": 1750,
    "internal/store/store.go": 1600,
    "desktop/internal/stack/manager.go": 1520,
    "pkg/spine/reader.go": 1250,
}

TICKET_FUNC_RE = re.compile(r"^Test(?:B\d+|Issue\d+|Bug\d+|PR\d+)(?:[A-Z_]|$)")
OPEN_WRITER_RE = re.compile(r"\bstore\.OpenWriter\s*\(")
EXPORT_SNAPSHOT_RE = re.compile(r"\.ExportSnapshot\s*\(")
UNIX_LISTEN_RE = re.compile(r'\bnet\.Listen\s*\(\s*"unix"')
SLEEP_RE = re.compile(r"\btime\.Sleep\s*\(")
PARALLEL_RE = re.compile(r"\.Parallel\s*\(")
ENV_OR_CHDIR_RE = re.compile(r"\.(?:Setenv|Chdir)\s*\(|\bos\.(?:Setenv|Unsetenv|Chdir)\s*\(")
READ_FILE_RE = re.compile(r"\breadFile(?:Sync)?\s*\(")
WEB_SRC_PATH_RE = re.compile(
    r"(?:desktop/web/src(?:/|[\"'`])"
    r"|\.\./src(?:/|[\"'`])"
    r"|[\"'`](?:\./)?src/"
    r"|(?:[(,]\s*|:\s*|=>\s*|return\s+|=\s*)[\"'`]src[\"'`](?:\s*[,);\]\n]))"
)
JS_IMPORT_FROM_RE = re.compile(r"(?ms)^\s*import\b[^;]*?\bfrom\s+['\"][^'\"]+['\"]\s*;?")


def git_paths(*args):
    out = subprocess.check_output(["git", *args, "-z"])
    return {os.fsdecode(p) for p in out.split(b"\0") if p}


def git_staged_blob(rel):
    try:
        raw = subprocess.check_output(["git", "show", ":" + rel], stderr=subprocess.DEVNULL)
    except subprocess.CalledProcessError:
        return None
    if b"\0" in raw:
        return None
    return raw.decode("utf-8", errors="replace")


def file_versions(rel, staged_set):
    versions = []
    path = Path(rel)
    wt = None
    if path.is_file() and not path.is_symlink():
        raw_bytes = path.read_bytes()
        if b"\0" not in raw_bytes:
            wt = raw_bytes.decode("utf-8", errors="replace")
            versions.append(("worktree", wt))
    if rel in staged_set and not path.is_symlink():
        idx = git_staged_blob(rel)
        if idx is not None and idx != wt:
            versions.append(("index", idx))
    return versions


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


def scrub_js_comments(text):
    """Replace JS/TS comments with spaces while keeping string literals intact."""
    out = []
    i = 0
    n = len(text)
    in_line = in_block = in_sq = in_dq = in_tpl = False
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
        if in_sq:
            if ch == "\\":
                out.append(text[i : i + 2])
                i += 2
                continue
            if ch == "'":
                in_sq = False
            out.append(ch)
            i += 1
            continue
        if in_dq:
            if ch == "\\":
                out.append(text[i : i + 2])
                i += 2
                continue
            if ch == '"':
                in_dq = False
            out.append(ch)
            i += 1
            continue
        if in_tpl:
            if ch == "\\":
                out.append(text[i : i + 2])
                i += 2
                continue
            if ch == "`":
                in_tpl = False
            out.append(ch)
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
        if ch == "'":
            in_sq = True
        elif ch == '"':
            in_dq = True
        elif ch == "`":
            in_tpl = True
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


def is_test_source(rel):
    return (
        rel.endswith("_test.go")
        or rel.startswith("desktop/web/tests/")
        or rel.endswith(".test.ts")
        or rel.endswith(".test.tsx")
        or rel.endswith(".test.js")
        or rel.endswith(".test.mjs")
    )


def fmt_loc(rel, source, lineno=None):
    suffix = f" ({source})" if source != "worktree" else ""
    if lineno is not None:
        return f"{rel}:{lineno}{suffix}"
    return f"{rel}{suffix}"


tracked = git_paths("ls-files")
staged = git_paths("diff", "--cached", "--name-only", "--diff-filter=ACMRT")
all_files = sorted(
    p for p in (tracked | staged)
    if (Path(p).is_file() and not Path(p).is_symlink()) or p in staged
)
test_files = [p for p in all_files if p.endswith("_test.go")]
web_test_files = [p for p in all_files if p.startswith("desktop/web/tests/") and p.endswith(WEB_EXTS)]
prod_files = [
    p
    for p in all_files
    if p.endswith(PROD_EXTS)
    and not is_test_source(p)
    and not p.startswith("desktop/webui/dist/")
    and "/node_modules/" not in f"/{p}"
]

errors = []
ext_open_writer = 0
ext_export_snapshot = 0

for rel in test_files:
    file_ow = 0
    file_es = 0
    for source, raw in file_versions(rel, staged):
        raw_lines = raw.splitlines()
        if len(raw_lines) > MAX_FILE_LINES:
            errors.append(f"{fmt_loc(rel, source)}: {len(raw_lines)} lines exceeds {MAX_FILE_LINES}-line test file ceiling")

        no_comments_lines = scrub_go(raw, keep_strings=True).splitlines()
        for lineno, line in enumerate(no_comments_lines, 1):
            if UNIX_LISTEN_RE.search(line):
                errors.append(f"{fmt_loc(rel, source, lineno)}: raw net.Listen(\"unix\", ...) is forbidden in tests; use spinetest.ListenUnixHTTP")

        code_only = scrub_go(raw, keep_strings=False)
        code_lines = code_only.splitlines()

        sleeps = [i + 1 for i, l in enumerate(code_lines) if SLEEP_RE.search(l)]
        if rel == "internal/syncer/reap_test.go":
            if len(sleeps) > MAX_REAP_SLEEPS:
                errors.append(f"{fmt_loc(rel, source)}: {len(sleeps)} time.Sleep calls exceeds allowlist ceiling {MAX_REAP_SLEEPS}")
        elif sleeps:
            for ln in sleeps:
                errors.append(f"{fmt_loc(rel, source, ln)}: time.Sleep is forbidden in tests; inject deterministic clock or barriers")

        if not rel.startswith("internal/store/"):
            file_ow = max(file_ow, len(OPEN_WRITER_RE.findall(code_only)))
            file_es = max(file_es, len(EXPORT_SNAPSHOT_RE.findall(code_only)))

        for name, start_ln, end_ln, body in top_level_test_funcs(code_lines):
            span = end_ln - start_ln + 1
            if span > MAX_FUNC_LINES:
                errors.append(f"{fmt_loc(rel, source, start_ln)}: {name} is {span} lines (ceiling {MAX_FUNC_LINES}); split or use table-driven helpers")
            if TICKET_FUNC_RE.match(name):
                errors.append(f"{fmt_loc(rel, source, start_ln)}: {name} uses ticket/bug ID naming; name tests after architectural invariants")
            if PARALLEL_RE.search(body) and ENV_OR_CHDIR_RE.search(body):
                errors.append(f"{fmt_loc(rel, source, start_ln)}: {name} mixes t.Parallel() with Setenv/Chdir mutation")
    ext_open_writer += file_ow
    ext_export_snapshot += file_es

for rel in web_test_files:
    for source, raw in file_versions(rel, staged):
        raw_lines = raw.splitlines()
        if len(raw_lines) > MAX_FILE_LINES:
            errors.append(f"{fmt_loc(rel, source)}: {len(raw_lines)} lines exceeds {MAX_FILE_LINES}-line test file ceiling")
        body = JS_IMPORT_FROM_RE.sub("", scrub_js_comments(raw))
        if READ_FILE_RE.search(body) and WEB_SRC_PATH_RE.search(body):
            errors.append(
                f"{fmt_loc(rel, source)}: readFileSync/readFile scan of desktop/web/src/ is forbidden in web tests (anti-cement); test exported behavior instead"
            )

for rel in prod_files:
    ceiling = LEGACY_PROD_FILE_CEILINGS.get(rel, MAX_PROD_FILE_LINES)
    for source, raw in file_versions(rel, staged):
        raw_lines = raw.splitlines()
        if len(raw_lines) > ceiling:
            if rel in LEGACY_PROD_FILE_CEILINGS:
                errors.append(
                    f"{fmt_loc(rel, source)}: {len(raw_lines)} lines exceeds legacy ratchet ceiling {ceiling}; split instead of growing monoliths"
                )
            else:
                errors.append(
                    f"{fmt_loc(rel, source)}: {len(raw_lines)} lines exceeds {MAX_PROD_FILE_LINES}-line production file ceiling"
                )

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