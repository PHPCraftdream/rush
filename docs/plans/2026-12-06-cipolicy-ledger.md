# CI policy ledger — lower unnecessary full-mode plans (Task #243, lane cipolicy, 2026-12-06)

Scope honored (both passes): only `.github/ci-policy.toml`,
`.github/scripts/README.md`, `.github/scripts/ci_plan/policy.py`,
`.github/scripts/ci_plan/selector.py`, `.github/scripts/test_ci_plan.py`, and
this ledger. No workflow, Go, `.githooks/`, or `CLAUDE.md` changes; no `go`
invocations; no git writes.

## Root cause 1: `always_run` / `native_suffixes` were not actually top-level

In TOML, bare keys appearing **after** an `[[array-of-tables]]` header belong to
the *last table entry*, not the document root. Both lists previously sat below
the `[[non_go_mappings]]` tables in `.github/ci-policy.toml`, so
`tomllib` parsed them as fields of the last mapping and
`ci_plan/policy.py` `load_policy` fell back to its `raw.get(..., [])` /
built-in defaults: **the real production policy loaded `always_run = []`**
(guard changes did not force full) and a trimmed `native_suffixes` list
(missing `_unix`, `_posix`, `_386`, `_mips64`).

Fix: both blocks moved **above** the first `[[non_go_mappings]]` header with a
load-bearing placement comment. Values unchanged except `always_run`
(see next section).

New tests (`PolicyTests`):

| Test | Reversion it catches |
|---|---|
| `test_real_policy_top_level_always_run_and_native_suffixes` | moving either block back below `[[non_go_mappings]]` in `.github/ci-policy.toml` (keys bind to the mapping table; loader defaults kick in), and — via exact set equality — any drift of the six `always_run` entries (incl. a regression back to the blanket `.githooks/` prefix that the `.txt`/`allowlist` substring checks cannot catch) or of the nine-entry `native_suffixes` set (`_windows`, `_darwin`, `_linux`, `_unix`, `_posix`, `_amd64`, `_arm64`, `_386`, `_mips64`), non-empty |
| `test_real_policy_loads_top_level_inert_patterns` | removing `inert_patterns=list(raw.get("inert_patterns", []))` from `ci_plan/policy.py` `load_policy`, deleting the TOML key, re-adding over-broad `*.md`/`docs/**`/`.gitignore`/`LICENSE*`/`.githooks/*allowlist*.txt`, dropping any exact inert entry (incl. `docs/plans/*-ledger.md`), or emptying the inert set |
| `test_real_policy_maps_guard_data_files_to_reader_packages` | deleting the guard-data `[[non_go_mappings]]` entry, dropping any of the seven exact data paths, or dropping either owner (`internal/serve/ops/verify`, `internal/serve/ops/verify/static`); also asserts `.githooks/pre-push` and `.githooks/check_file_size.sh` are NOT matched by the mapping |
| `test_real_policy_allowlist_data_files_not_enumerated_in_always_run` | enumerating guard data files as explicit `always_run` entries (`.txt`/`allowlist` strings would make data-only edits force full — forbidden) |
| `test_under_prefix_trailing_slash_and_dir_itself_semantics` | weakening the trailing-slash / dir-itself branches of `policy.py` `under_prefix` |
| `test_hit_pattern_glob_and_prefix_semantics` | collapsing `policy.py` `hit_pattern`'s prefix-vs-glob dispatch (`if p.endswith("/")` → `under_prefix`, else `glob_match`) to either semantics alone. Each named pattern matches its own path and ONLY that path (incl. `.githooks/pre-push`, asserted absent from the other three patterns), so every branch uniquely matters |

`under_prefix` semantics examined (policy.py): a prefix with a trailing slash
requires descendants (`norm.startswith(p)`); a bare prefix matches the
directory itself or any descendant (`norm == p or norm.startswith(p + "/")`).
`under_prefix` cannot express globs, so `policy.hit_pattern(path, patterns)`
dispatches: trailing-slash entries keep `under_prefix` semantics; all other
entries are `glob_match` repo-path globs (`*` confined to one segment,
`**` recursive). `selector.py`'s always-run guard loop uses `hit_pattern`.

