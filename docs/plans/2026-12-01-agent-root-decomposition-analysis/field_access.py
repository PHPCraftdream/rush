#!/usr/bin/env python3
"""Mechanical field-access analysis for the agent-root coordinator decomposition
(Task #181 / #114). Standard library only; no Go toolchain, no Go parser
packages. Lexical brace matching + regex over repository Go sources.

Scope of what this tool measures (and does NOT):
  * Discovers the root agent package (internal/agent) non-test Go files.
  * Parses `type coordinator struct { ... }` fields lexically.
  * Parses every method with receiver `*coordinator` (and value `coordinator`).
  * Parses EVERY struct type in the package that holds a field of type
    `coordinator` or `*coordinator` (any type name -- `coordinator*Host`,
    `coordinator*Adapter`, and any other wrapper), including grouped field
    declarations (`a, b *coordinator`), and their methods that directly reach
    coordinator state through that handle. Local aliases (`c := h.coordinator`)
    inside a method body are tracked and `alias.field` accesses are attributed
    to the same method.
  * Classifies each `handle.field` occurrence as read or write by simple
    statement-shape heuristics (assignment LHS, ++/--, &-address-of, method
    calls on the field).

Known blind spots (explicitly reported, NOT resolved by this tool):
  - closures / func literals inside methods: their field accesses are counted
    as part of the enclosing method, but statement boundaries inside them are
    heuristically approximated;
  - method values / bound methods (e.g. `c.method` passed as a value) are
    ignored -- only identifier matches against parsed field names count;
  - helper-call indirection: a helper that touches a field on behalf of a
    caller is attributed only to the helper, never to the caller;
  - embedded/promoted access: fields reached through embedded structs of the
    coordinator are not expanded; only the top-level field identifier counts;
  - reflection / unsafe access and field access via generated code: invisible;
  - read/write classification is lexical: compound statements spanning lines,
    tuple assignments, and channel/map semantics are approximated.
Deterministic: sorted outputs, repository-relative paths, no timestamps.
"""

import csv
import io
import os
import re
import sys

# --------------------------------------------------------------------------
# locating the repository
# --------------------------------------------------------------------------

def repo_root():
    d = os.path.dirname(os.path.abspath(__file__))
    while d != os.path.dirname(d):
        if os.path.isdir(os.path.join(d, ".git")) or os.path.isfile(
                os.path.join(d, "go.mod")):
            return d
        d = os.path.dirname(d)
    raise SystemExit("repository root not found")


ROOT = repo_root()
PKG_REL = os.path.join("internal", "agent")
PKG_DIR = os.path.join(ROOT, PKG_REL)
OUT_DIR = os.path.dirname(os.path.abspath(__file__))

# --------------------------------------------------------------------------
# lexical masking (preserve offsets / line numbers)
# --------------------------------------------------------------------------

def mask(text):
    """Replace comments and string/rune literals with spaces of equal length,
    so regex work never matches inside them and line numbering is stable."""
    out = list(text)
    i, n = 0, len(text)
    while i < n:
        c = text[i]
        nxt = text[i + 1] if i + 1 < n else ""
        if c == "/" and nxt == "/":
            j = text.find("\n", i)
            j = n if j < 0 else j
            for k in range(i, j):
                out[k] = " "
            i = j
        elif c == "/" and nxt == "*":
            j = text.find("*/", i + 2)
            j = n if j < 0 else j + 2
            for k in range(i, j):
                if text[k] != "\n":
                    out[k] = " "
            i = j
        elif c in "\"'`":
            quote = c
            j = i + 1
            while j < n:
                if text[j] == "\\" and quote != "`":
                    j += 2
                    continue
                if text[j] == quote or (quote != "`" and text[j] == "\n"):
                    break
                j += 1
            j = min(j + 1, n)
            for k in range(i, j):
                if text[k] != "\n":
                    out[k] = " "
            i = j
        else:
            i += 1
    return "".join(out)


def match_brace(text, open_idx):
    """Index of the brace closing the one at open_idx (masked text)."""
    depth = 0
    for i in range(open_idx, len(text)):
        if text[i] == "{":
            depth += 1
        elif text[i] == "}":
            depth -= 1
            if depth == 0:
                return i
    return -1


