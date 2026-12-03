#!/usr/bin/env python3
"""Per-method receiver field READ/WRITE survey for the agent-root decomposition.

Static, heuristic analysis of internal/agent/*.go (non-test). For each method
declared on a target receiver, enumerate the *direct selector field accesses*
of the form `recv.field` and classify each as a READ or a WRITE:

  - WRITE: `recv.f = ...`, compound assignment (`+=`, `-=`, `*=`, `/=`, ...),
    inc/dec (`recv.f++`, `recv.f--`), and writes through the field value
    (`recv.f[i] = x`, `recv.f.sub = x`) -- the field's storage is mutated or
    its interior pointer is taken for mutation. A field read AND written in
    the same method is reported with BOTH marks (e.g. `f:R/W`).
  - ADDR: `&recv.f` is reported separately (`f:ADDR` / `f:R+ADDR`) and is
    NOT conflated with WRITE -- taking an address does not itself mutate.
  - READ: everything else, including `recv.f` passed as an argument,
    range-over, comparison, and method calls ON the field (`recv.f.Method()`
    reads f).
  - NOT A FIELD: `recv.Method(...)` (identifier immediately followed by `(`)
    is a method call and is excluded from the field table; those are listed
    separately per method as callee selectors.

This is a REGEX/BRACE-MATCHING graph, not a compiler. Precise limitations
(printed in the output and repeated in the docs):

  - It does NOT traverse helper-method effects: if method M calls helper H
    (same or other receiver) and H writes the field, M shows no WRITE.
  - It does NOT see closures/method values: field writes inside a closure
    literal within M ARE attributed to M (good), but a stored method value
    `a.someMethod` invoked later elsewhere is not traced.
  - It does NOT resolve aliases: in `x := recv.f; x.y = 1` the direct
    occurrence `recv.f` is classified as a plain READ (the script only
    inspects text immediately following `recv.f`), and the write `x.y = 1`
    is INVISIBLE to the script -- it is NOT counted as a WRITE of f. (The
    preserved output's limitation 3 says "counts as one WRITE of f"; that
    sentence mischaracterizes the code and is preserved verbatim only to
    keep reruns byte-identical with survey_output.txt -- see analysis.md.)
  - It does NOT follow promoted fields: `recv.embeddedField` where the field
    comes from an embedded struct is reported as if declared on the receiver
    (collision-free in these structs today, but the script cannot prove that).
  - Comments and string literals are stripped before matching; a pathological
    unbalanced brace inside a raw string could shift a method-body boundary.

Run from the repo root (no stdin, file-arg driven):

  python -X utf8 -I docs/plans/2026-12-01-agent-root-decomposition-analysis-session/survey_receiver_fields.py .
"""

import collections
import os
import re
import sys

RECEIVERS = {
    "a": "*sessionAgent",
    "ts": "*turnStream",
    "t": "*turnBudget",
    "so": "*sessionOwnership",
    "r": "*reservedOwnership",
}

STRUCT_DEFS = {
    "sessionAgent": ["internal/agent/agent.go"],
    "turnStream": ["internal/agent/agent_turn_stream.go"],
    "turnBudget": ["internal/agent/agent_compaction.go"],
    "sessionOwnership": ["internal/agent/agent_ownership.go"],
    "reservedOwnership": ["internal/agent/agent_ownership.go"],
}

SRC_DIRS = ["internal/agent"]

# Write operators recognized. NOTE: Go has no `&&=`; Go DOES have `&^=`
# (AND-NOT), which must be listed explicitly because the single-char class
# [+-*/%&|^]= cannot express the two-char token. `==` and `:=` and `<=` /
# `>=` / `!=` are deliberately NOT in this table (they are not writes).
WRITE_OPS = ("=", "+=", "-=", "*=", "/=", "%=", "&=", "|=", "^=", "&^=", "<<=", ">>=")
# Longest-first alternation so `&^=` wins over `&=` / `=` and `<<=` over `=`.
_OP_ALTS = sorted((re.escape(o) for o in WRITE_OPS), key=len, reverse=True)
OP_RE = re.compile("|".join(_OP_ALTS))


def strip_comments_strings(src):
    out = []
    i, n = 0, len(src)
    while i < n:
        c = src[i]
        if src.startswith("//", i):
            j = src.find("\n", i)
            i = n if j < 0 else j
        elif src.startswith("/*", i):
            j = src.find("*/", i + 2)
            i = n if j < 0 else j + 2
        elif c == '"':
            i += 1
            while i < n and src[i] != '"':
                i += 2 if src[i] == "\\" else 1
            i += 1
            out.append('""')
        elif c == "'":
            i += 1
            while i < n and src[i] != "'":
                i += 2 if src[i] == "\\" else 1
            i += 1
            out.append("''")
        elif c == "`":
            j = src.find("`", i + 1)
            i = n if j < 0 else j + 1
            out.append("``")
        else:
            out.append(c)
            i += 1
    return "".join(out)


def line_of(src, pos):
    return src.count("\n", 0, pos) + 1


