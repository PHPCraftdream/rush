"""Static Go reader scan for non-Go changed files.

Exact rule (documented contract): for a changed non-Go file that has no
embed / testdata / [[non_go_mappings]] evidence and is not inert, the
selector looks up the file's normalized repo-relative path in an index of
genuine repository-content reads performed by tracked Go TEST files.
A genuine read is a static call in a tracked `*_test.go` file to a
recognized file-reading API (os.ReadFile, ioutil.ReadFile) whose single
argument is one literal path, a filepath.Join of literal path components,
or a simple identifier declared directly from either static form. The
identifier must not be reassigned. The literal path is resolved relative to the test package's
directory and normalized; only results that stay inside the repository
(no absolute paths, no escaping `..` beyond the repo root) are indexed.
Each match directly selects the package owning that `_test.go` file itself
(no importer / reverse-dependency closure is applied); whether the change
counts as production ownership from selector evidence is classified
separately.

Deliberately NOT counted (overbroad mechanisms removed):
- String-literal mentions of a path outside a read call (mock data,
  fixtures declared as strings, classifier inputs) never match.
- Comments are stripped before scanning, so comment mentions never match.
- Basename-only matching is gone: a literal equal to the changed file's
  basename without the full repo-relative path is not evidence.
- Calls whose path arguments are non-literal (variables except simple
  static declarations, directory listings, os.TempDir / t.TempDir joins,
  config-driven names) are not mapped — temporary/dynamic components are
  excluded by construction.

Known limits (static analysis, accepted):
- Reads built at runtime via non-literal expressions, loops, or helper
  wrappers around the recognized APIs are missed (never falsified), except
  one deliberately narrow same-file helper rule: a top-level named function
  with exactly one simple named `string` path parameter may contain an exact
  os.ReadFile/ioutil.ReadFile call whose sole argument is filepath.Join of
  literal components followed by filepath.FromSlash(that parameter). Literal
  arguments at direct calls to that function are substituted into the static
  base. The helper may also read the parameter itself (`os.ReadFile(path)`),
  with a literal or static literal filepath.Join at the callsite. Dynamic
  arguments, aliases, multiple path parameters, wrappers with other shapes,
  and non-exact API selectors are missed. String comments or mocks outside
  this recognized read helper are not evidence.
- Only the two recognized APIs count; a genuine read through another
  helper (os.Open + io.ReadAll, custom fs helpers) is not detected.
- Only `*_test.go` files count as reader evidence sources; production
  reads of non-Go files are out of scope for test selection.
- Test-only fixture literals inside a read call that point at scratch or
  generated paths resolve like any repo-relative path; such files should
  be inert- or mapping-classified in ci-policy.toml instead.

Scan scope: ONLY tracked Go test files of the HEAD tree (the same ls-tree
basis gitinput.collect already uses for `base_tree_files`), and file
contents are read from the checked-out working tree at those tracked
paths — consistent with the current plan, which is always computed
against a full checkout of the head commit (ci.yml uses fetch-depth: 0
and checks out the head ref). Untracked or ignored files are never
scanned. Go package testdata ownership is handled independently by the
selector (path-classifier branch) and is not part of this scan.
"""

from __future__ import annotations

import posixpath
import re

_PLACEHOLDER = "\x00{}\x00"
_PLACEHOLDER_RE = re.compile(r"\x00(\d+)\x00")
# One literal arg, or filepath.Join of literal args (trailing comma allowed).
_ARG = r"\x00\d+\x00"
_CALL_RE = re.compile(
    r"(?<![\w.])(?:os\.ReadFile|ioutil\.ReadFile)\s*\(\s*"
    r"(?:"
    + _ARG
    + r"|filepath\s*\.\s*Join\s*\(\s*"
    + _ARG
    + r"(?:\s*,\s*"
    + _ARG
    + r")*\s*,?\s*\)"
    + r")\s*\)"
)
# Deliberately narrow: a whole-line simple declaration initialized directly
# from a literal or a filepath.Join made only of literals. This is not general
# Go data-flow; reassigned identifiers are rejected below.
_STATIC_EXPR = (
    r"(?:" + _ARG + r"|filepath\s*\.\s*Join\s*\(\s*"
    + _ARG + r"(?:\s*,\s*" + _ARG + r")*\s*,?\s*\))"
)
_DECL_RE = re.compile(
    r"^[ \t]*(?:var\s+)?([A-Za-z_]\w*)\s*(?::=|=)\s*(" + _STATIC_EXPR
    + r")[ \t]*;?[ \t]*$", re.MULTILINE
)
_IDENTIFIER_ARG_RE = re.compile(
    r"(?<![\w.])(?:os\.ReadFile|ioutil\.ReadFile)\s*\(\s*"
    r"([A-Za-z_]\w*)\s*\)"
)
_ASSIGNMENT_TEMPLATE = r"(?<![\w.]){}\s*(?::=|=(?!=))"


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


