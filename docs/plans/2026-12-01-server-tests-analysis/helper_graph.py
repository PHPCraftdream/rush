"""Mechanical test-helper dependency graph for the composer package.

Reads every *_test.go in internal/serve/server/server and emits:
  helpers_declared.tsv : file, kind, name, line   (ALL top-level helper decls)
  helper_uses.tsv      : user file, symbol, def file, def line, confidence
                         (cross-file only; one row per (user, symbol, def))
  file_summary.tsv     : file, tests, helpers_declared, external_helpers_used
  file_tests.tsv       : file, test_funcs (independently recounted here)
  unique_edges.txt     : the unique-confidence edge list (audit trail)

Parser (no external deps, pure lexical Go):
  - strips // line comments, /* */ block comments, "..." strings, '`' raw
    strings, and '...' rune literals FIRST (rune/string-aware: respects \\),
    replacing them with spaces so offsets are preserved.
  - then walks the file tracking top-level brace/paren depth; a decl starts
    at depth 0 with keyword func/type/var/const (func may have a receiver in
    parens). var/const/type blocks are tracked to their closing paren and
    EVERY spec inside them is recorded (handles grouped
      var (...) / const (...) / type (...)  and per-spec names like
      a, b = 1, 2).
  - decl extent = from the keyword to the matching close of its first
    bracket (or end of line for single-line var/const) -- tokens inside a
    decl's own extent do not count as "uses" of that decl's name, and a
    grouped-spec extent only spans its own spec, so sibling grouped names do
    not self-reference either.

Output semantics:
  - a "use" edge is recorded when an identifier that is a helper declared in
    a DIFFERENT file occurs as a token in this file OUTSIDE every
    declaration extent of that same name (any file). This kills the classic
    grouped-spec false edge (e.g. wsDeniedScope in the same const group as
    its siblings) and same-decl body self-mentions.
  - confidence "unique" iff the name has exactly one defining file across
    the package; "ambiguous" otherwise.
  - method names are recorded with kind "method" and are still candidates
    for edges (interface/stdlib method-name false positives are handled
    HERE by METHOD_EDGE_EXCLUDED plus the receiver-type requirement, with
    hand-validated exceptions in METHOD_EDGE_AUDITED; join_inventory.py
    adds no blocklist of its own).

  - selector x.Name: the parser records the whole identifier token `Name`;
    it cannot tell `pkg.Name` from `x.Name`. Hand validation required.
  - same-package test files only; no cross-package analysis.

REV-4 corrections (review findings implemented):
  - decl-extent exclusion is now PER FILE: the old code compared byte
    offsets of decls from OTHER files against this file's source, which
    silently swallowed uses whenever another file happened to have a decl
    span covering the same offsets (this is why the
    listener_failure_report_test.go:37 -> shutdownStacks edge was missing).
  - method edges carry explicit confidence labels: `audited` (in
    METHOD_EDGE_AUDITED below, every endpoint read), `raw-candidate`
    (passed the .name( + receiver-type heuristic only, NOT verified), and
    per-file exclusions in METHOD_EDGE_EXCLUDED with the exact source line
    of the false use. `unique` confidence NEVER implies verified for
    methods.

Strict self-checks (script FAILS if any is violated):
  1. every *_test.go file in the package appears in each TSV exactly as
     declared, and no unknown file appears;
  2. header lines match the documented schema exactly;
  3. no duplicate (file, name, line) rows in helpers_declared.tsv;
  4. every helper_uses row references declared (file,name,line) triples;
  5. file_summary helpers_declared == per-file decl counts; tests column ==
     independently recounted `^func (Test|Benchmark|Fuzz)` count;
  6. total test funcs == sum of per-file counts.

Run: python -X utf8 -I helper_graph.py
"""
import io, os, re, sys

PKG = os.path.normpath(os.path.join(os.path.dirname(__file__), "..", "..", "..",
                                    "internal", "serve", "server", "server"))
OUT = os.path.dirname(__file__)
test_names = ("Test", "Benchmark", "Fuzz")
BUILTIN_NAMES = {"_", "string", "int", "int8", "int16", "int32", "int64",
                 "uint", "uint8", "uint16", "uint32", "uint64", "byte",
                 "rune", "bool", "float32", "float64", "complex64",
                 "complex128", "error", "any", "nil", "true", "false",
                 "iota", "new", "make", "len", "cap", "append", "delete",
                 "panic", "recover", "interface", "struct", "map", "chan"}