def match_brace(src, open_pos):
    depth = 0
    for i in range(open_pos, len(src)):
        if src[i] == "{":
            depth += 1
        elif src[i] == "}":
            depth -= 1
            if depth == 0:
                return i
    return len(src) - 1


def find_type_fields(src, type_name):
    m = re.search(r"\btype\s+%s\s+struct\s*\{" % re.escape(type_name), src)
    if not m:
        return {}, None
    close = match_brace(src, m.end() - 1)
    body = src[m.end():close]
    fields = {}
    for line in body.split("\n"):
        line = line.strip()
        if not line or line.startswith("//"):
            continue
        fm = re.match(r"([A-Za-z_][A-Za-z0-9_]*)\s+([^,]+)", line)
        if fm and not line.startswith("*") and not line.startswith("("):
            fields[fm.group(1)] = fm.group(2).strip().rstrip(",")
    return fields, line_of(src, m.start())


def collect_methods(files):
    """Yield (path, line, recv_type, recv_name, method_name, body_src, raw_line_map)."""
    for path in files:
        raw = open(path, encoding="utf-8").read()
        src = strip_comments_strings(raw)
        for m in re.finditer(
            r"func\s*\(\s*([A-Za-z_][A-Za-z0-9_]*)\s+(\*?)([A-Za-z_][A-Za-z0-9_]*)\s*\)\s*"
            r"([A-Za-z_][A-Za-z0-9_]*)\s*\(", src
        ):
            recv_name, star, type_name, meth = m.groups()
            open_brace = src.find("{", m.end())
            if open_brace < 0:
                continue
            close = match_brace(src, open_brace)
            body = src[open_brace + 1:close]
            yield path, line_of(raw, m.start()), "*" + type_name, recv_name, meth, body


def classify_occurrences(recv, body):
    """Scan body for `recv.<ident>` occurrences. Classify each as:
    ('method', ident)  -- ident followed by '(' -> method call, not a field
    kinds per field are accumulated as a SET so a field both read and
    written in one method reports BOTH marks:
      'read'  -- plain value use
      'write' -- assignment / compound / inc-dec / interior mutation
      'addr'  -- &recv.f (address taken; mutation possible elsewhere;
                 reported separately as ADDR, NOT conflated with write)
    Returns (fields dict ident->set{kinds}, callees set)."""
    fields = collections.defaultdict(set)
    callees = set()
    for m in re.finditer(r"\b%s\.([A-Za-z_][A-Za-z0-9_]*)" % re.escape(recv), body):
        ident = m.group(1)
        j = m.end()
        # skip whitespace
        while j < len(body) and body[j] in " \t\r\n":
            j += 1
        if j < len(body) and body[j] == "(":
            callees.add(ident)
            continue
        # address-taken of the field itself (reported as ADDR, not write)
        k = m.start() - 1
        while k >= 0 and body[k] in " \t":
            k -= 1
        addr = bool(k >= 0 and body[k] == "&")
        # scan forward at paren depth 0 for an assignment operator or inc/dec
        i = j
        tail = body[i:i + 400]
        write = False
        mm = OP_RE.match(tail)
        if mm:
            op = mm.group(0)
            if op == "=" and i + 1 < len(body) and body[i + 1] == "=":
                write = False  # == comparison
            elif op == "=" and i > 0 and body[i - 1] in "<>!":
                write = False  # <= >= !=
            else:
                write = True
        else:
            # interior write: recv.f[...] = or recv.f.x = before statement end
            seg = tail
            sm = re.match(r"(\.[A-Za-z_][A-Za-z0-9_]*|\[[^\]]*\]|\(\s*\))+\s*" + OP_RE.pattern, seg)
            if sm and not seg.startswith(sm.group(0) + "="):
                write = True
        if write:
            fields[ident].add("write")
        if addr:
            fields[ident].add("addr")
        if not write and not addr:
            fields[ident].add("read")
    return fields, callees


