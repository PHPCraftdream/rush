"""Count internal/agent root test files that reference any *coordinator* struct
field name. Standard library only; run as:

    python -X utf8 -I count_coordinator_field_tests.py

Field names come from field_access_fields.csv (the 65 unexported fields of
`type coordinator struct`, internal/agent/coordinator.go:74). Matching is a
raw word-boundary regex per name over each *_test.go directly in
internal/agent/ (not recursive). CAVEAT: this is a name match only - a hit can
be an unrelated identifier, struct literal of another type, or a comment; it is
an upper-bound-flavored candidate count, not proof of fixture breakage.
Outputs count_coordinator_field_tests.out.txt (count + sorted file list).
"""
import csv
import os
import re

HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.abspath(os.path.join(HERE, "..", "..", "..", "internal", "agent"))
FIELDS_CSV = os.path.join(HERE, "field_access_fields.csv")
OUT = os.path.join(HERE, "count_coordinator_field_tests.out.txt")

with open(FIELDS_CSV, encoding="utf-8") as fh:
    names = sorted({row["field"] for row in csv.DictReader(fh)})

pattern = re.compile(r"(?<![A-Za-z0-9_])(" + "|".join(re.escape(n) for n in names) + r")(?![A-Za-z0-9_])")

matched = []
for entry in sorted(os.listdir(ROOT)):
    if not (entry.endswith("_test.go") and os.path.isfile(os.path.join(ROOT, entry))):
        continue
    with open(os.path.join(ROOT, entry), encoding="utf-8", errors="replace") as fh:
        if pattern.search(fh.read()):
            matched.append(entry)

literal = []
lit = re.compile(r"(?<![A-Za-z0-9_])(?:&?coordinator\{)")
for entry in sorted(os.listdir(ROOT)):
    if not (entry.endswith("_test.go") and os.path.isfile(os.path.join(ROOT, entry))):
        continue
    with open(os.path.join(ROOT, entry), encoding="utf-8", errors="replace") as fh:
        if lit.search(fh.read()):
            literal.append(entry)

with open(OUT, "w", encoding="utf-8") as fh:
    fh.write(f"field names scanned: {len(names)}\n")
    fh.write(f"root test files scanned: {sum(1 for e in os.listdir(ROOT) if e.endswith('_test.go'))}\n")
    fh.write(f"test files matching >=1 coordinator field name: {len(matched)} (name-match upper bound)\n")
    fh.write(f"test files containing a raw 'coordinator{{' or '&coordinator{{' literal text hit: {len(literal)} (raw text hits, not proven fixture breakage)\n")
    fh.write("\n-- field-name matches --\n")
    fh.write("\n".join(matched) + "\n")
    fh.write("\n-- coordinator-literal text hits --\n")
    fh.write("\n".join(literal) + "\n")
print(f"field-name matches: {len(matched)}; coordinator-literal text hits: {len(literal)}; wrote {OUT}")