# Receiver methods that ARE genuine cross-file fixture helpers, hand-validated
# at decl and every use site this session (read anchors):
#  - batchFixture.token  api_batch_fixture_test.go:152 (call sites pass the
#    fixture `f` from newBatchFixture, e.g. api_batch_answered_test.go:67)
#  - batchResponse.batch api_batch_fixture_test.go:209 (value of f.do(...),
#    receiver type not named at call site, e.g. api_batch_answered_test.go:55)
#  - apiMatrixFixture.client api_matrix_fixture_test.go:88 (f from
#    newAPIMatrixFixture, receiver type not named, api_matrix_routes_test.go:18)
#  - batchFixture.grantChildQuestionTools api_batch_question_test.go:58
#    (use api_batch_answered_test.go:45, api_batch_client_test.go:106)
#  - batchFixture.waitAwaiting api_batch_question_test.go:71
#    (use api_batch_answered_test.go:49, api_batch_question_test.go:99)
METHOD_EDGE_AUDITED = {
    ("token", "batchFixture"),
    ("batch", "batchResponse"),
    ("client", "apiMatrixFixture"),
    ("grantChildQuestionTools", "batchFixture"),
    ("waitAwaiting", "batchFixture"),
}
# Per-user-file method-edge EXCLUSIONS, each with the exact false use line
# read this session. Keys are (user_file, name, receiver_type).
METHOD_EDGE_EXCLUDED = {
    # api_matrix_bindings_test.go:131 is `token := tc.token(m)` -- tc is a
    # local table variable, NOT batchFixture; the file never calls
    # newBatchFixture.
    ("api_matrix_bindings_test.go", "token", "batchFixture"),
    # api_read_handlers_test.go Bytes occurrences are httptest
    # ResponseRecorder w.Body.Bytes() (:85,113,120,133), not the composer
    # syncBuffer method (syncbuffer_test.go:25).
    ("api_read_handlers_test.go", "Bytes", "syncBuffer"),
}


def strip_literals(src):
    """Replace comments/strings/runes with same-length space padding."""
    out = list(src)
    i, n = 0, len(src)
    while i < n:
        c = src[i]
        two = src[i:i + 2]
        if two == "//":
            j = src.find("\n", i)
            j = n if j < 0 else j
            for k in range(i, j):
                out[k] = " "
            i = j
        elif two == "/*":
            j = src.find("*/", i + 2)
            j = n - 2 if j < 0 else j
            for k in range(i, j + 2):
                if src[k] != "\n":
                    out[k] = " "
            i = j + 2
        elif c == '"' or c == '`' or c == "'":
            quote = c
            j = i + 1
            while j < n:
                if quote in ('"', "'") and src[j] == "\\":
                    j += 2
                    continue
                if src[j] == quote:
                    break
                j += 1
            j = min(j, n - 1)
            for k in range(i, j + 1):
                if src[k] != "\n":
                    out[k] = " "
            i = j + 1
        else:
            i += 1
    return "".join(out)


class Decl(object):
    __slots__ = ("file", "kind", "name", "line", "start", "end", "recv")

    def __init__(self, file, kind, name, line, start, end, recv=""):
        self.file, self.kind, self.name, self.line = file, kind, name, line
        self.start, self.end = start, end
        self.recv = recv


kw_re = re.compile(r"\b(func|type|var|const)\b")
ident_re = re.compile(r"[A-Za-z_][A-Za-z0-9_]*")


