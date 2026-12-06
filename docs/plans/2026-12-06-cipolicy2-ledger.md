# 2026-12-06 — cipolicy2: exact-full CI policy ledger

Scope of the change: `.github/ci-policy.toml`, `.github/scripts/**`,
`.github/workflows/ci.yml` (minimal), this ledger. Status: **VERIFIED** (the requested Python unit tests and the ten-range
replay were both executed and verified by the orchestrator; the implementer
itself only ran the replay).

## Baseline behavior (before this change)

The selector promoted to `full` on any of the following fallbacks
(`.github/scripts/ci_plan/selector.py`, pre-edit lines 233–336):

- unknown non-Go file ownership (any unmapped, non-inert non-Go change),
- deleted-owner ambiguity (more than one deleted package dir),
- dependency/toolchain changes (`go.mod`, `go.sum`, `go.work*`, any
  basename containing "toolchain"),
- always-run guard files (`.githooks/check_*.sh`, `*selftest*`,
  `pre-push`, `.github/scripts/`, `ci.yml`, the policy file),
- `selector_full_patterns` hits (`internal/agent/**/*_windows.go`,
  `*_windows_test.go`),
- production changes under `core_prefixes`,
- fan-out count > 25 packages or ratio > 40% of module packages.

Additionally, the gate/adapter (`ci_gate_decide.py`) forced full on:

- every push to `refs/heads/main` (`decide`: "Main push requires full
  validation"), and
- an exact `CI: full` commit-message directive anywhere in a PR range
  (`full-directive` subcommand + `ci.yml` lane step).

Full replaced the Linux package set with the whole module inventory and the
adapter expanded all OS inventories.

What ran on an ordinary run before this change, by lane:

- `checks` job with unit tests, guards, and the global build/vet/lint
  (`.github/workflows/ci.yml` `checks:` job, lines 122–284, unchanged by
  this change): selector/gate/shard unit tests (lines 130–133), the
  always-run `.githooks/check_*.sh` guard + selftest scripts (lines
  169–213), go mod tidy/sqlc/ASCII ratchets, `go build ./...` (line 237–239),
  `go vet ./...` (lines 240–242), and golangci-lint (lines 243–272).
- separate, sibling jobs — NOT steps inside `checks`: `native-lint`
  (`ci.yml` line 285), `ktav-purity` (line 383, calling
  `.github/workflows/ktav-purity.yml` at line 386), and `licenses` (line
  388, calling `.github/workflows/licenses.yml` at line 391); all three are
  `needs: plan` leaves aggregated by the `ci-gate` job (line 422).
- tier1-selected packages via the reusable `tests` workflow
  (`ci.yml` `tests:` job, lines 339–355, calling
  `.github/workflows/ci-tests.yml`) plus selected native legs
  (darwin/windows `test-native`, race, agent), when the plan selected them.
- the `web` job: triggered when `heavy_allowed` and `web_changed` are true
  (`ci.yml` lines 356–382); `web_changed` is computed in
  `ci_gate_decide.py` `prepare_cli` (line 175: `full or any changed path
  starts with "web/"`), running typecheck, lint, unit tests, and build.
- full expansion and full-only jobs: `promote_plan` expands per-OS plans to
  the complete module inventory and configured race roots
  (`ci_gate_decide.py` lines 107–137), and `expected_jobs` adds the
  `windows-full-shards` suite in full mode (`ci_gate_decide.py` lines
  67–104; shards defined in `.github/workflows/ci-tests.yml` line 643,
  calling `ci-windows-shards.yml` at line 645). Line citations here are
  pre-change for behavior that this change alters; workflow line refs for
  unchanged portions remain current.

## Final contract

- **tier1** (default everywhere, including plain pushes to `main`): the
  selected changed packages plus their reverse-dependency closure, per OS,
  however large. Removed full fallbacks: fan-out count/ratio, core
  prefixes, deleted-owner ambiguity, unknown non-Go ownership,
  `selector_full_patterns` hits, and all non-manifest dependency/toolchain
  files. `*_windows.go` / `*_windows_test.go` hits select the affected
  package(s) normally and are routed to the native lanes by the GOOS/GOARCH
  filename check (which now also inspects the stem before a trailing
  `_test`). Exception: the exact package `internal/agent` — the Windows
  native leg skips that package (its Windows coverage lives only in the
  full `windows-full-shards` suite), so Windows-pattern evidence selecting
  exact `internal/agent` promotes to full with reason "native evidence in
  internal/agent needs the full windows agent job"; every other package
  keeps tier1 + native routing. Unknown non-Go files select no Go package and are surfaced in
  `not_run` as "no Go owner". Guard/selftest script changes are tier1 and
  select no Go package; the guards themselves run in the tier1 `checks` job
  of every run (unchanged in `ci.yml`).
- **Static Go reader scan** (`ci_plan/goreader.py`): a changed non-Go file
  with no embed/testdata/`[[non_go_mappings]]` evidence and not inert has
  its normalized repo-relative path AND basename compared against decoded
  Go string-literal values (comments and non-string tokens ignored;
  interpreted and raw strings decoded) of all tracked head-tree `.go`
  files; each exact match selects the literal's package owner plus reverse
  deps. No match → no Go package, tier1. Limits: runtime-composed paths
  missed; data outside Go literals invisible; basename is a documented
  conservative overmatch. Scan scope: tracked head-tree files only, read
  from the checked-out working tree (consistent with the plan's
  checkout-based inputs; `gitinput` now records `head_tree_files` via the
  same `git ls-tree` basis as `base_tree_files`).
- **full — exact causes only**:
  1. CI machinery exactly `.github/workflows/ci.yml`,
     `.github/scripts/`, `.github/ci-policy.toml` (the `always_run` list);
  2. `go.mod` or `go.sum`;
  3. explicit trigger: `workflow_dispatch` with `full=true`, or the
     `full-ci` label on a main-bound PR (`ci.yml` lane step →
     `--force-full` → `promote_plan` full expansion).
  No full on ordinary main pushes; the `CI: full` commit-directive route
  and its `commit_requests_full`/`full_directive_cli` helpers were removed;
  CI machinery is NOT broadened to other workflow files.

## Replay — PRs 594–603

Per-OS graphs generated once each through the operator's lock queue,
sequentially:

```
python -X utf8 -I .github/scripts/ci_plan.py --root . --base <b> --head <h> \
  --go-list-json linux=.rush/tmp/linux.json \
  --go-list-json darwin=.rush/tmp/darwin.json \
  --go-list-json windows=.rush/tmp/windows.json \
  --out .rush/tmp/<pr>-plan.json
```

Per-OS dependency graphs (`linux.json`, `darwin.json`, `windows.json` under
`.rush/tmp/`) were generated once each through the operator-prescribed
sequential lock queue (a `go list -deps -test -json ./...` invocation per
GOOS, run one at a time to bound memory); the generation execution itself is
worker-reported (all three exit 0), while the files were present in this
checkout and were successfully consumed by all ten planner runs below —
verified directly by the orchestrator, which independently re-ran the exact
CLI above for each of the ten ranges and confirmed the resulting modes and
package counts. The ranges were the exact base/head pairs supplied by the
user: each PR's merge commit as head and its first parent as base (PR
numbers map to merge commits 45eb60a93, bf78a755c, 1b8c2da07, b4995c7d4,
00e04ed11, 0dd7bd563, 64cdf7f74, 46f2ca211, 44a4fa11b, 7aeb42c76).