def line_of(text, idx):
    return text.count("\n", 0, idx) + 1


# --------------------------------------------------------------------------
# discovery
# --------------------------------------------------------------------------

def source_files():
    files = []
    for name in sorted(os.listdir(PKG_DIR)):
        if name.endswith(".go") and not name.endswith("_test.go"):
            files.append(os.path.join(PKG_REL, name))
    return files


# --------------------------------------------------------------------------
# coordinator struct fields
# --------------------------------------------------------------------------

FIELD_RE = re.compile(r"^\s*([A-Za-z_]\w*(?:\s*,\s*[A-Za-z_]\w*)*)\s+([^\s].*?)\s*$")


def parse_coordinator_fields(masked):
    m = re.search(r"\btype\s+coordinator\s+struct\s*\{", masked)
    if not m:
        raise SystemExit("type coordinator struct not found")
    start = m.end() - 1
    end = match_brace(masked, start)
    if end < 0:
        raise SystemExit("unbalanced coordinator struct braces")
    body = masked[start + 1:end]
    fields = {}  # name -> (type, decl_line)
    decl_line = line_of(masked, start)  # body[0] is the remainder of the `struct {` line itself
    for ln in body.split("\n"):
        fm = FIELD_RE.match(ln)
        if fm:
            names = [s.strip() for s in fm.group(1).split(",")]
            ftype = fm.group(2).strip()
            for name in names:
                fields[name] = (ftype, decl_line)
        decl_line += 1
    return fields


# --------------------------------------------------------------------------
# methods
# --------------------------------------------------------------------------

METHOD_RE = re.compile(
    r"\bfunc\s*\(\s*(\w+)\s+\*?(\w+)\s*\)\s*(\w+)\s*\(")

STRUCT_TYPE_RE = re.compile(r"\b([A-Za-z_]\w*)\s+struct\s*\{")
WRAPPER_FIELD_RE = re.compile(
    r"^\s*([A-Za-z_]\w*(?:\s*,\s*[A-Za-z_]\w*)*)\s+(\*?coordinator)\s*$")


def parse_wrapper_handles(masked):
    """Every struct type in the package with a field of type `coordinator` or
    `*coordinator` (grouped declarations expanded). Returns type -> handle name.
    The `coordinator` type itself is excluded (it is not a wrapper)."""
    wrappers = {}
    for m in STRUCT_TYPE_RE.finditer(masked):
        tname = m.group(1)
        if tname == "coordinator":
            continue
        start = m.end() - 1
        end = match_brace(masked, start)
        if end < 0:
            continue
        body = masked[start + 1:end]
        for ln in body.split("\n"):
            fm = WRAPPER_FIELD_RE.match(ln)
            if fm:
                for name in [s.strip() for s in fm.group(1).split(",")]:
                    wrappers[tname] = name
    return wrappers


def parse_methods(masked):
    """All func declarations with a receiver, regardless of receiver type.
    Returns list of dicts: recv_name, recv_type, name, start_line, body span."""
    methods = []
    for m in METHOD_RE.finditer(masked):
        # require it to be a declaration (line start-ish) not an interface entry
        line_start = masked.rfind("\n", 0, m.start()) + 1
        if masked[line_start:m.start()].strip() != "":
            continue
        open_paren = masked.find("(", m.end() - 1)
        close_paren = match_paren(masked, m.end() - 1)
        if close_paren < 0:
            continue
        brace = masked.find("{", close_paren)
        if brace < 0:
            continue
        end = match_brace(masked, brace)
        if end < 0:
            continue
        methods.append({
            "recv_name": m.group(1),
            "recv_type": m.group(2),
            "name": m.group(3),
            "start_line": line_of(masked, m.start()),
            "body_start": brace + 1,
            "body_end": end,
            "body_start_line": line_of(masked, brace) + 1,
        })
    return methods


def match_paren(text, open_idx):
    depth = 0
    for i in range(open_idx, len(text)):
        if text[i] == "(":
            depth += 1
        elif text[i] == ")":
            depth -= 1
            if depth == 0:
                return i
    return -1