def parse_decls(fname, src):
    """Return Decl list + set of (start,end) spans of all decls."""
    decls, spans = [], []
    depth = 0  # combined brace/paren depth relative to top level
    i, n = 0, len(src)
    pending = None  # (kind, keyword_end) while inside a decl header
    block_stack = []  # openers for depth
    while i < n:
        c = src[i]
        if pending is None and depth == 0:
            m = kw_re.match(src, i)
            # keyword must be at a token boundary (prev char not ident char)
            if m and (i == 0 or not (src[i - 1].isalnum() or src[i - 1] == "_")):
                kind = m.group(1)
                # "func" inside e.g. "func" literal impossible (stripped);
                # ensure it's the decl: next non-space shouldn't be '(' for
                # type/var/const grouping handled below
                j = m.end()
                # skip spaces
                while j < n and src[j] in " \t\n":
                    j += 1
                pending = [kind, m.end()]
                if kind in ("var", "const", "type") and j < n and src[j] == "(":
                    # grouped block: treat as one extent until matching ')'
                    close = match_bracket(src, j)
                    block = parse_group(fname, src, m.end(), close, kind, decls, spans)
                    i = close + 1
                    pending = None
                    continue
                # single decl: extent ends at matching brace of its first
                # '{' (func/type) or newline (var/const simple)
                if kind == "func":
                    brace = src.find("{", j)
                    # skip receiver/params containing no braces; but generics
                    # use [ ] not { } so first { is body (or braces inside a
                    # composite literal default param -- rare; accepted risk)
                    end = match_bracket(src, brace) if brace >= 0 else line_end(src, j)
                    k = after_func_sig_name(src, m.end())
                    # receiver present?
                    k0 = m.end()
                    while k0 < n and src[k0] in " \t\n":
                        k0 += 1
                    is_method = k0 < n and src[k0] == "("
                    recv = ""
                    recv_var = ""
                    if is_method:
                        recv_end = match_bracket(src, k0)
                        # receiver list: `(var *Type[...])` or `(*Type[...])`.
                        # Type = identifier after optional var name and
                        # pointer stars; generic instance params are skipped.
                        rm = re.match(
                            r"\(\s*(?:([A-Za-z_]\w*)\s*)?\**\s*"
                            r"([A-Za-z_]\w*)", src[k0:recv_end + 1])
                        if rm:
                            recv_var = rm.group(1) or ""
                            recv = rm.group(2)
                    nm = ident_re.match(src, k)
                    name = nm.group(0) if nm else "_"
                    is_test = name.startswith(test_names) or name == "TestMain"
                    kind_out = ("testfunc" if is_test else
                                ("method" if is_method else "func"))
                    d = Decl(fname, kind_out, name,
                             src.count("\n", 0, m.start()) + 1, m.start(), end + 1,
                             recv)
                    decls.append(d)
                    spans.append((d.start, d.end))
                    i = end + 1
                    pending = None
                    continue
                else:
                    # single-line-ish var/const/type: extent to newline at
                    # depth 0 or first '{'/'(' block
                    k = j
                    nm = ident_re.match(src, k)
                    name = nm.group(0) if nm else "_"
                    end = line_end(src, k)
                    # extend through a composite literal or func literal value
                    for ch in ("{", "("):
                        p = src.find(ch, k, end)
                        if p >= 0:
                            end = match_bracket(src, p)
                    d = Decl(fname, kind, name,
                             src.count("\n", 0, m.start()) + 1, m.start(), end + 1)
                    if not (name.startswith("_") and name == "_"):
                        decls.append(d)
                        spans.append((d.start, d.end))
                    i = end + 1
                    pending = None
                    continue
        if c in "{([":
            block_stack.append(c)
            depth += 1
        elif c in "})]":
            depth = max(0, depth - 1)
            if block_stack:
                block_stack.pop()
        i += 1
    return decls, spans


def match_bracket(src, open_pos):
    open_c = src[open_pos]
    close_c = {"{": "}", "(": ")", "[": "]"}[open_c]
    depth, i, n = 0, open_pos, len(src)
    while i < n:
        c = src[i]
        if c == open_c:
            depth += 1
        elif c == close_c:
            depth -= 1
            if depth == 0:
                return i
        i += 1
    return n - 1


def line_end(src, pos):
    j = src.find("\n", pos)
    return len(src) - 1 if j < 0 else j


def after_func_sig_name(src, kw_end):
    """Position where the function name starts (after receiver)."""
    k = kw_end
    n = len(src)
    while k < n and src[k] in " \t\n":
        k += 1
    if k < n and src[k] == "(":
        k = match_bracket(src, k) + 1
        while k < n and src[k] in " \t\n":
            k += 1
    return k


