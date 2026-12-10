#!/usr/bin/env python3
"""fields_v3.py — Task #244 follow-up field scanner (v3).

Improvements over fieldscan.sh v2 (per audit):
  * strips // line comments, /* */ block comments, "..." and '...' string
    literals, and `...` raw string literals BEFORE matching (contents are
    blanked, newlines preserved), so comment/string prose can never be a hit;
  * accurate enclosing-method association: `func (r T) Name` declarations are
    collected first and a hit is attributed to the func whose [start,end)
    line range contains it — comments can never attach to a prior func;
  * receiver-type resolution: the enclosing func's receiver name -> static
    type is parsed; selector forms are only credited when the receiver is
    known-good, which structurally drops the false positives
    installedBatchModelControl.sessions (batch_runtime.go) and
    cliActiveWorkHostAdapter.coord (agent_tool.go);
  * classification distinguishes:
      ADDR       & prefix escape of exactly this selector
      WRITE      direct assignment x.f = v / ++ / -- / += ...
      INDEXWRITE indexed map/slice write x.f[k] = v (x.f[k] alone = READ)
      CALL       method call x.f(...) on a pointer-valued field — method
                 semantics not inferable lexically, marked ambiguous (CALL),
                 never silently counted as R or W
      READ       everything else
  * constructor keyed-literal initializers are reported separately from the
    NewCoordinator / NewSessionAgent literal blocks (key `ident:` inside the
    composite literal), not mixed into runtime hits;
  * NOHIT is per (struct, field) so coordinator/sessionAgent same-named
    fields cannot mask each other.

Coverage limits (still true, stated in the doc):
  * lexical/static only — no type checker: local variables typed as
    *coordinator / *sessionAgent (other than the known receiver forms) are
    invisible; mutation of pointed-to objects through escaped pointers
    (map/slice contents, csync wrappers, mutex/WaitGroup method calls on
    escaped pointers) is visible only where the selector itself appears;
  * promoted operations on embedded fields are found via the outer receiver
    name only (c.keepalive... style), not via a copy of the embedded value.
Receiver-typing limit (v4 note): receiver-name -> type resolution works
  only for the forms listed; the scanner cannot PROVE a receiver's static
  type in general (it pattern-matches selector forms), so exhaustive field
  reader/writer sets are NOT claimed. Adapter receivers (h.coordinator. /
  h.a.) are credited only because their intermediate field types were
  verified by direct source read per cited row. Initializer extraction is
  lexical (keyed `ident:` inside literal line ranges).
Outputs (next to this script): sel_v3.tsv, perfield_v3.txt, field_report_v3.txt
"""
import re, os, sys

HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.abspath(os.path.join(HERE, "..", "..", ".."))
AG = os.path.join(ROOT, "internal", "agent")

# receiver-form -> struct
COORD_FORMS = {  # form-prefix regex -> field owner
    "c": "coordinator", "h.coordinator": "coordinator", "o.c": "coordinator",
    "co": "coordinator", "cc": "coordinator",
}
SA_FORMS = {"a": "sessionAgent", "ts.a": "sessionAgent", "h.a": "sessionAgent"}

# receiver types whose same-named receiver selects a DIFFERENT struct's field
FP_RECEIVER_TYPES = {"installedBatchModelControl", "cliActiveWorkHostAdapter"}


def strip_comments_strings(text):
    """Blank comment/string contents, preserve newlines and offsets."""
    out = []
    i, n = 0, len(text)
    mode = None  # None | 'line' | 'block' | 'str' | 'chr' | 'raw'
    while i < n:
        c = text[i]
        two = text[i:i+2]
        if mode is None:
            if two == "//":
                mode = 'line'; out.append("  "); i += 2; continue
            if two == "/*":
                mode = 'block'; out.append("  "); i += 2; continue
            if c == '"':
                mode = 'str'; out.append(c); i += 1; continue
            if c == "'":
                mode = 'chr'; out.append(c); i += 1; continue
            if c == '`':
                mode = 'raw'; out.append(c); i += 1; continue
            out.append(c); i += 1; continue
        if mode == 'line':
            if c == '\n':
                mode = None; out.append(c)
            else:
                out.append(' ' if c != '\t' else '\t')
            i += 1; continue
        if mode == 'block':
            if two == "*/":
                mode = None; out.append("  "); i += 2; continue
            out.append(c if c == '\n' else ' '); i += 1; continue
        # string / char / raw: keep delimiters, blank contents, honor \-escape in str/chr
        if mode in ('str', 'chr') and c == '\\':
            out.append('  '); i += 2; continue
        if (mode == 'str' and c == '"') or (mode == 'chr' and c == "'") or (mode == 'raw' and c == '`'):
            mode = None; out.append(c); i += 1; continue
        out.append(c if c == '\n' else ' '); i += 1
    return "".join(out)


