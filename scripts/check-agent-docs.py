#!/usr/bin/env python3
# Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
# Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains
# certain rights in this software.
"""Check the agent files (skills/ and AGENTS.md) for what no other hook checks.

1. Each article that the skill names, and each link from the skill to the
   published documentation, has a page in doc/content/. An installed skill
   cannot read this repository, so it names the published pages, and a
   renamed page breaks the name with no error.
2. The root AGENTS.md and each AGENTS.md below it stay, together, under the
   size at which an agent stops reading instruction files.
3. The Claude Code plugin (.claude-plugin/marketplace.json) lists each skill
   directory, and no directory that is not a skill.

Usage: scripts/check-agent-docs.py  (from any directory; takes no arguments)
"""

import json
import pathlib
import re
import subprocess
import sys

ROOT = pathlib.Path(__file__).resolve().parent.parent
DOCS_URL = "https://sandia-minimega.github.io/minimega/"
DOCS_DIR = ROOT / "doc" / "content"
# The build writes the command reference pages and the llms.txt files, so the
# checkout has no source file for them.
GENERATED = ("reference/minimega", "reference/minirouter", "llms.txt", "llms-full.txt")
# Codex reads at most 32 KiB of AGENTS.md files, from the root to the working
# directory (its project_doc_max_bytes default), and drops the rest.
AGENTS_MAX_BYTES = 32 * 1024

# A URL ends at an HTML tag, but can have the literal placeholder <name>.
URL_RE = re.compile(re.escape(DOCS_URL) + r"(?:<name>|[^\s)<>\]\"'`])*")
NAME_RE = re.compile(r"`([^`]+)`")
# A part of a table row: a code span or an escaped character, which can be a
# pipe in the cell, or one other character.
CELL_TOKEN_RE = re.compile(r"`[^`]*`|\\.|.")


def docs_page(path):
    """Return the docs source file of a published path, or None."""
    path = path.strip("/")
    if not path:
        candidates = [DOCS_DIR / "index.md"]
    else:
        candidates = [DOCS_DIR / f"{path}.md", DOCS_DIR / path / "index.md"]
    return next((c for c in candidates if c.is_file()), None)


def table_cells(row):
    """Return the cells of a table row, with the empty ones."""
    tokens = CELL_TOKEN_RE.findall(row.strip())
    cells = [""]
    for token in tokens:
        if token == "|":
            cells.append("")
        else:
            cells[-1] += token
    if tokens[:1] == ["|"]:
        cells.pop(0)
    if tokens[-1:] == ["|"]:
        cells.pop()
    return [cell.strip() for cell in cells]


def article_names(text):
    """Return the names in the Article column of each table of a skill file.

    A name is a code span, such as `usage`. A link in that column, such as one
    to a reference file of the skill, is not an article name.
    """
    names = []
    column = None
    for line in text.splitlines():
        if not line.lstrip().startswith("|"):
            column = None
            continue
        cells = table_cells(line)
        headers = [cell.lower() for cell in cells]
        if "article" in headers or "articles" in headers:
            column = headers.index("article" if "article" in headers else "articles")
        elif column is not None and column < len(cells):
            names += NAME_RE.findall(re.sub(r"\[[^\]]*\]\([^)]*\)", "", cells[column]))
    return names


def check_skill_links():
    problems = []
    for source in sorted((ROOT / "skills").rglob("*.md")):
        text = source.read_text(encoding="utf-8")
        name = source.relative_to(ROOT)
        articles = article_names(text)
        if source.name == "SKILL.md" and not articles:
            problems.append(
                f"{name}: no table with an Article column names an article"
            )
        for article in sorted(set(articles)):
            if docs_page(f"articles/{article}") is None:
                problems.append(
                    f"{name}: article `{article}`: "
                    f"doc/content/articles/{article}.md does not exist"
                )
        for url in sorted(set(URL_RE.findall(text))):
            url = url.rstrip(".,;:!*_")
            path = re.split(r"[?#]", url[len(DOCS_URL):])[0].strip("/")
            # The Markdown copy of a page, such as articles/vlans/index.md.
            if path == "index.md" or path.endswith("/index.md"):
                path = path[: -len("index.md")].strip("/")
            if "<name>" in url or path in GENERATED:  # a pattern, or a built page
                continue
            if docs_page(path) is None:
                problems.append(f"{name}: {url}: doc/content/ has no page for this URL")
    return problems


def check_agents_size():
    # The tracked files and the new ones, without the ignored ones.
    command = ["git", "ls-files", "-z", "--cached", "--others", "--exclude-standard"]
    listed = subprocess.run(
        [*command, "--", "AGENTS.md", "*/AGENTS.md"],
        cwd=ROOT,
        check=True,
        capture_output=True,
        text=True,
    ).stdout.split("\0")
    sizes = {
        pathlib.PurePosixPath(name): (ROOT / name).stat().st_size
        for name in listed
        if name and (ROOT / name).is_file()  # git still lists a deleted file
    }
    problems = []
    for name in sorted(sizes):
        # An agent that works in the directory of this file reads it and each
        # AGENTS.md above it.
        chain = [
            other
            for other in sizes
            if other.parent == name.parent or other.parent in name.parent.parents
        ]
        total = sum(sizes[other] for other in chain)
        if total > AGENTS_MAX_BYTES:
            files = ", ".join(str(other) for other in sorted(chain))
            problems.append(
                f"{name}: {total} bytes with the AGENTS.md files above it "
                f"({files}), over the {AGENTS_MAX_BYTES} bytes that an agent reads"
            )
    return problems


def check_plugin_skills():
    manifest = ROOT / ".claude-plugin" / "marketplace.json"
    name = manifest.relative_to(ROOT)
    try:
        plugins = json.loads(manifest.read_text(encoding="utf-8"))["plugins"]
        # A skill path is relative to the `source` directory of its plugin.
        listed = {
            pathlib.PurePosixPath(plugin.get("source", ".")) / skill
            for plugin in plugins
            for skill in plugin.get("skills", [])
        }
    except (OSError, ValueError, LookupError, TypeError, AttributeError) as error:
        return [f"{name}: cannot read the `skills` list of each plugin: {error!r}"]
    found = {
        pathlib.PurePosixPath("skills") / path.parent.name
        for path in (ROOT / "skills").glob("*/SKILL.md")
    }
    problems = [
        f"{name}: the skill {skill} is not in a `skills` list"
        for skill in sorted(found - listed)
    ]
    problems += [
        f"{name}: {skill} is in a `skills` list, and has no SKILL.md"
        for skill in sorted(listed - found)
    ]
    return problems


def main():
    problems = check_skill_links() + check_agents_size() + check_plugin_skills()
    for problem in problems:
        print(problem, file=sys.stderr)
    return 1 if problems else 0


if __name__ == "__main__":
    sys.exit(main())
