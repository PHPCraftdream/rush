"""Static Go reader scan for non-Go changed files.

Exact rule (documented contract): for a changed non-Go file that has no
embed / testdata / [[non_go_mappings]] evidence and is not inert, the
selector compares the file's normalized repo-relative path AND its basename
against the decoded string-literal VALUES of every tracked Go source and
test file in the repository (comments and non-string tokens are ignored).
Each exact literal match selects the package that owns the Go file
containing the literal as a production change (owner + reverse-dependency
closure). A file with no matched literal, no mapping, and no other evidence
selects NO Go package and does NOT force full mode.

Known limits (accepted, documented in .github/scripts/README.md):
- Paths that are composed at runtime (filepath.Join of components, loops
  over directory listings, config-driven names) are missed, because only
  whole decoded literal values are compared.
- Data living outside Go string literals (JSON/YAML fixtures, embedded
  catalogs, scripts) is invisible to this scan.
- The basename comparison is conservative: any Go literal equal to the
  changed file's basename selects the literal's package even when the code
  actually references a different file of the same name (overmatch, safe
  direction — extra tests, never fewer).

Scan scope: ONLY tracked Go files of the HEAD tree (the same ls-tree basis
gitinput.collect already uses for `base_tree_files`), and file contents are
read from the checked-out working tree at those tracked paths — consistent
with the current plan, which is always computed against a full checkout of
the head commit (ci.yml uses fetch-depth: 0 and checks out the head ref).
Untracked or ignored files are never scanned.
"""

from __future__ import annotations

import posixpath


def _decode_escapes(body: str) -> str:
    """Decode Go interpreted-string escape sequences after the quotes are
    stripped. Unknown/invalid escapes are left verbatim (conservative)."""
    out: list[str] = []
    i = 0
    simple = {
        "a": "\a", "b": "\b", "f": "\f", "n": "\n", "r": "\r",
        "t": "\t", "v": "\v", "\\": "\\", "'": "'", '"': '"',
    }
    while i < len(body):
        ch = body[i]
        if ch != "\\":
            out.append(ch)
            i += 1
            continue
        if i + 1 >= len(body):
            out.append(ch)
            break
        nxt = body[i + 1]
        if nxt in simple:
            out.append(simple[nxt])
            i += 2
        elif nxt == "x" and i + 3 < len(body):
            try:
                out.append(chr(int(body[i + 2:i + 4], 16)))
                i += 4
            except ValueError:
                out.append(ch)
                i += 1
        elif nxt == "u" and i + 5 < len(body):
            try:
                out.append(chr(int(body[i + 2:i + 6], 16)))
                i += 6
            except ValueError:
                out.append(ch)
                i += 1
        elif nxt == "U" and i + 9 < len(body):
            try:
                out.append(chr(int(body[i + 2:i + 10], 16)))
                i += 10
            except ValueError:
                out.append(ch)
                i += 1
        elif nxt.isdigit():
            j = i + 1
            while j < len(body) and j < i + 4 and body[j].isdigit():
                j += 1
            try:
                out.append(chr(int(body[i + 1:j], 8)))
                i = j
            except ValueError:
                out.append(ch)
                i += 1
        else:
            out.append(ch)
            i += 1
    return "".join(out)


def string_literals(src: str) -> list[str]:
    """All decoded string-literal values in one Go source file, with
    comments, rune literals, and non-string tokens ignored."""
    values: list[str] = []
    i = 0
    n = len(src)
    while i < n:
        ch = src[i]
        if ch == "/" and i + 1 < n and src[i + 1] == "/":
            while i < n and src[i] != "\n":
                i += 1
        elif ch == "/" and i + 1 < n and src[i + 1] == "*":
            end = src.find("*/", i + 2)
            i = n if end == -1 else end + 2
        elif ch == '"':
            body: list[str] = []
            i += 1
            while i < n and src[i] != '"':
                if src[i] == "\\" and i + 1 < n:
                    body.append(src[i])
                    body.append(src[i + 1])
                    i += 2
                else:
                    body.append(src[i])
                    i += 1
            i += 1  # closing quote (or EOF)
            values.append(_decode_escapes("".join(body)))
        elif ch == "`":
            end = src.find("`", i + 1)
            if end == -1:
                values.append(src[i + 1:])
                i = n
            else:
                values.append(src[i + 1:end])
                i = end + 1
        elif ch == "'":
            # rune literal: skip to closing quote honouring escapes
            i += 1
            while i < n and src[i] != "'":
                i += 2 if src[i] == "\\" else 1
            i += 1
        else:
            i += 1
    return values


def reader_index(root: str, go_paths: list[str]) -> dict[str, set[str]]:
    """Map decoded literal value -> set of package DIRS (repo-relative,
    posix-normalized) whose tracked Go files at HEAD contain the literal.

    `root` is the checked-out repository working tree; `go_paths` are the
    tracked HEAD-tree .go paths (see module docstring for the scope rule).
    Unreadable files are skipped silently — the scan is best-effort
    evidence, and a missed literal only reduces (never falsifies) selection.
    """
    index: dict[str, set[str]] = {}
    for path in go_paths:
        rel = posixpath.normpath(path.replace("\\", "/"))
        if rel.startswith("vendor/") or "/vendor/" in rel:
            continue
        d = posixpath.dirname(rel)
        try:
            with open(posixpath.join(root, rel), "r", encoding="utf-8",
                      errors="surrogateescape") as fh:
                src = fh.read()
        except OSError:
            continue
        for value in string_literals(src):
            index.setdefault(value, set()).add(d)
    return index


def reader_owners(
    index: dict[str, set[str]], path: str
) -> set[str]:
    """Package dirs whose Go files literally reference `path` (normalized
    repo-relative path exact match, or basename exact match)."""
    rel = posixpath.normpath(path.replace("\\", "/"))
    hits: set[str] = set(index.get(rel, ()))
    hits.update(index.get(posixpath.basename(rel), ()))
    return hits