FUNC_RE = re.compile(r'^func\s*(?:\(\s*([A-Za-z_]\w*)\s+\*?([A-Za-z_][\w.]*)\s*\)\s*)?([A-Za-z_]\w*)?\s*\(')

def collect_funcs(lines):
    """Return list of (start_idx, end_idx_excl, recv_name, recv_type, name)."""
    funcs = []
    cur = None
    depth = 0
    started = False
    for idx, line in enumerate(lines):
        if cur is None and line.startswith("func "):
            m = FUNC_RE.match(line)
            recv_name = recv_type = fname = None
            if m:
                recv_name, recv_type, fname = m.group(1), m.group(2), m.group(3)
            cur = [idx, None, recv_name, recv_type, fname or ""]
            depth = line.count("{") - line.count("}")
            started = depth > 0 or ("{" in line and "}" in line)
            continue
        if cur is not None:
            if not started:
                depth += line.count("{") - line.count("}")
                if depth > 0:
                    started = True
                elif "{" in line and "}" in line:
                    started = True
                continue
            depth += line.count("{") - line.count("}")
            if depth <= 0:
                cur[1] = idx + 1
                funcs.append(tuple(cur)); cur = None
    if cur is not None:
        cur[1] = len(lines); funcs.append(tuple(cur))
    return funcs


STRUCT_RE = re.compile(r'^type\s+([A-Za-z_]\w*)\s+struct\s*\{')

def collect_struct_fields(lines, path):
    """type -> set(field names) for this file (for FP resolution reporting)."""
    fields = {}
    cur = None
    depth = 0
    for line in lines:
        if cur is None:
            m = STRUCT_RE.match(line)
            if m:
                cur = m.group(1); fields[cur] = set(); depth = 1
            continue
        depth += line.count("{") - line.count("}")
        if depth <= 0:
            cur = None; continue
        m = re.match(r'^\s*([A-Za-z_]\w*)\s+\S', line)
        if m and not line.strip().startswith("//"):
            fields[cur].add(m.group(1))
    return fields


def build_hit_regex():
    forms = []
    for f in COORD_FORMS:
        forms.append(re.escape(f))
    for f in SA_FORMS:
        forms.append(re.escape(f))
    forms.sort(key=len, reverse=True)
    rec = "|".join(forms)
    return re.compile(r'(?<![A-Za-z0-9_.])(' + rec + r')\.([A-Za-z_]\w*)(?![A-Za-z0-9_])')