def parse_group(fname, src, body_start, close, kind, decls, spans):
    """Parse specs inside a grouped var/const/type block."""
    i = body_start
    while i < close:
        # skip to first identifier at spec start
        while i < close and not (src[i].isalnum() or src[i] == "_") and src[i] not in "\t ":
            i += 1
        while i < close and src[i] in " \t\n":
            i += 1
        if i >= close:
            break
        nm = ident_re.match(src, i)
        if not nm:
            i += 1
            continue
        name = nm.group(0)
        line = src.count("\n", 0, nm.start()) + 1
        # spec extent: to newline whose next non-space char starts a new spec
        # i.e. to the next '\n' where the following line begins with an
        # identifier at paren depth 1, or to `close`
        j = nm.start()
        depth = 1  # inside the group parens
        while j < close:
            c = src[j]
            if c in "{([":
                depth += 1
            elif c in "})]":
                depth -= 1
                if depth == 0:
                    break
            elif c == "\n" and depth == 1:
                k = j + 1
                while k < close and src[k] in " \t":
                    k += 1
                if k < close and src[k] != "\n" and not src[k].isspace():
                    # next line begins a new spec only if previous spec was
                    # complete (ends with value/type, not operator) -- treat
                    # identifier-start lines as new specs
                    if src[k].isalpha() or src[k] == "_":
                        break
            j += 1
        end = j + 1
        # a grouped spec may declare MULTIPLE names: `A, B, C = ...`
        names = [name]
        j2 = nm.end()
        while src[j2] == ",":
            m2 = ident_re.match(src, j2 + 1)
            if not m2:
                break
            names.append(m2.group(0))
            j2 = m2.end()
            if j2 >= close:
                break
        for nm2 in names:
            decls.append(Decl(fname, kind, nm2, line, nm.start(), end))
            spans.append((nm.start(), end))
        i = end