def _code_with_placeholders(src: str) -> tuple[str, list[str]]:
    """Comment-stripped code with each string literal (interpreted or raw)
    replaced by a NUL-delimited placeholder indexing into the returned
    decoded-literal list. Rune literals are skipped."""
    code: list[str] = []
    lits: list[str] = []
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
            i += 1
            lits.append(_decode_escapes("".join(body)))
            code.append(_PLACEHOLDER.format(len(lits) - 1))
        elif ch == "`":
            end = src.find("`", i + 1)
            if end == -1:
                lits.append(src[i + 1:])
                i = n
            else:
                lits.append(src[i + 1:end])
                i = end + 1
            code.append(_PLACEHOLDER.format(len(lits) - 1))
        elif ch == "'":
            i += 1
            while i < n and src[i] != "'":
                i += 2 if src[i] == "\\" else 1
            i += 1
            code.append(" ")
        else:
            code.append(ch)
            i += 1
    return "".join(code), lits


def _split_args(text: str) -> list[str]:
    """Split a call's arguments at commas outside nested delimiters."""
    parts: list[str] = []
    start = 0
    stack: list[str] = []
    pairs = {")": "(", "]": "[", "}": "{"}
    for i, ch in enumerate(text):
        if ch in "([{":
            stack.append(ch)
        elif ch in ")]}":
            if stack and stack[-1] == pairs[ch]:
                stack.pop()
        elif ch == "," and not stack:
            parts.append(text[start:i].strip())
            start = i + 1
    tail = text[start:].strip()
    if tail:
        parts.append(tail)
    return parts


def _matching(text: str, start: int, opening: str, closing: str) -> int:
    depth = 0
    for i in range(start, len(text)):
        if text[i] == opening:
            depth += 1
        elif text[i] == closing:
            depth -= 1
            if depth == 0:
                return i
    return -1


def _static_parts(expr: str, lits: list[str]) -> list[str] | None:
    expr = expr.strip()
    match = re.fullmatch(_ARG, expr)
    if match:
        return [lits[int(_PLACEHOLDER_RE.search(expr).group(1))]]
    match = re.fullmatch(r"filepath\s*\.\s*Join\s*\((.*)\)", expr, re.S)
    if not match:
        return None
    args = _split_args(match.group(1))
    if not args or any(not re.fullmatch(_ARG, arg) for arg in args):
        return None
    return [lits[int(_PLACEHOLDER_RE.search(arg).group(1))] for arg in args]


def _helper_reads(code: str, lits: list[str]) -> list[tuple[str, str, int, list[str]]]:
    """Find top-level named helpers with one simple string path parameter."""
    found: list[tuple[str, str, list[str]]] = []
    pattern = re.compile(
        r"\bfunc\s+([A-Za-z_]\w*)\s*\(([^()]*)\)\s*"
        r"(?:[\w.*\[\]]+\s*|\([^()]*\)\s*)?\{"
    )
    for match in pattern.finditer(code):
        depth = 0
        for ch in code[:match.start()]:
            depth += (ch == "{") - (ch == "}")
        if depth != 0:
            continue
        params = _split_args(match.group(2))
        path_params = [
            (index, parameter)
            for index, item in enumerate(params)
            if (parameter := re.fullmatch(r"([A-Za-z_]\w*)\s+string", item))
        ]
        if len(path_params) != 1:
            continue
        path_index, param = path_params[0]
        open_brace = match.end() - 1
        close_brace = _matching(code, open_brace, "{", "}")
        if close_brace < 0:
            continue
        body = code[open_brace + 1:close_brace]
        call_re = re.compile(r"(?<![\w.])(?:os\.ReadFile|ioutil\.ReadFile)\s*\(")
        for read in call_re.finditer(body):
            open_paren = body.find("(", read.start())
            close_paren = _matching(body, open_paren, "(", ")")
            if close_paren < 0:
                continue
            args = _split_args(body[open_paren + 1:close_paren])
            if len(args) != 1:
                continue
            if args[0] == param.group(1):
                found.append((match.group(1), param.group(1), path_index, []))
                break
            join =re.fullmatch(r"filepath\s*\.\s*Join\s*\((.*)\)", args[0], re.S)
            if not join:
                continue
            pieces = _split_args(join.group(1))
            if len(pieces) < 2:
                continue
            fromslash = pieces[-1]
            if not re.fullmatch(
                r"filepath\s*\.\s*FromSlash\s*\(\s*" +
                re.escape(param.group(1)) + r"\s*\)", fromslash
            ):
                continue
            base = _static_parts("filepath.Join(" + ",".join(pieces[:-1]) + ")", lits)
            if base is not None:
                found.append((match.group(1), param.group(1), path_index, base))
                break
    return found


