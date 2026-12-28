#!/usr/bin/env python3
"""Reject AI assistant names in git author, committer, or Co-authored-by trailers."""

import re
import subprocess
import sys

AI_PATTERN = re.compile(
    r"\b(?:claude|anthropic|chatgpt|openai|codex|copilot|gemini|antigravity|"
    r"cursor|windsurf|aider|devin|cody)\b|"
    r"noreply@anthropic\.com|noreply@openai\.com|copilot@github\.com",
    re.IGNORECASE,
)
TRAILER_RE = re.compile(
    r"^\s*(?:co-authored-by|assisted-by|generated-by|signed-off-by)\s*:",
    re.IGNORECASE,
)


def git_ok(*args: str) -> bool:
    return (
        subprocess.run(
            ["git", *args],
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
            check=False,
        ).returncode
        == 0
    )


def default_rev_range() -> str:
    if git_ok("rev-parse", "--verify", "--quiet", "origin/master"):
        ahead = subprocess.check_output(
            ["git", "rev-list", "--count", "origin/master..HEAD"], text=True
        ).strip()
        if ahead != "0":
            return "origin/master..HEAD"
    if git_ok("rev-parse", "--verify", "--quiet", "HEAD~1"):
        return "HEAD~1..HEAD"
    return ""


def main() -> int:
    rev_range = sys.argv[1] if len(sys.argv) > 1 else default_rev_range()
    if not rev_range:
        return 0

    raw = subprocess.check_output(
        ["git", "log", "--format=%H%x1f%an%x1f%ae%x1f%cn%x1f%ce%x1f%B%x1e", rev_range],
        text=True,
        errors="replace",
    )
    violations: list[str] = []
    for entry in raw.split("\x1e"):
        entry = entry.strip("\n")
        if not entry:
            continue
        parts = entry.split("\x1f", 5)
        if len(parts) != 6:
            continue
        sha, an, ae, cn, ce, body = parts
        short_sha = sha[:12]
        for label, val in (
            ("author name", an),
            ("author email", ae),
            ("committer name", cn),
            ("committer email", ce),
        ):
            if AI_PATTERN.search(val):
                violations.append(f"{short_sha}: disallowed AI attribution in {label}: {val!r}")
        for line in body.splitlines():
            if TRAILER_RE.match(line) and AI_PATTERN.search(line):
                violations.append(f"{short_sha}: disallowed AI attribution in trailer: {line.strip()!r}")

    if violations:
        for v in violations:
            print(v, file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