## always_run precision: guard SCRIPTS force full; allowlist DATA does not

`always_run` is precise (each branch uniquely exercised by a test):

| Pattern | Matches | Why |
|---|---|---|
| `.githooks/check_*.sh` | the 13 `check_*.sh` guard scripts | guard logic — edits force full (`test_githooks_guard_script_change_forces_full`, single path `.githooks/check_file_size.sh`) |
| `.githooks/*selftest*` | all `*_selftest.sh` | guard self-tests — edits force full (`test_githooks_selftest_script_change_forces_full`, path `.githooks/custom_selftest.sh` is deliberately NOT a `check_*` name) |
| `.githooks/pre-push` | the pre-push hook only | guard wiring — edits force full (`test_githooks_pre_push_change_forces_full`; the path matches ONLY this entry, not `check_*.sh`, not `*selftest*`) |
| `.github/scripts/` | selector/gate helpers (prefix) | plan/gate code — edits force full |
| `.github/workflows/ci.yml` | the CI workflow | workflow — edits force full |
| `.github/ci-policy.toml` | the policy itself | policy — edits force full |

Guard ratchet DATA files are **not** in `always_run` AND **not inert** (next
section): they are read at runtime by native Go guards, so a data-only edit
selects the reader packages precisely via `[[non_go_mappings]]`.
`.githooks/layer_exceptions.txt` and `layer_test_exceptions.txt` are likewise
mapped (previously they fell into unknown-ownership full — safe but imprecise).

## Root cause 2 (review pass): guard ratchet DATA files DO have Go readers

`.githooks/*allowlist*.txt` had been declared inert with the rationale "guards
run in the checks job in every mode". Re-inspection of the actual verifier
data read contract contradicts this: the Go port reads the files **at
runtime** via `readAllow(root, name)` →
`filepath.Join(root, ".githooks", name)`:

- `internal/serve/ops/verify/static/guards.go:342-343` (`readAllow`), called at
  `guards.go:28` (`dir_entries_allowlist.txt`), `:32`
  (`dir_files_allowlist.txt`), `:36` (`file_size_allowlist.txt`), `:40`
  (`file_size_900_allowlist.txt`);
- `internal/serve/ops/verify/static/pkgnames.go:42`
  (`pkg_names_allowlist.txt`);
- `internal/serve/ops/verify/static/layers.go:96,100`
  (`layer_exceptions.txt`, `layer_test_exceptions.txt`);
- `internal/serve/ops/verify/command_test.go:26,30,152,156` builds the same
  `.githooks` fixture trees (test-time consumer of the directory layout).

Audit command (exact, whole repo, Go files only) and result:

```
git grep -I -n "allowlist.txt" -- "*.go"      (42 lines total: 33 in *_test.go
  files — fixture writes and assertions in internal/serve/ops/verify — and
  9 non-test: the readAllow call sites / ratchet comments in
  internal/serve/ops/verify/static/{guards.go,pkgnames.go,layers.go}, plus
  one comment in internal/agent/agent_tool.go:280)
git grep -I -n "readAllow(root" -- "*.go"     (11 lines total: 3 in *_test.go
  files — guards_test.go:176,294,300 — and 8 non-test: 7 production call
  sites (guards.go:28,32,36,40; layers.go:96,100; pkgnames.go:42) plus the
  function definition guards.go:342)
```

Fix: `.githooks/*allowlist*.txt` removed from `inert_patterns`; a new
`[[non_go_mappings]]` entry maps the **seven exact data paths** to owners
`["internal/serve/ops/verify", "internal/serve/ops/verify/static"]`.
Production mapping ⇒ owner + reverse-dependency closure, tier1, never
unknown-ownership full, never always_run. (Reverse dependency found by import
grep: `internal/serve/cmd/cli/root.go` imports
`internal/serve/ops/verify`; the closure is computed from the live
`go list` graph at plan time, not enumerated here.)

Tests:

| Test | Reversion it catches |
|---|---|
| `test_githooks_allowlist_data_edit_selects_reader_packages_and_reverse_deps` | deleting the guard-data mapping (edit would return to unknown ownership → full, forbidden), re-marking the data inert (readers dropped from selection), over-widening `always_run` to blanket `.githooks/` (full again), or losing `golist.reverse_closure` (reverse dep `internal/serve/cmd/cli` not selected). Asserts tier1, both reader packages + reverse dep selected, unrelated leaf NOT selected, no unknown/always-run fallback |

## Root cause 3 (review pass): inert matching could skip Go files

Two defects fixed:

1. `selector.py` `_owner_changes` ran `pol.is_inert(path)` **before** Go
   ownership classification, so ANY changed path matching an inert pattern was
   skipped — including `.go` files. A root Go test named
   `LICENSE_probe_test.go` matched the retained `LICENSE*` pattern and was
   silently dropped: its owning package lost selection and verification was
   reduced with no fallback reason.
2. `LICENSE*` was over-broad even for non-Go files (matched `LICENSE.md`,
   `LICENSE-<anything>`). The repo's only legal file is root `LICENSE.md`,
   which has no Go reader, but the glob shape itself is unsafe.

Fixes:

- `policy.is_inert` now returns `False` for any path ending in `.go`
  (defense in depth at the policy layer).
- `selector.py` `_owner_changes` checks inert **only after** embed-file,
  testdata, and `non_go_mappings` evidence (so an inert-patterned file that a
  Go package embeds or that lives under `testdata/` is still mapped, not
  skipped), and never for `.go` paths (is_inert guard above).
- `LICENSE*` replaced with the exact entry `LICENSE` (matches only a
  repo-root file literally named `LICENSE`; can never match a Go filename).

Tests:

| Test | Reversion it catches |
|---|---|
| `test_root_go_test_with_inert_prefix_filename_is_go_owned` | deleting `policy.is_inert`'s `endswith(".go")` guard or re-widening the inert entry to `LICENSE*`: the root Go test change must select the root package (test-only) and stay tier1 |
| `test_inert_ledger_patterns_are_segment_confined` | `glob_match` losing its `*`-within-segment rule for `inert_patterns` (`docs/plans/*-ledger.md` must not cross `/`); also pins `LICENSE` exactness (`LICENSE.md` and `LICENSE_probe_test.go` are NOT inert) |

## Inert set (final, reader-audited): five patterns

Retained inert patterns, each with an exact whole-repo Go-file grep and result
(run in this worktree, `git grep -I ... -- "*.go"`; comment-only references do
not count as readers):

| Pattern | Exact audit command | Result | Why safe |
|---|---|---|---|
| `docs/plans/*-ledger.tsv` | `git grep -I -l "docs/plans" -- "*.go"` | 126 Go files containing documentation/comment or message references; the separate path-read grep found no `docs/plans` reader; read-path check `git grep -I -n -E "\"docs\", \"plans\"|ReadFile\(.*, \"docs" -- "*.go"` → 1 hit, and it is `docs/api/cli.md` (`api_docs_lint_test.go:15`, deliberately non-inert), zero hits for `docs/plans` | plan bookkeeping tables; `*` confined to one segment |
| `docs/plans/*-ledger.md` | same two commands as above | same result: zero Go readers of any `docs/plans` path (the 14 files that both do file I/O and mention `docs/plans` were inspected; every mention is a comment, e.g. `deploy.go:26`, `sdk/sdk_boundary_test.go`) | plan ledgers incl. THIS file; narrowly `docs/plans/*-ledger.md`, NOT `docs/**` |
| `.editorconfig` | `git grep -I -l -i "editorconfig" -- "*.go"` | 0 files | editor-only |
| `renovate.json` | `git grep -I -l -i "renovate" -- "*.go"` | 0 files | dependency-bot config |
| `LICENSE` (exact) | `git grep -I -l "LICENSE" -- "*.go"` | 1 file: `internal/kit/text/ktavcodec/conformance_test.go:174` checks a `LICENSE-` NAME PREFIX of files it enumerates in its own testdata — it never reads a root `LICENSE` | legal text; exact name cannot match Go filenames |