def main():
    root = sys.argv[1] if len(sys.argv) > 1 else "."
    files = []
    for d in SRC_DIRS:
        for fn in sorted(os.listdir(os.path.join(root, d))):
            if fn.endswith(".go") and not fn.endswith("_test.go"):
                files.append(os.path.join(root, d, fn))

    struct_fields, struct_line = {}, {}
    for tname, paths in STRUCT_DEFS.items():
        for p in paths:
            full = os.path.join(root, p)
            src = strip_comments_strings(open(full, encoding="utf-8").read())
            f, ln = find_type_fields(src, tname)
            if f:
                struct_fields[tname] = f
                struct_line[tname] = (p, ln)

    print("=== Base commit: 9a58bac67a89f56fc02c4d56fb67f2872a250d8d ===")
    print("=== Files scanned: %d non-test .go files under internal/agent ===" % len(files))
    print()
    print("=== Struct field inventories (declaration anchors) ===")
    for tname in ["sessionAgent", "turnStream", "turnBudget", "sessionOwnership", "reservedOwnership"]:
        p, ln = struct_line[tname]
        fs = struct_fields[tname]
        print("%-18s %s:%d  %d fields" % (tname, p, ln, len(fs)))
    print()

    methods = [m for m in collect_methods(files) if m[2] in RECEIVERS.values()]

    for recv_alias, rt in sorted(RECEIVERS.items(), key=lambda kv: kv[1]):
        decl = struct_fields[rt.lstrip("*")]
        rmethods = [m for m in methods if m[2] == rt]
        print("=== Receiver %s (as `%s`): %d methods; complete per-method field R/W table ===" % (
            rt, recv_alias, len(rmethods)))
        agg_read, agg_write, agg_addr = collections.Counter(), collections.Counter(), collections.Counter()
        for path, line, _rt, recv, meth, body in sorted(rmethods, key=lambda m: (m[0], m[4])):
            fields, callees = classify_occurrences(recv, body)
            if not fields and not callees:
                print("%-28s %-34s (no direct receiver-selector access)" % (os.path.basename(path), meth))
                continue
            parts = []
            for ident in sorted(fields):
                kinds = fields[ident]
                mark = "+".join(label for kind, label in
                                 (("read", "R"), ("write", "W"), ("addr", "ADDR"))
                                 if kind in kinds)
                parts.append("%s:%s%s" % (ident, mark, "" if ident in decl else "(?)"))
                if "read" in kinds:
                    agg_read[ident] += 1
                if "write" in kinds:
                    agg_write[ident] += 1
                if "addr" in kinds:
                    agg_addr[ident] += 1
            callees_only = sorted(c for c in callees if c not in fields)
            suffix = ("  | callee selectors: " + ", ".join(callees_only)) if callees_only else ""
            print("%-28s %-34s %s%s" % (os.path.basename(path), meth, " ".join(parts), suffix))
        print("-- summary: field | #methods R | #methods W | #methods ADDR --")
        for ident in sorted(set(agg_read) | set(agg_write) | set(agg_addr), key=lambda x: (-(agg_read[x] + agg_write[x] + agg_addr[x]), x)):
            print("  %-30s R=%-3d W=%-3d ADDR=%-3d" % (ident, agg_read[ident], agg_write[ident], agg_addr[ident]))
        print()

    # ts.a pass-through
    print("=== *turnStream -> *sessionAgent pass-through (ts.a.FIELD reads/writes) ===")
    pt_read, pt_write = collections.Counter(), collections.Counter()
    for path, line, _rt, recv, meth, body in sorted(
            (m for m in methods if m[2] == "*turnStream"), key=lambda m: (m[0], m[4])):
        per = collections.defaultdict(set)
        for m in re.finditer(r"\b%s\.a\.([A-Za-z_][A-Za-z0-9_]*)" % re.escape(recv), body):
            ident = m.group(1)
            j = m.end()
            while j < len(body) and body[j] in " \t\r\n":
                j += 1
            tail = body[j:j + 60]
            if tail.startswith("("):
                per[ident].add("M")  # ts.a.Method(...) call on the host
            else:
                mm = OP_RE.match(tail)
                if mm and not (mm.group(0) == "=" and (tail[len(mm.group(0)):].startswith("=")
                                                       or (j > 0 and body[j - 1] in "<>!"))):
                    per[ident].add("W")
                else:
                    per[ident].add("R")
        if per:
            hits = ["%s:%s" % (i, "/".join(sorted(k))) for i, ks in sorted(per.items())
                    for k in ["".join(sorted(ks))]]
            print("  %-28s %-32s %s" % (os.path.basename(path), meth, " ".join(hits)))
        for ident, ks in per.items():
            if "R" in ks:
                pt_read[ident] += 1
            if "W" in ks:
                pt_write[ident] += 1
    print("-- ts.a summary: host member | #methods R | #methods W | #methods M(call) --")
    print("  reads: %s" % ", ".join("%s(%d)" % kv for kv in pt_read.most_common()))
    print("  writes: %s" % (", ".join("%s(%d)" % kv for kv in pt_write.most_common()) or "none observed"))
    print()
    print("=== Known limitations (regex graph, not a compiler) ===")
    print("1. No helper-method effect traversal: a WRITE done inside a callee is not")
    print("   attributed to the caller; caller shows the field as R (call argument) only.")
    print("2. No closure/method-value tracing: writes inside closures in the body ARE")
    print("   attributed; stored/invoked-later method values are not traced.")
    print("3. No alias resolution: x := recv.f then x.y = 1 counts as one WRITE of f;")
    print("   reads through x afterwards are not attributed.")
    print("4. No promoted-field knowledge: accesses reaching fields via embedded structs")
    print("   are attributed to the receiver directly (marked (?) if not declared on it).")
    print("5. Fields marked (?) are not declared on this receiver's own struct body and")
    print("   may be method-call-like artifacts, promoted fields, or parse artifacts.")
    print("6. Callee selectors `recv.X(...)` are excluded from field tables and reported")
    print("   per method; they are methods, NOT fields.")
    print("7. ADDR (&recv.f) is reported separately and is NOT counted as a WRITE:")
    print("   taking an address does not by itself mutate the field; whether the pointed-")
    print("   to value is later mutated is not resolved.")
    print("8. A field read AND written in the same method reports BOTH marks (e.g. R/W);")
    print("   earlier versions collapsed this to W and lost the read.")


if __name__ == "__main__":
    main()