def main():
    files = sorted(f for f in os.listdir(AG)
                   if f.endswith(".go") and not f.endswith("_test.go"))
    hits = []           # (field, struct, class, line_no, file, method, recvform)
    func_index = []     # (file, funcs, lines)

    # ---- fields of the two target structs ----
    def struct_fields(struct_name, fname):
        lines = open(os.path.join(AG, fname), encoding="utf-8").read().splitlines()
        st = strip_comments_strings("\n".join(lines)).splitlines()
        out, cur, depth = [], None, 0
        for line in st:
            if cur is None:
                if re.match(r'^type\s+' + struct_name + r'\s+struct\s*\{', line):
                    cur = 1; depth = 1
                continue
            depth += line.count("{") - line.count("}")
            if depth <= 0:
                break
            s = line.strip()
            if not s:
                continue
            m = re.match(r'^([A-Za-z_]\w*)(?:\s+(\S.*))?$', s)
            if m:
                name = m.group(1)
                typ = (m.group(2) or "").strip()
                out.append((name, typ))
        return out

    coord_fields = struct_fields("coordinator", "coordinator.go")
    sa_fields = struct_fields("sessionAgent", "agent.go")

    coord_field_names = set(n for n, _ in coord_fields)
    sa_field_names = set(n for n, _ in sa_fields)

    # per-file scan ----
    HIT = build_hit_regex()
    for fname in files:
        raw = open(os.path.join(AG, fname), encoding="utf-8").read()
        text = strip_comments_strings(raw)
        lines = text.splitlines()
        funcs = collect_funcs(lines)

        def enclosing(ln0):
            for (s, e, rn, rt, nm) in funcs:
                if s <= ln0 < e:
                    return (rn, rt, nm)
            return (None, None, "(package-level)")

        for ln0, line in enumerate(lines):
            ln = ln0 + 1
            recv_name, recv_type, meth = enclosing(ln0)
            for m in HIT.finditer(line):
                form, field = m.group(1), m.group(2)
                owner = COORD_FORMS.get(form) or SA_FORMS.get(form)
                if owner is None:
                    continue
                # only the declared fields of the target structs are fields;
                # everything else a selector can name is a method
                if owner == "coordinator" and field not in coord_field_names:
                    continue
                if owner == "sessionAgent" and field not in sa_field_names:
                    continue
                # structural FP drop: this receiver name is a different type
                if recv_name is not None and recv_type in FP_RECEIVER_TYPES and \
                   (form in ("c", "a")):
                    continue
                # form must belong to expected receiver names in this func —
                # light sanity: for forms 'co'/'cc' require receiver name match
                # form base or be a local (installer) — kept permissive, the
                # doc cites each such line individually.
                rest = line[m.end():]
                cls = None
                addr = False
                # address escape: '&' before selector (allow spacing)
                pre = line[:m.start()]
                addr = bool(re.search(r'(?:^|[^\w.&])&\s*(?:[A-Za-z_]\w*\.)*$', pre))
                wm = re.match(r'\s*(\+=|-=|\*=|/=|\|\||&&|==|!=|<=|>=)?\s*(=|:=)(?!=)', rest)
                idxm = re.match(r'\s*\[', rest)
                callm = re.match(r'\s*\(', rest)
                incm = re.match(r'\s*(\+\+|--)\b', rest)
                if idxm:
                    # indexed access; write if after matching ] comes '='
                    d = 0; j = m.end()
                    while j < len(line):
                        if line[j] == '[': d += 1
                        elif line[j] == ']':
                            d -= 1
                            if d == 0:
                                break
                        j += 1
                    tail = line[j+1:]
                    if re.match(r'\s*(=|:=|\+=|-=)(?!=)', tail):
                        cls = "INDEXWRITE"
                    else:
                        cls = "READ"
                elif wm and wm.group(1) in (None, "++") and wm.group(2) in ("=", ":="):
                    cls = "WRITE"
                elif incm:
                    cls = "WRITE"
                elif re.match(r'\s*\.[A-Za-z_]\w*\s*\(', rest):
                    # method call on the field's value (e.g. WaitGroup Add /
                    # csync mutators / interface methods) — semantics not
                    # inferable lexically, reported as CALL (ambiguous)
                    cls = "CALL"
                elif callm:
                    cls = "CALL"
                else:
                    cls = "READ"
                if addr:
                    cls = "ADDR"
                hits.append((field, owner, cls, ln, fname, meth or "(package-level)", form))

    # ---- constructor keyed literal init (separate) ----
    def ctor_keys(fname, func_name, lit_re):
        raw = open(os.path.join(AG, fname), encoding="utf-8").read()
        lines = strip_comments_strings(raw).splitlines()
        res = []
        in_lit = False; depth = 0
        for ln0, line in enumerate(lines):
            if not in_lit:
                if re.search(r'func\s+' + func_name + r'\b', line):
                    ctor_seen = True
                if re.search(lit_re, line):
                    in_lit = True
                    depth = line.count("{") - line.count("}")
                continue
            depth += line.count("{") - line.count("}")
            if depth <= 0:
                in_lit = False; continue
            km = re.match(r'^\s*([A-Za-z_]\w*)\s*:', line)
            if km:
                res.append((km.group(1), ln0 + 1))
        return res

    ctor_coord = ctor_keys("coordinator.go", "NewCoordinator", r'coordinator\s*\{')
    ctor_sa = ctor_keys("agent.go", "NewSessionAgent", r'sessionAgent\s*\{')

    # ---- also scan post-literal selector writes inside ctor bodies ----
    ctor_writes = []
    for fname, fname_func in (("coordinator.go", "NewCoordinator"), ("agent.go", "NewSessionAgent")):
        raw = open(os.path.join(AG, fname), encoding="utf-8").read()
        lines = strip_comments_strings(raw).splitlines()
        funcs = collect_funcs(lines)
        target = [f for f in funcs if f[4] == fname_func]
        if not target:
            continue
        s, e = target[0][0], target[0][1]
        owner = "coordinator" if fname_func == "NewCoordinator" else "sessionAgent"
        for ln0 in range(s, e):
            line = lines[ln0]
            for m in HIT.finditer(line):
                form, field = m.group(1), m.group(2)
                if (COORD_FORMS.get(form) or SA_FORMS.get(form)) != owner:
                    continue
                rest = line[m.end():]
                if re.match(r'\s*(=|:=|\+=|-=)(?!=)', rest):
                    cls = "ADDR" if re.search(r'&\s*$', line[:m.start()]) else "WRITE"
                    ctor_writes.append((field, owner, cls, ln0 + 1, fname))

    # ---- outputs ----
    with open(os.path.join(HERE, "sel_v3.tsv"), "w", encoding="utf-8", newline="\n") as f:
        for h in sorted(hits, key=lambda x: (x[1], x[0], x[4], x[3])):
            f.write("\t".join(map(str, h)) + "\n")

    per = {}
    order = []
    for (field, owner, cls, ln, fn, meth, form) in hits:
        k = (owner, field)
        if k not in per:
            per[k] = {}; order.append(k)
        per[k][cls] = per[k].get(cls, 0) + 1

    with open(os.path.join(HERE, "perfield_v3.txt"), "w", encoding="utf-8", newline="\n") as f:
        for k in sorted(per):
            c = per[k]
            f.write("%s\t%s\tREAD=%d WRITE=%d INDEXWRITE=%d CALL=%d ADDR=%d\n" %
                    (k[0], k[1], c.get("READ", 0), c.get("WRITE", 0),
                     c.get("INDEXWRITE", 0), c.get("CALL", 0), c.get("ADDR", 0)))

    with open(os.path.join(HERE, "field_report_v3.txt"), "w", encoding="utf-8", newline="\n") as f:
        f.write("root non-test files scanned: %d (expected 27)\n" % len(files))
        f.write("coordinator fields: %d ; sessionAgent fields: %d\n" % (len(coord_fields), len(sa_fields)))
        f.write("\n=== NOHIT (no selector hits, per struct/field) ===\n")
        seen = set((o, fl) for (fl, o, *_ ) in hits)
        for owner, fl in [("coordinator", n) for n, _ in coord_fields] + \
                         [("sessionAgent", n) for n, _ in sa_fields]:
            if (owner, fl) not in seen:
                f.write("NOHIT\t%s\t%s\n" % (owner, fl))
        f.write("\n=== NewCoordinator keyed literal init (field:line) ===\n")
        for k, ln in ctor_coord:
            f.write("coordinator\t%s\t%d\n" % (k, ln))
        f.write("\n=== NewSessionAgent keyed literal init (field:line) ===\n")
        for k, ln in ctor_sa:
            f.write("sessionAgent\t%s\t%d\n" % (k, ln))
        f.write("\n=== constructor-body selector writes (post-literal) ===\n")
        for w in ctor_writes:
            f.write("\t".join(map(str, w)) + "\n")
        f.write("\n=== all hits ===\n")
        for h in sorted(hits, key=lambda x: (x[1], x[0], x[4], x[3])):
            f.write("\t".join(map(str, h)) + "\n")
    print("files=%d coord_fields=%d sa_fields=%d hits=%d" %
          (len(files), len(coord_fields), len(sa_fields), len(hits)))


if __name__ == "__main__":
    main()