Deliberately NOT inert (Go readers; edits keep the unknown-ownership full
fallback):

| Path | Reader evidence |
|---|---|
| `README.md` | `internal/serve/cmd/sessions/sessions_help_text_test.go:116` (`os.ReadFile("../../../../README.md")`); `sessions_operator_help_contract_test.go:64` (same read) |
| `docs/api/cli.md` | `internal/serve/cmd/admin/serverctl/api/api_docs_lint_test.go:15` (`os.ReadFile(filepath.Join(.., "docs", "api", "cli.md"))`) |
| `.gitignore` | read at runtime by `internal/kit/fs/fsext/ls.go:197` and wired into rg ignores by `internal/agent/tools/toolcore/safe.go` |
| `.githooks/*_allowlist.txt`, `.githooks/layer_*exceptions.txt` | `readAllow` runtime readers listed in the previous section; mapped via `[[non_go_mappings]]` |

`.githooks` data files read by the native guards are NOT treated as
inert-by-virtue-of-workflow-timing anywhere in the policy anymore.

Unknown-file fallback preserved: anything not Go, not mapped by
`non_go_mappings`, and not inert still sets `unknown` → full fallback
(`test_unknown_new_non_inert_file_still_forces_full`,
`test_readme_and_api_docs_changes_still_force_full`,
`test_gitignore_change_still_forces_full`).

SelectionTests keeps its synthetic graph fixture but loads the REAL
production policy into `self.real_pol` (path derived from `__file__`, no
machine paths); the guard/data/inert acceptance tests run against it so a
`.github/ci-policy.toml` regression fails in selection tests too.

SelectionTests:

| Test | Reversion it catches |
|---|---|
| `test_inert_change_is_neither_unknown_nor_full` | deleting `elif pol.is_inert(path, polobj): continue` in `ci_plan/selector.py` `_owner_changes`, or dropping/emptying any entry of the REAL loaded `inert_patterns` (changes a ledger `.tsv`, THIS lane's `docs/plans/2026-12-06-cipolicy-ledger.md`, `renovate.json`, exact `LICENSE`, `.editorconfig`; must stay tier1 with zero fallbacks). The guard data `.txt` files were REMOVED from this test — they are mapped now, not inert |
| `test_inert_change_alongside_leaf_go_change_selects_owner_and_reverse_deps` | an over-broad inert skip that swallows non-inert files, and `golist.reverse_closure` losing reverse deps. Runs the REAL loaded policy: changes `docs/plans/2026-12-06-cipolicy-ledger.md` + `internal/ui/widget.go`, must select `internal/ui` + `internal/ui-cli` while staying tier1 |
| `test_readme_and_api_docs_changes_still_force_full` | re-adding `*.md` / `docs/**` inert patterns; README.md and docs/api/cli.md are each asserted INDEPENDENTLY (one inert-ing cannot mask the other), `.gitignore` omitted from this test |
| `test_gitignore_change_still_forces_full` | adding `.gitignore` to `inert_patterns` (runtime reader `internal/kit/fs/fsext/ls.go:197`) |
| `test_unknown_new_non_inert_file_still_forces_full` | regressing the unknown-ownership branch (`e = entry(fdir); e.unknown = True` in `_owner_changes`) or the `unknown ownership` fallback in `plan()` |

## Guard finding: guards already run in every mode — no workflow or gate change made

Evidence (read-only inspection; no workflow edit):

- `.github/workflows/ci.yml:125-127` — the `checks` job's `if:` runs in
  **both tier1 and full** modes on every non-label event.
- `.github/workflows/ci.yml` guard steps ~164-215 (ASCII sql guard, stale-slot,
  db-release pairing, file-size ratchet, dir-entries, package-name, dir-files,
  file-size-900, layer guard, plus self-tests) gated only on
  `if: runner.os == 'Linux'` — not on plan mode.
- `.github/scripts/ci_gate_decide.py` — `prepare_cli` exports
  `"heavy_allowed": True` unconditionally; no cheap-plan bypass.

Note: with the runtime `readAllow` readers mapped, tier1 now also runs the
reader packages' Go tests (`internal/serve/ops/verify{,/static}`) on guard
data edits — stronger than the previous "guards run in checks only" argument.

## Risk (honest)

- If a future Go reader of an inert-matched path appears (e.g. a test reading a
  `docs/plans/*-ledger.md`), planning would silently skip that edit. This is
  residual by design; mitigations: the exact-set inert pin
  (`test_real_policy_loads_top_level_inert_patterns`), the explicit not-inert
  table above, and the requirement to re-run the audit greps in this ledger
  before adding any new inert pattern.
- Mapping the guard data marks those edits *production*, so the reverse-dep
  closure is computed over the live graph; a future new importer of
  `internal/serve/ops/verify` is picked up automatically (no hardcoded list).
- `.githooks/*selftest*` overlaps `.githooks/check_*.sh`; `hit_pattern`
  returns the first match, which is fine (both are always-run).
- TOML placement bugs can recur if a new top-level key is appended below
  `non_go_mappings`; the real-policy tests fail loudly if keys drift.

## Before / after expected plans (four example change sets)

1. **Ledger only: `docs/plans/2026-12-06-cipolicy-ledger.md` edited**
   - Before this task: `mode=full` — `[unknown ownership:
     docs/plans/2026-12-06-cipolicy-ledger.md]`.
   - After: `mode=tier1`, no fallbacks, no packages selected (inert,
     `docs/plans/*-ledger.md`; reader-audited above).

2. **One ratchet row appended to `.githooks/dir_entries_allowlist.txt` + one
   leaf Go change under `internal/agent/runtime/...`** (e.g.
   `internal/agent/runtime/wakectl/wake_component.go` — verified to exist in
   the worktree)
   - Before this task: `mode=full` — `[unknown ownership:
     .githooks/dir_entries_allowlist.txt]` (unmapped data file).
   - After: the ratchet row no longer adds `unknown ownership`; the plan is
     decided by the Go change exactly as before. linux selection =
     `internal/serve/ops/verify`, `internal/serve/ops/verify/static`, their
     reverse deps (currently `internal/serve/cmd/cli`), plus the Go package
     and its reverse deps. Corrected by review: `wakectl` feeds
     `internal/agent`, then `internal/app` and its importers, so its reverse
     closure exceeds `fanout_max_packages = 25` and the Go change alone
     promotes the plan to `full` (and `internal/agent` is a race root, which
     also requires native lanes). The policy change does NOT lower the cost
     of a change in such a core package; it lowers it only for a leaf Go
     package whose reverse closure stays under the cap (then `tier1`).

3. **`.githooks/check_dir_entries.sh` edited**
   - Before this task (original TOML): `mode=full` — `[unknown ownership:
     .githooks/check_dir_entries.sh]`; always_run parsed empty, so no
     always-run reason.
   - After: `mode=full` with BOTH reasons (corrected by review):
     `[unknown ownership: .githooks/check_dir_entries.sh]` (the script is not
     Go, not mapped and not inert) and `[always-run guard files changed:
     .githooks/check_dir_entries.sh]` (matches `.githooks/check_*.sh`).
   - Known limit, stated rather than hidden: `ratchet_sync.py` rewrites the
     pinned counts inside `.githooks/*_selftest.sh`; those files match
     `.githooks/*selftest*`, so a sprint pull request that moves a ratchet
     row and re-pins a selftest still plans `full`. Only ratchet DATA edits
     alone (the `*_allowlist.txt` rows) are cheap.

4. **Unknown `tools/newtool/x.py` added**
   - Before and after: `mode=full` — `[unknown ownership:
     tools/newtool/x.py]`; unchanged, the conservative fallback stays
     (`test_unknown_new_non_inert_file_still_forces_full`).

## Verification run

```
python -X utf8 -I -m unittest discover -s .github/scripts -p test_ci_plan.py
  → Ran 38 tests … OK
python -X utf8 -I -m unittest discover -s .github/scripts -p test_ci_gate_decide.py
  → Ran 27 tests … OK
```