| PR | mode | linux | darwin | windows | native | race | reasons / notes |
|----|------|-------|--------|---------|--------|------|-----------------|
| 594 | tier1 | 66 | 66 | 66 | yes | 5 | no fallbacks |
| 595 | tier1 | 84 | 84 | 84 | yes | 23 | no fallbacks |
| 596 | tier1 | 101 | 101 | 101 | no | 39 | no fallbacks (previously fan-out 101 > 25 → full) |
| 597 | tier1 | 62 | 62 | 62 | yes | 1 | no fallbacks |
| 598 | tier1 | 106 | 106 | 106 | yes | 44 | no fallbacks; 4 unowned non-Go (selftests, docs) |
| 599 | tier1 | 101 | 101 | 101 | yes | 39 | no fallbacks (fan-out alone would have forced full) |
| 600 | tier1 | 62 | 62 | 62 | yes | 1 | no fallbacks |
| 601 | full | 244 | 139 | 139 | yes | 104 | exact cause: CI machinery changed (ci-policy.toml, .github/scripts/*) |
| 602 | tier1 | 164 | 164 | 164 | yes | 72 | no fallbacks; 31 unowned non-Go (guard scripts, web Playwright specs, docs) — corrected from 20 (see replay refresh below) |
| 603 | tier1 | 139 | 139 | 139 | yes | 55 | no fallbacks; 10 unowned non-Go docs |

## Replay refresh — follow-up session (2026-12-06, same worktree)

All ten replay commands were re-run exactly as specified above (same bases/
heads, same pre-existing `.rush/tmp/{linux,darwin,windows}.json` graphs, no
new graphs generated; plans written to `.rush/tmp/cipolicy2-prNNN-exact.json`)
after the follow-up P1/P2 fixes (agent native-Windows promotion, reader-scan
union, gate non-ASCII `changed` parsing). Updated results:

| PR | mode | linux | darwin | windows | native | race | changes vs prior verified table |
|----|------|-------|--------|---------|--------|------|---------------------------------|
| 594 | tier1 | 66 | 66 | 66 | yes | 5 | none |
| 595 | tier1 | 84 | 84 | 84 | yes | 23 | none |
| 596 | tier1 | 101 | 101 | 101 | no | 39 | none |
| 597 | tier1 | 62 | 62 | 62 | yes | 1 | none |
| 598 | tier1 | 106 | 106 | 106 | yes | 44 | none; unowned still 4 |
| 599 | tier1 | 101 | 101 | 101 | yes | 39 | none |
| 600 | tier1 | 62 | 62 | 62 | yes | 1 | none; unowned now 1 (`.githooks/check_dir_entries_selftest.sh`) — same tier1/no-selection outcome as the prior "no fallbacks" note (the prior table did not record 600's unowned detail) |
| 601 | full | 244 | 139 | 139 | yes | 104 | none; same exact cause, fallback list now enumerates the five CI-machinery files (ci-policy.toml, scripts README, policy.py, selector.py, test_ci_plan.py); 4 unowned (the changed machinery files themselves, not_run only) |
| 602 | tier1 | 164 | 164 | 164 | yes | 72 | note correction only: unowned non-Go is 31, not 20 (19 additional web/tests/*.spec.ts Playwright specs counted in the prior note); mode/counts unchanged |
| 603 | tier1 | 139 | 139 | 139 | yes | 55 | none; unowned still 10 |

Analysis of P1-planner-change impact on the replay:

- The agent native-Windows promotion (selector.py exact cause "native
  evidence in internal/agent needs the full windows agent job") did not fire
  on any of the ten ranges: none of the ten change sets touches a
  Windows-pattern .go file whose owner resolves to exact internal/agent, so
  no mode/count moved because of it.
- The reader-scan union (literal evidence now also added for files that
  already have embed/testdata/mapping evidence) produced no observable
  selection delta: every PR's mode, per-OS counts, race count, and
  native-required flag are identical to the prior verified table. Where the
  union added a co-evidence owner, that owner was already selected via its
  own evidence or the reverse-dep closure, so the selected sets are
  unchanged in aggregate.
- The gate `changed` parsing fix (NUL-separated `git diff --name-only -z`,
  UTF-8 byte decode) does not affect the planner replay at all (it lives in
  `ci_gate_decide.py prepare_cli`, not exercised by these runs).

## Backlog (other P2s — explicitly NOT fixed in this session)

- **Weak revert checks**: several existing tests pin behavior via indirect
  assertions (substring/existence checks, mock-heavy paths) rather than
  failing on a precise production-line revert; strengthening each requires
  per-line mutation verification and was deferred.
- **Playwright specs not run by the web job**: `web/tests/*.spec.ts` (31 of
  them appear as unowned non-Go changes in PR 602) are not executed by the
  `ci.yml` `web` job, which runs typecheck/lint/unit/build only; wiring the
  specs into the web job (or an explicit not_run entry per spec) is deferred.

## Follow-up fixes in this session (same scope)

- selector.py: native Windows evidence selecting the exact internal/agent
  package now promotes to full with the exact reason "native evidence in
  internal/agent needs the full windows agent job" (the Windows native leg
  skips exact internal/agent; its Windows coverage lives in the full shard
  suite). Windows-pattern files in other packages keep tier1 + native
  routing. Tests: `test_agent_native_windows_evidence_promotes_to_full`,
  `test_other_package_windows_pattern_stays_tier1_native`;
  `test_windows_pattern_hits_select_owner_natively_not_full` amended to the
  scoped contract.
- selector.py `_owner_changes`: the static Go literal reader scan now runs
  for EVERY non-inert non-Go changed file and is UNIONED with
  embed/testdata/mapping owners (inert still skips). Test:
  `test_embed_and_literal_evidence_select_both_packages`.
- ci_gate_decide.py `prepare_cli`: `changed` now uses NUL-separated
  `git diff --name-only -z` with UTF-8 byte decoding so non-ASCII git paths
  (e.g. `web/src/café.ts`) are never quotePath-quoted or locale-mangled.
  Test: `test_web_changed_non_ascii_path_nul_separated`.


Replay caveats (all disclosed, none fabricated):

- The static Go reader scan reads Go file contents from THIS worktree's
  checkout (today's head), while `head_tree_files`/diffs come from each
  PR's SHAs. For these ten PRs the difference affects only non-Go evidence
  for unmapped files; every PR's mode/fallback set above is driven by the
  changed-path classification and is unaffected except where noted as
  "unowned", which is content-sensitive by design.
- `linux` count 244 vs darwin/windows 139 for PR 601: the selector's full
  expansion covers the whole linux module inventory (including
  OS-conditional variants present only in the linux graph), matching the
  pre-existing full-mode shape that `promote_plan` then normalizes per OS.

## Orchestrator corrections after the second review (2026-12-06)

- Native Windows promotion (reviewer P1): the owner-only check missed GOOS_GOARCH stems and reverse-dependency selection. `selector.py` now promotes to `full` whenever a changed `.go` file carries Windows evidence (`*_windows[_amd64|_arm64|_386|_arm][_test].go` or a `selector_full_patterns` hit, in ANY package) and exact `internal/agent` is in the selected set and present in the Windows graph. Tests: `test_agent_windows_arch_stem_and_child_package_promote_to_full`, `test_windows_file_outside_agent_closure_stays_tier1`; revert check (disable the block) fails the first on both subcases. Planner tests 59/59, gate tests 29/29.
- Replay with the corrected planner (same graphs): #594 is now `full` (a Windows test file changed while exact `internal/agent` is selected by reverse dependency); #595 to #600, #602, #603 stay `tier1`; #601 stays `full` (CI machinery). Eight of ten pull requests plan `tier1`.
- README reader-scan paragraph reworded: the scan is additional evidence unioned with embed, testdata and mapping owners, not a fallback.
- Not fixed, backlog by the review stop rule: the `-z` revert check of the web trigger and the two weak revert checks (guard step, dispatch test) are P2.