def read_targets(src: str, pkg_dir: str) -> set[str]:
    """Normalized repo-relative paths genuinely read via a recognized
    file-reading API in this Go source, resolved against `pkg_dir` (the
    package's repo-relative directory). Only literal paths and static
    literal filepath.Join arguments count; absolute paths and paths that
    normalize outside the repository are dropped."""
    code, lits = _code_with_placeholders(src)
    # Resolve only simple, whole-line declarations whose initializer is a
    # static literal expression. Require exactly one assignment occurrence,
    # so any reassignment (including a dynamic one) invalidates the variable.
    declarations: dict[str, str] = {}
    for declaration in _DECL_RE.finditer(code):
        name = declaration.group(1)
        declarations[name] = declaration.group(2)
    for name, expression in declarations.items():
        assignments = list(re.finditer(_ASSIGNMENT_TEMPLATE.format(re.escape(name)), code))
        if len(assignments) != 1:
            continue
        # Substitute only a sole-argument recognized read; the matched
        # expression remains subject to the ordinary static-call parser.
        code = _IDENTIFIER_ARG_RE.sub(
            lambda m: m.group(0)[:m.start(1) - m.start()] + expression +
            m.group(0)[m.end(1) - m.start():]
            if m.group(1) == name else m.group(0),
            code,
        )
    # Expand only the recognized same-file helper shape, and only at direct
    # calls with one literal argument.
    for helper, param, path_index, base in _helper_reads(code, lits):
        call_re = re.compile(r"(?<![\w.])" + re.escape(helper) + r"\s*\(")
        expansions: list[tuple[int, int, str]] = []
        for call in call_re.finditer(code):
            opening = code.find("(", call.start())
            closing = _matching(code, opening, "(", ")")
            if closing < 0:
                continue
            args = _split_args(code[opening + 1:closing])
            if path_index >= len(args):
                continue
            value = _static_parts(args[path_index], lits)
            if value is None:
                continue
            if any(index != path_index and not re.fullmatch(r"(?:[A-Za-z_]\w*|\*?[A-Za-z_]\w*)", arg)
                   for index, arg in enumerate(args)):
                continue
            synthetic = [*base, *value]
            placeholders = []
            for component in synthetic:
                lits.append(component)
                placeholders.append(_PLACEHOLDER.format(len(lits) - 1))
            expression = "filepath.Join(" + ",".join(placeholders) + ")"
            expansions.append((call.start(), closing + 1,
                               "os.ReadFile(" + expression + ")"))
        for start, end, replacement in reversed(expansions):
            code = code[:start] + replacement + code[end:]
    targets: set[str] = set()
    for m in _CALL_RE.finditer(code):
        parts = [lits[int(i)] for i in _PLACEHOLDER_RE.findall(m.group(0))]
        if not parts:
            continue
        raw = posixpath.join(*parts) if len(parts) > 1 else parts[0]
        raw = raw.replace("\\", "/")
        if not raw or posixpath.isabs(raw) or (len(raw) > 1 and raw[1] == ":"):
            continue
        rel = posixpath.normpath(posixpath.join(pkg_dir, raw))
        if rel == "." or rel.startswith(".."):
            continue
        targets.add(rel)
    return targets


def reader_index(root: str, go_paths: list[str]) -> dict[str, set[str]]:
    """Map genuinely-read repo-relative path -> set of package DIRS
    (repo-relative, posix-normalized) whose tracked `*_test.go` files at
    HEAD contain a recognized read call for it.

    `root` is the checked-out repository working tree; `go_paths` are the
    tracked HEAD-tree .go paths (see module docstring for the scope rule).
    Non-test files are ignored. Unreadable files are skipped silently —
    the scan is best-effort evidence, and a missed read only reduces
    (never falsifies) selection.
    """
    index: dict[str, set[str]] = {}
    for path in go_paths:
        rel = posixpath.normpath(path.replace("\\", "/"))
        if rel.startswith("vendor/") or "/vendor/" in rel:
            continue
        if not rel.endswith("_test.go"):
            continue
        d = posixpath.dirname(rel)
        try:
            with open(posixpath.join(root, rel), "r", encoding="utf-8",
                      errors="surrogateescape") as fh:
                src = fh.read()
        except OSError:
            continue
        for target in read_targets(src, d):
            index.setdefault(target, set()).add(d)
    return index


def reader_owners(
    index: dict[str, set[str]], path: str
) -> set[str]:
    """Package dirs whose tracked test files genuinely read `path` (exact
    normalized repo-relative path match only — no basename matching)."""
    rel = posixpath.normpath(path.replace("\\", "/"))
    return set(index.get(rel, ()))