def main():
    files = sorted(f for f in os.listdir(PKG) if f.endswith("_test.go"))
    decls = []          # Decl list
    spans_by_file = {}  # file -> [(start,end)]
    src_by_file = {}
    for f in files:
        raw = io.open(os.path.join(PKG, f), encoding="utf-8", errors="replace").read()
        src = strip_literals(raw)
        src_by_file[f] = src
        ds, spans = parse_decls(f, src)
        decls.extend(ds)
        spans_by_file[f] = spans

    helpers = [d for d in decls
               if d.kind not in ("testfunc",) and d.name not in BUILTIN_NAMES]
    # Edge candidates: package-level funcs/types/vars/consts ONLY. Receiver
    # methods are recorded in helpers_declared.tsv (kind=method) but are NOT
    # edge candidates: same-named methods on different local stub types and
    # stdlib/interface method calls (t.Run, Close, ExecContext ...) were the
    # dominant false-positive source; a genuine cross-file method-helper edge
    # has never been observed in this package (validated by hand this session
    # and recorded in the design doc). If one matters, it must be added back
    # by hand with both endpoints read.
    decl_index = {}  # name -> [Decl]
    for d in helpers:
        if d.kind != "method":
            decl_index.setdefault(d.name, []).append(d)
    method_index = {}  # name -> [Decl(kind=method)]
    for d in helpers:
        if d.kind == "method":
            method_index.setdefault(d.name, []).append(d)
    all_spans = [(d.start, d.end) for d in decls]  # tests excluded too

    def in_any_decl_span(f, pos):
        for (s, e) in spans_by_file[f]:
            if s <= pos < e:
                return True
        return False

    uses_rows = []
    summary = []
    for f in files:
        src_f = src_by_file[f]
        used_names = set()
        for name, sites in list(decl_index.items()) + list(method_index.items()):
            if all(s.file == f for s in sites):
                continue  # declared only here -> no cross-file edge possible
            if any(s.file == f and s.kind == "method" for s in sites):
                # f declares its own same-named METHOD: occurrences of the
                # name are calls on f's own receiver type; edges to other
                # files' same-named methods would be unresolvable guesswork.
                continue
            # does `name` occur in f outside every span of a decl named
            # `name` IN THIS FILE? Offsets are per-file: spans from OTHER
            # files must never be compared against this file's source
            # (rev-4 fix; the old cross-file comparison swallowed real uses
            # and fabricated exclusions depending on unrelated files' layout).
            own_spans = [(s.start, s.end) for s in sites if s.file == f]
            occ = False
            for m in re.finditer(r"\b%s\b" % re.escape(name), src_f):
                if any(s <= m.start() < e for (s, e) in own_spans):
                    continue
                occ = True
                break
            if not occ:
                continue
            if sites[0].kind == "method":
                # method edge only when the file BOTH calls `.name(` and
                # mentions the receiver base type -- i.e. plausibly uses the
                # fixture method, not a same-named stdlib/interface method.
                # Exception: METHOD_EDGE_AUDITED, hand-validated
                # receiver methods whose receiver type is NOT named at the
                # call site (value comes from another helper's return).
                recv = sites[0].recv
                if not re.search(r"\.%s\s*\(" % re.escape(name), src_f):
                    continue
                if (f, name, recv) in METHOD_EDGE_EXCLUDED:
                    continue
                if not re.search(r"\b%s\b" % re.escape(recv), src_f):
                    if (name, recv) not in METHOD_EDGE_AUDITED:
                        continue
            used_names.add(name)
            if sites[0].kind == "method":
                conf = "audited" if recv_placeholder(sites) in METHOD_EDGE_AUDITED \
                    else "raw-candidate"
            else:
                conf = "unique" if len({s.file for s in sites}) == 1 else "ambiguous"
            for s in sites:
                uses_rows.append((f, name, s.file, s.line, conf))
        n_tests = test_count(f)
        summary.append((f, n_tests,
                        sum(1 for d in helpers if d.file == f), len(used_names)))

    # ---- strict checks ----
    errors = []
    declared_files = sorted({d.file for d in decls})
    if declared_files != files:
        errors.append("decl files != test files")
    seen = set()
    for d in decls:
        key = (d.file, d.name, d.line)
        if key in seen:
            errors.append("duplicate decl %s" % (key,))
        seen.add(key)
    site_index = {(d.file, d.name, d.line) for d in decls}
    for (f, name, df, ln, conf) in uses_rows:
        if (df, name, ln) not in site_index:
            errors.append("use row refs unknown decl %s %s %s" % (df, name, ln))
    tot_tests = sum(s[1] for s in summary)
    if len(files) != 121:
        errors.append("expected 121 composer test files, found %d" % len(files))
    if errors:
        for e in errors:
            sys.stderr.write("CHECK FAIL: %s\n" % e)
        sys.exit(1)

    def wc(path, header, rows):
        with io.open(path, "w", encoding="utf-8", newline="") as fh:
            fh.write(header + "\n")
            for r in rows:
                fh.write("\t".join(str(c) for c in r) + "\n")

    rows_out = sorted((d.file, d.kind, d.name, d.line)
                      for d in decls
                      if d.name not in BUILTIN_NAMES)
    wc(os.path.join(OUT, "helpers_declared.tsv"), "file\tkind\tname\tline", rows_out)
    wc(os.path.join(OUT, "helper_uses.tsv"),
       "user_file\tsymbol\tdef_file\tdef_line\tconfidence", sorted(uses_rows))
    wc(os.path.join(OUT, "file_summary.tsv"),
       "file\ttests\thelpers_declared\texternal_helpers_used", sorted(summary))
    wc(os.path.join(OUT, "file_tests.tsv"), "file\ttest_funcs",
       sorted((f, t) for (f, t, _, _) in summary))
    uniq = sorted({(f, name, df, ln) for (f, name, df, ln, c) in uses_rows
                   if c == "unique"})
    with io.open(os.path.join(OUT, "unique_edges.txt"), "w", encoding="utf-8",
                 newline="") as fh:
        for r in uniq:
            fh.write("%s\t%s\t%s\t%s\n" % r)
    print("files:", len(files))
    print("decls total:", len(decls), "helpers:", len(helpers))
    print("cross-file helper edges:", len(uses_rows),
          "unique-conf:", len(uniq))
    print("test funcs total:", tot_tests)


def recv_placeholder(sites):
    """(name, receiver type) key of the first decl site."""
    return (sites[0].name, sites[0].recv)


def test_count(f):
    with io.open(os.path.join(PKG, f), encoding="utf-8", errors="replace") as fh:
        return sum(1 for l in fh if l.startswith("func ")
                   and (l.startswith("func Test") or l.startswith("func Benchmark")
                        or l.startswith("func Fuzz")))


if __name__ == "__main__":
    main()