# --------------------------------------------------------------------------
# access classification
# --------------------------------------------------------------------------

WRITE_LINE_RE = re.compile(
    r"(?:^|[^\w.])(?:[A-Za-z_]\w*)\.(\w+)(?:\s*\[[^\]]*\])*\s*(?:=[^=]|\+=|-=|\*=|/=|%=|\+\+|--)\b")
ADDR_LINE_RE = re.compile(r"&\s*[A-Za-z_]\w*\.(\w+)\b")


def classify_lines(body, handles, fields):
    """For each line of the method body, classify each coordinator-field
    occurrence via any known handle (`h.coordinator` or a local alias such as
    `c := h.coordinator`) as read or write. Heuristic, see docstring."""
    handles = [h for h in handles if h]
    accesses = []  # (line_no, field, kind)
    for delta, ln in enumerate(body.split("\n")):
        line_no = None  # filled by caller offset
        seen = set()
        for handle in handles:
            for fm in re.finditer(r"\b%s\.(\w+)\b" % re.escape(handle), ln):
                f = fm.group(1)
                if f not in fields:
                    continue
                if (handle, f) in seen:
                    continue
                seen.add((handle, f))
                tail = ln[fm.start():]
                kind = "read"
                if WRITE_LINE_RE.search(ln) and WRITE_LINE_RE.search(ln).group(1) == f:
                    kind = "write"
                elif re.search(r"\b%s\.%s\s*(\[[^\]]*\])?\s*(=[^=]|\+=|-=|\*=|/=|%%=|\+\+|--)" % (re.escape(handle), f), ln):
                    kind = "write"
                elif ADDR_LINE_RE.search(ln) and ADDR_LINE_RE.search(ln).group(1) == f:
                    kind = "addr-of (read/maybe-write)"
                elif re.search(r"\b%s\.%s\s*\(" % (re.escape(handle), f), ln):
                    kind = "read+call"
                accesses.append((delta, f, kind))
    return accesses


ALIAS_RE = re.compile(r"\b([A-Za-z_]\w*)\s*(?::=|=)\s*(\w+)\.([A-Za-z_]\w*)\b")


def find_aliases(body, handle):
    """Local aliases bound to the handle inside a method body, e.g.
    `c := h.coordinator`. Returns the list of alias identifiers."""
    aliases = []
    for m in ALIAS_RE.finditer(body):
        if m.group(2) == handle and m.group(1) not in aliases:
            aliases.append(m.group(1))
    return aliases


# --------------------------------------------------------------------------
# main analysis
# --------------------------------------------------------------------------

def to_posix(p):
    return p.replace("\\", "/")


