#!/usr/bin/env python3
"""Check that commit messages and source comments read like ordinary work.

Scans every commit message reachable from any ref (`git log --all`) and the
comments in services/, libs/ and infra/ on every branch tip for the words in
evaluation/banned_terms.json. Exits non-zero and lists each hit if any are
found.

    python3 sim/lint_history.py
"""

from __future__ import annotations

import json
import re
import sys

from common import REPO_ROOT, git

TERMS_FILE = REPO_ROOT / "evaluation" / "banned_terms.json"
SOURCE_ROOTS = ("services", "libs", "infra")
COMMENT_STYLES = {
    ".go": (r"//(.*)$", r"/\*(.*?)\*/"),
    ".sql": (r"--(.*)$",),
    ".py": (r"#(.*)$",),
    ".sh": (r"#(.*)$",),
    ".yml": (r"#(.*)$",),
    ".yaml": (r"#(.*)$",),
    ".tmpl": (r"#(.*)$",),
    ".alloy": (r"//(.*)$",),
    "Dockerfile": (r"#(.*)$",),
}


def term_pattern(terms: list[str]) -> re.Pattern:
    alternatives = [re.escape(t).replace(r"\ ", r"\s+") + r"(?:e?s)?" for t in terms]
    return re.compile(r"\b(" + "|".join(alternatives) + r")\b", re.IGNORECASE)


def comment_text(path: str, source: str) -> list[tuple[int, str]]:
    name = path.rsplit("/", 1)[-1]
    styles = COMMENT_STYLES.get(name) or COMMENT_STYLES.get("." + name.rsplit(".", 1)[-1], ())
    found = []
    for style in styles:
        flags = re.MULTILINE | (re.DOTALL if style.startswith(r"/\*") else 0)
        for m in re.finditer(style, source, flags):
            line = source.count("\n", 0, m.start()) + 1
            found.append((line, m.group(1)))
    return found


def check_commits(pattern: re.Pattern) -> list[str]:
    hits = []
    log = git("log", "--all", "--format=%H%x00%B%x01")
    for entry in filter(None, (e.strip() for e in log.split("\x01"))):
        sha, _, message = entry.partition("\x00")
        for m in pattern.finditer(message):
            hits.append(f"commit {sha[:10]}: {m.group(0)!r} in message {message.splitlines()[0]!r}")
    return hits


def check_sources(pattern: re.Pattern) -> list[str]:
    hits = []
    refs = git("for-each-ref", "--format=%(refname:short)", "refs/heads").split()
    seen_blobs: set[str] = set()
    for ref in refs:
        listing = git("ls-tree", "-r", ref, "--", *SOURCE_ROOTS)
        for row in listing.splitlines():
            meta, path = row.split("\t", 1)
            blob = meta.split()[2]
            if blob in seen_blobs:
                continue
            seen_blobs.add(blob)
            for line, text in comment_text(path, git("cat-file", "-p", blob)):
                for m in pattern.finditer(text):
                    hits.append(f"{ref}:{path}:{line}: {m.group(0)!r}")
    return hits


def main() -> int:
    terms = json.loads(TERMS_FILE.read_text())["terms"]
    pattern = term_pattern(terms)
    hits = check_commits(pattern) + check_sources(pattern)
    for hit in hits:
        print(hit)
    if hits:
        print(f"\n{len(hits)} banned term(s) found", file=sys.stderr)
        return 1
    print("history and comments are clean")
    return 0


if __name__ == "__main__":
    sys.exit(main())
