# Sprint 0 acceptance (task Z) — 2026-12-06

Acceptance by the three numbers of `docs/plans/2026-11-15-sprint0-plan.md` section 10.4. Observed means a tool result in this session; everything else is marked.

## 1. The three numbers

| Number | Plan target (10.4) | Observed on `main` `7aeb42c76` | Verdict |
|---|---|---|---|
| M1: files over the 10-source / 10-child-directory rule (`check_dir_entries.sh`) | 17, one temporary row `internal/agent 17` | `1 allowlisted over the limits (total excess 17)`; the only row of `.githooks/dir_entries_allowlist.txt` is `internal/agent 17` (27 root sources of the agent core) | met, with the temporary row |
| M2: excess over 21 files with tests (`check_dir_files.sh`) | 1287 with temporary rows | `20 allowlisted over 21, max 21`; summing `count - 21` over the 20 rows gives 1287 (largest row 555) | met, with temporary rows |
| M3: CI cost of a typical sprint pull request | before and after the policy change | before: 16 of 16 retained plans `mode=full`, 55 to 111 minutes (`docs/reports/2026-12-05-m3-ci-cost.md`); after: see section 2 | NOT met: 0 of 10 replayed pull requests leave `full` |

M1 went from 27 (2026-12-05 start) to 17 and M2 from 1297 to 1287 during the last two days; the agent core stays at 27 files by decision (rule V11, task #244 for sprint 1).

## 2. M3 after the policy change (offline replay, observed)

Method: `go list -deps -test -json ./...` for linux, darwin and windows was taken once from `main`; the planner of commit `64cdf7f74` (before) and the planner and policy of `main` (after, pull request #601) were then run on the first-parent range of each of the ten pull requests merged since 2026-12-05 (#594 to #603), with the same graphs. Limit: the graph is the one of `main`, not of each historical head, so package counts are approximate; modes and reasons come from the changed-file lists and are exact.

| PR | before (old planner) | after (new planner) | Real reason after |
|---|---|---|---|
| #594 finalwiring | full, unknown ownership (ratchet data, ledgers) | full | `selector full patterns changed`: a `*_windows_test.go` file |
| #595 providers | full, unknown ownership | full | fan-out 84 > 25 packages |
| #596 mltracker | full, unknown ownership (ledger only) | full | fan-out 101 > 25 |
| #597 appbuild2 | full, unknown ownership | full | fan-out 62 > 25 |
| #598 mcp fold | full, unknown ownership | full | unknown ownership: `.githooks/*selftest.sh` (re-pinned counts), `docs/mcp-invariants.md`, `docs/settings-lock.md` |
| #599 machinelock | full, unknown ownership (ledger only) | full | fan-out 101 > 25 |
| #600 appone | full, unknown ownership | full | unknown ownership: `.githooks/check_dir_entries_selftest.sh` |
| #601 cipolicy | full | full | guard files changed (by design) |
| #602 weblten | full, unknown ownership | full | unknown ownership: `web/tests/*.spec.ts`, `tools/mutation/README.md`, `.githooks/check_stale_model_slots.sh`, `.githooks/check_file_size_selftest.sh` |
| #603 docsg | full, unknown ownership | full | unknown ownership: `README.md`, `docs/*.md` |

Reading: the policy fix removed a wrong reason (ledger and ratchet-data files were reported as unknown) but changed no outcome. Three kinds of cause remain, and none of them is the TOML defect:

1. Fan-out above 25 packages (4 of 10: #595, #596, #597, #599): the pull request changes a package that many packages import. Observed experiment: with the cap lifted to 400 packages and ratio 0.99, those four become `tier1` and the number of selected package entries drops from 412, 446, 368, 446 to 252, 303, 186, 303 (about 40 to 60 percent fewer, summed over the three operating systems); that is a candidate saving, not a measured time saving, and it removes a safety net, so it is the operator's decision.
2. Files outside Go that the policy does not know (4 of 10: #598, #600, #602, #603): guard selftests (which the sprint re-pins on every ratchet change and which `always_run` correctly treats as guard logic), web specs, tool documents, `README.md` and `docs/*.md` (some are read by Go tests, so they were left non-inert on purpose).
3. A by-design full (2 of 10): guard files (#601) and a Windows test file name pattern (#594).

Honest summary: sprint pull requests are dominated by fan-out and by guard-selftest edits, so the sprint's own PR stream will keep planning `full` with the current policy. A real saving needs a second, separately decided step (see section 4).

## 3. Full CI on `main`

Run `47644402164` in the fork `rmyva/rush` (workflow_dispatch, `full=true`, branch `validation/accept-z-0612`) on the exact commit `7aeb42c76`: green. 22 jobs success, 3 skipped (`cancel-full-on-unlabel`, `security / dependency-review`, `tests / test-native`), head verified as `7aeb42c763751f4b59a91c037eb234ef23330692`, wall clock 55 minutes (created 11:33Z, updated 12:28Z). Note: this is a `full=true` dispatch, so it measures the full mode only; it says nothing about a cheaper mode.

## 4. Decisions for the operator (not taken by the orchestrator)

1. M3: accept the finding (policy fixed, outcome unchanged), or open a second step: (a) raise `fanout_max_packages` or make it graduated (changes what a core-package pull request verifies), (b) classify `web/tests/*`, `tools/**` and the non-API `docs/*.md` after a reader audit, (c) stop re-pinning counts inside `.githooks/*selftest*` (a guard redesign).
2. Start of sprint 1 (task #244, design only: map of splitting `*coordinator` and `*sessionAgent` by state ownership).
3. Commit of the plan edit, `docs/reports/`, the root-tests inventory and the old checkpoints (all uncommitted in the main folder).
4. Dependabot #552 and #478 (versions are not raised without the operator).