def main():
    files = source_files()
    if not files:
        raise SystemExit("no root package Go files found under %s" % PKG_REL)

    coord_fields = None
    coord_fields_file = None
    parsed = []  # (rel_path, masked, methods)
    wrappers = {}  # type -> handle field name

    for rel in files:
        path = os.path.join(ROOT, rel)
        with io.open(path, "r", encoding="utf-8") as fh:
            raw = fh.read()
        masked = mask(raw)
        if coord_fields is None:
            try:
                coord_fields = parse_coordinator_fields(masked)
                coord_fields_file = rel
            except SystemExit:
                pass
        wrappers.update(parse_wrapper_handles(masked))
        parsed.append((rel, masked, parse_methods(masked)))

    if coord_fields is None:
        raise SystemExit("coordinator struct definition not found in %s" % PKG_REL)

    field_names = set(coord_fields)

    # ---- per-method access mapping -------------------------------------
    method_rows = []   # dicts for CSV
    inventory = []     # one row per parsed method (empty set allowed)
    field_stats = {}   # field -> {methods:set, reads:int, writes:int, addr:int, files:set}

    def record(recv_handle, recv_type, mname, rel, start_line, body, body_start_line):
        handles = [recv_handle] + find_aliases(body, recv_handle)
        acc = classify_lines(body, handles, coord_fields)
        per_field = {}
        for delta, f, kind in acc:
            line_no = body_start_line + delta
            per_field.setdefault(f, []).append((line_no, kind))
        entry = {"file": rel, "line": start_line, "receiver_type": recv_type,
                 "method": mname, "fields": {}}
        for f in sorted(per_field):
            kinds = [k for _, k in per_field[f]]
            reads = sum(1 for k in kinds if k.startswith("read"))
            writes = sum(1 for k in kinds if k == "write")
            addr = sum(1 for k in kinds if k.startswith("addr-of"))
            entry["fields"][f] = (reads, writes, addr, len(kinds),
                                  ";".join(str(l) for l, _ in per_field[f]))
            method_rows.append({
                "file": rel,
                "line": start_line,
                "receiver_type": recv_type,
                "method": mname,
                "field": f,
                "access": "write" if writes else ("addr-of" if addr else "read"),
                "occurrences": len(kinds),
                "reads": reads,
                "writes": writes,
                "addr_of": addr,
                "lines": entry["fields"][f][4],
            })
            st = field_stats.setdefault(f, {
                "methods": set(), "reads": 0, "writes": 0, "addr": 0,
                "files": set(), "recv_types": set()})
            st["methods"].add("%s (%s)" % (mname, recv_type))
            st["reads"] += reads
            st["writes"] += writes
            st["addr"] += addr
            st["files"].add(rel)
            st["recv_types"].add(recv_type)
        inventory.append(entry)
        return bool(entry["fields"])

    coord_method_count = 0
    wrapper_method_count = 0
    wrapper_methods_reaching = 0
    for rel, masked, methods in parsed:
        for m in methods:
            body = masked[m["body_start"]:m["body_end"]]
            rt = m["recv_type"]
            if rt == "coordinator":
                coord_method_count += 1
                record(m["recv_name"], rt, m["name"], rel,
                       m["start_line"], body, m["body_start_line"])
            elif rt in wrappers:
                wrapper_method_count += 1
                handle = wrappers[rt]
                if record(handle, rt, m["name"], rel,
                          m["start_line"], body, m["body_start_line"]):
                    wrapper_methods_reaching += 1

    # ---- emit ------------------------------------------------------------
    os.makedirs(OUT_DIR, exist_ok=True)

    methods_csv = os.path.join(OUT_DIR, "field_access_methods.csv")
    with io.open(methods_csv, "w", encoding="utf-8", newline="") as fh:
        w = csv.DictWriter(fh, fieldnames=["file", "line", "receiver_type", "method", "field",
                                           "access", "occurrences", "reads", "writes", "addr_of", "lines"])
        w.writeheader()
        for row in sorted(method_rows, key=lambda r: (r["file"], r["line"], r["method"], r["field"])):
            row = dict(row)
            row["file"] = to_posix(row["file"])
            w.writerow(row)

    # per-method field-set inventory: EVERY parsed *coordinator method and
    # every coordinator*Host/*Adapter method holding a coordinator handle,
    # including empty sets (fields=[]).
    sets_csv = os.path.join(OUT_DIR, "field_access_method_sets.csv")
    with io.open(sets_csv, "w", encoding="utf-8", newline="") as fh:
        w = csv.writer(fh)
        w.writerow(["file", "line", "receiver_type", "method", "field_count", "fields"])
        for e in sorted(inventory, key=lambda e: (e["file"], e["line"], e["receiver_type"], e["method"])):
            members = []
            for f in sorted(e["fields"]):
                reads, writes, addr, occ, _ = e["fields"][f]
                members.append("%s(r%d,w%d,a%d)" % (f, reads, writes, addr))
            w.writerow([to_posix(e["file"]), e["line"], e["receiver_type"], e["method"],
                        len(e["fields"]), "[]" if not members else ";".join(members)])


    fields_csv = os.path.join(OUT_DIR, "field_access_fields.csv")
    with io.open(fields_csv, "w", encoding="utf-8", newline="") as fh:
        w = csv.writer(fh)
        w.writerow(["field", "type", "decl_file", "decl_line",
                    "distinct_methods", "files", "reads", "writes", "addr_of"])
        for f in sorted(field_stats):
            st = field_stats[f]
            ftype, dline = coord_fields[f]
            w.writerow([f, ftype, to_posix(coord_fields_file), dline,
                        len(st["methods"]), len(st["files"]),
                        st["reads"], st["writes"], st["addr"]])
        for f in sorted(set(coord_fields) - set(field_stats)):
            ftype, dline = coord_fields[f]
            w.writerow([f, ftype, to_posix(coord_fields_file), dline, 0, 0, 0, 0, 0])

    # markdown summary
    untouched = sorted(set(coord_fields) - set(field_stats))
    md = io.StringIO()
    md.write("# Agent-root coordinator field access analysis (mechanical)\n\n")
    md.write("Generated by `field_access.py` (stdlib-only lexical regex scan;\n")
    md.write("no Go toolchain, no completeness guarantee -- see blind spots).\n\n")
    md.write("## Scope\n\n")
    md.write("- Root package: `%s` (%d non-test .go files)\n" % (to_posix(PKG_REL), len(files)))
    md.write("- `coordinator` struct: `%s` (%d fields)\n" % (to_posix(coord_fields_file), len(coord_fields)))
    md.write("- Methods with receiver `*coordinator`/`coordinator`: %d\n" % coord_method_count)
    md.write("- Method-set inventory: `field_access_method_sets.csv` covers all %d coordinator methods and all %d wrapper methods (empty sets emitted as `fields=[]`).\n\n"
             % (coord_method_count, wrapper_method_count))
    md.write("- Wrapper structs holding a coordinator handle (any type name, grouped\n")
    md.write("  declarations expanded): %d (%s)\n"
             % (len(wrappers), ", ".join("`%s` (handle `.%s`)" % (k, v) for k, v in sorted(wrappers.items()))))
    md.write("- Wrapper methods total: %d; of those directly reaching coordinator state: %d\n\n"
             % (wrapper_method_count, wrapper_methods_reaching))
    md.write("## Summary counts\n\n")
    md.write("| metric | value |\n|---|---|\n")
    total_occ = sum(r["occurrences"] for r in method_rows)
    total_reads = sum(r["reads"] for r in method_rows)
    total_writes = sum(r["writes"] for r in method_rows)
    total_addr = sum(r["addr_of"] for r in method_rows)
    md.write("| methods touching coordinator fields | %d |\n" % len({(r["receiver_type"], r["method"]) for r in method_rows}))
    md.write("| coordinator fields touched | %d / %d |\n" % (len(field_stats), len(coord_fields)))
    md.write("| total field occurrences (handle-qualified) | %d |\n" % total_occ)
    md.write("| read occurrences (heuristic) | %d |\n" % total_reads)
    md.write("| write occurrences (heuristic) | %d |\n" % total_writes)
    md.write("| address-of occurrences | %d |\n" % total_addr)
    md.write("| fields never touched via a parsed handle | %d |\n\n" % len(untouched))
    md.write("## Per-field access map\n\n")
    md.write("| field | type | methods | files | reads | writes | addr-of |\n")
    md.write("|---|---|---|---|---|---|---|\n")
    for f in sorted(field_stats, key=lambda x: (-(field_stats[x]["reads"] + field_stats[x]["writes"]), x)):
        st = field_stats[f]
        md.write("| `%s` | `%s` | %d | %d | %d | %d | %d |\n"
                 % (f, coord_fields[f][0], len(st["methods"]), len(st["files"]),
                    st["reads"], st["writes"], st["addr"]))
    md.write("\n## Untouched fields (no parsed-handle access from any parsed method)\n\n")
    if untouched:
        for f in untouched:
            note = ""
            if f == "agents":
                note = (" -- reached by the free function `NewCoordinator` "
                        "(coordinator.go:333-393, e.g. `c.agents[config.AgentCoder] = agent` "
                        "at coordinator.go:393); free functions taking a `*coordinator` "
                        "parameter are excluded by this method-only scanner. This is a "
                        "scanner limitation, not evidence of reflection or indirect access.")
            md.write("- `%s` (%s)%s\n" % (f, coord_fields[f][0], note))
        md.write("\nNo claim is made about how these fields are otherwise reached; "
                 "free functions with `*coordinator` parameters are a named scanner "
                 "limitation (blind spot 3), and this scan reports nothing about "
                 "reflection, embedded access, or helpers outside parsed methods.\n")
    else:
        md.write("(none)\n")
    md.write("\n## Wrapper methods reaching coordinator state\n\n")
    md.write("| wrapper | method | file:line | fields |\n|---|---|---|---|\n")
    seen = set()
    for r in sorted(method_rows, key=lambda r: (r["receiver_type"], r["file"], r["line"])):
        if r["receiver_type"] == "coordinator":
            continue
        key = (r["receiver_type"], r["method"])
        if key in seen:
            continue
        seen.add(key)
        fs = sorted({x["field"] for x in method_rows
                     if x["receiver_type"] == r["receiver_type"] and x["method"] == r["method"]})
        md.write("| `%s` | `%s` | `%s:%s` | %s |\n"
                 % (r["receiver_type"], r["method"], to_posix(r["file"]), r["line"],
                    ", ".join("`%s`" % f for f in fs)))
    md.write("\n## Explicit blind spots (NOT covered by this scan)\n\n")
    md.write("1. **Closures / func literals**: accesses inside closures are attributed to the enclosing method; statement-shape write heuristics inside them are approximate.\n")
    md.write("2. **Method values**: `c.method` used as a value (callbacks, interface satisfaction) is invisible; only identifier matches against parsed field names count.\n")
    md.write("3. **Helper calls / free functions**: a helper that touches a field on behalf of a caller is attributed only to the helper's own method; caller-level coupling is not derived. Free functions that take a `*coordinator` parameter (e.g. `NewCoordinator`) are not methods and their accesses are not attributed at all. Local aliases bound through multiple hops (`a := b; b := h.coordinator`) are not chased -- only direct one-hop aliases of the handle are.\n")
    md.write("4. **Embedded access**: fields reached through promoted/embedded structs or through struct-typed fields' internals are counted only as the top-level identifier.\n")
    md.write("5. **Reflection / unsafe / generated code**: field use via `reflect`, `unsafe`, or code generation is invisible to a lexical scan.\n")
    md.write("6. **Read/write heuristic**: multi-line statements, tuple assignments, and `range` targets are approximated; `addr-of` is reported separately rather than resolved.\n")
    md.write("7. **Other packages**: only `%s` was scanned; coordinators referenced from other packages are out of scope.\n" % to_posix(PKG_REL))
    md.write("\nThis artifact is mechanical evidence for decomposition planning only;\n")
    md.write("it must not be read as a complete or type-safe account of coordinator state flow.\n")

    summary_md = os.path.join(OUT_DIR, "field_access_summary.md")
    with io.open(summary_md, "w", encoding="utf-8", newline="\n") as fh:
        fh.write(md.getvalue())
    summary_txt = os.path.join(OUT_DIR, "field_access_summary.txt")
    with io.open(summary_txt, "w", encoding="utf-8", newline="\n") as fh:
        fh.write(md.getvalue().replace("|", "\t").replace("---\t", "---\t"))

    print("scanned files:            %d" % len(files))
    print("coordinator fields:       %d (%s)" % (len(coord_fields), to_posix(coord_fields_file)))
    print("coordinator methods:      %d" % coord_method_count)
    print("wrapper types:            %d" % len(wrappers))
    print("wrapper methods:          %d (reaching state: %d)" % (wrapper_method_count, wrapper_methods_reaching))
    print("methods touching fields:  %d" % len({(r["receiver_type"], r["method"]) for r in method_rows}))
    print("fields touched:           %d / %d" % (len(field_stats), len(coord_fields)))
    print("occurrences R/W/addr:     %d / %d / %d" % (total_reads, total_writes, total_addr))
    print("outputs: field_access_methods.csv, field_access_method_sets.csv, field_access_fields.csv,")
    print("         field_access_summary.md, field_access_summary.txt")


if __name__ == "__main__":
    sys.exit(main())
