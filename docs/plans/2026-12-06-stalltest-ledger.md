# stalltest ledger — task #249 lane stalltest, phase 1 (2026-12-06)

All paths repository-relative. Scope strictly `internal/app/appbatch/finalization_wiring_test.go` (new) and this ledger. No git writes, no `go test` (deferred to phase 2), no network, no sibling-lane/go.mod/go.sum edits. Every Go command ran serialized through the user's shared lock shim (absolute shim path intentionally not recorded here); none ran concurrently. See §6 for wrapper-compliance details (one intermediate pass deviated from the required full wrapper form).

## 1. Scope

- Created `internal/app/appbatch/finalization_wiring_test.go` (package `appbatch`): three tests pinning `TurnStallCallTimeout` and `ApplyTurnStallCallTimeout`:
  - `TestTurnStallCallTimeoutResolvesDefault` — nil `*config.Options`, zero-value `config.Options{}`, explicit `TurnStallTimeoutSeconds: 0`, and negative (`-5`) all resolve to `30 * time.Minute`.
  - `TestTurnStallCallTimeoutPositiveOverrideSeconds` — `TurnStallTimeoutSeconds: 45` → `45 * time.Second`; `5400` → `90 * time.Minute` (field is seconds).
  - `TestApplyTurnStallCallTimeoutAssignsCallOptions` — resolved duration is assigned to `agent.CallOptions.TurnStallTimeout` for both nil-options (default) and positive-override inputs.
- Modified `docs/plans/2026-12-06-stalltest-ledger.md` (this file).

## 2. Counts after (ls evidence)

- `ls internal/app/appbatch` → 9 directory entries; 9 direct `.go` files, of which 1 is a `_test.go`. The initial `ls internal/app/appbatch` output before creating the test showed these 8 existing files: `cli.go`, `cutover.go`, `fault.go`, `finalization_wiring.go`, `install.go`, `maintenance.go`, `runtime.go`, `timeout_wake.go`; final verification observed 9 direct `.go` files total and one `_test.go` (plus the new `finalization_wiring_test.go`).
- `ls internal/app` → 231 direct `.go` files; 237 directory entries (files+dirs). `internal/app` is in the dir-files ratchet (`internal/app 231`).
- `ls internal/app/apprun` → 13 direct `.go` files; 13 directory entries.
- `.githooks/dir_files_allowlist.txt`: no entry for `internal/app/appbatch` (not in the ratchet).
- Direct package importers of `internal/app/appbatch` (`git grep -l "app/appbatch" -- '*.go'` excluding testdata, dirs deduped): exactly 2 Go packages — `internal/app` and `internal/app/apprun` (unchanged).

## 3. Exports / moves / conversions

- Exports: none added. No old-name mapping (task adds tests only, no symbol moved or renamed).
- Moves/conversions: none.
- Candidate retention/blocking names: none observed (no conflicting `TurnStallCallTimeout`/`ApplyTurnStallCallTimeout` definitions found outside `internal/app/appbatch/finalization_wiring.go:220,228` and the root thin forwarders `applyTurnStallCallTimeout`/`turnStallCallTimeout` in `internal/app/app_run_setup.go:806-814`).

## 4. Implementation facts pinned (read from source, not assumed)

- `internal/app/appbatch/finalization_wiring.go:220-225`: `TurnStallCallTimeout(opts *config.Options) time.Duration` returns `30 * time.Minute` when `opts == nil || opts.TurnStallTimeoutSeconds <= 0`, else `time.Duration(opts.TurnStallTimeoutSeconds) * time.Second`.
- `finalization_wiring.go:228-230`: `ApplyTurnStallCallTimeout` sets `call.TurnStallTimeout` (field on `agent.CallOptions`, seconds-based resolution).
- Option field: `config.Options.TurnStallTimeoutSeconds int` at `internal/config/model/config_mcp.go:327` (json `turn_stall_timeout_seconds`, documented 30-minute default).

## 5. Existing guard tests (searched)

- `git grep` for `TurnStallCallTimeout`/`ApplyTurnStallCallTimeout`/`applyTurnStallCallTimeout` across all `*_test.go`: **no matches** → the appbatch resolver/applier were previously **UNGUARDED** by any test.
- Related but non-guarding pre-existing tests (agent-level stall clock/policy, not the config→duration resolution): `internal/agent/turn_stall_policy_test.go`, `internal/agent/turn_stall_zero_timeout_test.go` (`TestTurnStallReasoningDeltaHookLeavesProgressPinned`), `internal/agent/agent_turn_stall_retry_test.go`, `internal/agent/agent_empty_reasoning_replay_test.go`, `internal/agent/runtime/exec/drainctl/turn_stall_test.go`, `internal/app/app_run_stall_exit_test.go`, `internal/app/app_run_reviewer_stall_test.go`. None assert the 30-minute default or the seconds conversion of `TurnStallCallTimeout`.

## 6. Formatter / build / vet commands and exit codes

### 6a. Compliant initial phase-1 pass (full required wrapper)

The initial phase-1 commands used the full required wrapper: `capm 2g bash <shim> env GOMEMLIMIT=700MiB go ...` (shim path intentionally not recorded; no machine paths). All observed exits 0:

| command (each via the full required wrapper: `capm 2g bash <shim> env GOMEMLIMIT=700MiB` before `go ...`) | exit |
|---|---|
| `go run mvdan.cc/gofumpt@v0.9.1 -w internal/app/appbatch/finalization_wiring_test.go` | 0 |
| `go run golang.org/x/tools/cmd/goimports@latest -l internal/app/appbatch/finalization_wiring_test.go` (no output) | 0 |
| `GOOS=linux go build ./internal/app/appbatch` | 0 |
| `GOOS=darwin go build ./internal/app/appbatch` | 0 |
| `GOOS=windows go build ./internal/app/appbatch` | 0 |
| `GOOS=linux go vet ./internal/app/appbatch` | 0 |
| `GOOS=darwin go vet ./internal/app/appbatch` | 0 |
| `GOOS=windows go vet ./internal/app/appbatch` | 0 |
| `GOOS=linux go build ./internal/app` | 0 |
| `GOOS=darwin go build ./internal/app` | 0 |
| `GOOS=windows go build ./internal/app` | 0 |
| `GOOS=linux go build ./internal/app/apprun` | 0 |
| `GOOS=darwin go build ./internal/app/apprun` | 0 |
| `GOOS=windows go build ./internal/app/apprun` | 0 |
| `go vet ./internal/app` (native GOOS, type-checks its test files) | 0 |
| `go vet ./internal/app/apprun` (native GOOS, type-checks its test files) | 0 |

gofumpt rewrote the file in place (content unchanged); goimports printed nothing.

(The appbatch GOOS `go vet` runs type-check the new test file for all three GOOS. One intermediate attempt passed a GOOS as a positional build argument (`go build linux ...`) and failed with exit 1, `package linux is not in std`; corrected to `GOOS=<goos> env` form and re-run — recorded for accuracy.)

### 6b. Process deviation: one noncompliant delegated pass (comment-only edit)

After the comment-only edit to the test file, one delegated verification pass ran formatting/import checks and package builds/vets through `bash <shim>` only — **without** the required `capm 2g` and `env GOMEMLIMIT=700MiB` prefix. All its reported exits were 0, but the exact requested command form was not met. This pass is recorded as a process deviation; its results are not treated as compliant verification.

### 6c. Compliant final verification (full required wrapper, observed)

Subsequently, final formatting/import checks and all required package builds/vets were independently re-run through the full required `capm 2g bash <shim> env GOMEMLIMIT=700MiB go ...` wrapper; observed exit 0 for every command (same command list as §6a, re-run on the post-edit file). Only this pass and §6a count as compliant verification.

## 7. Requested revert checks (analysis only — NOT executed)

1. **Default 30 → 20 minutes** in `TurnStallCallTimeout`: this manifests as the nil-options default assertion failing first — `require.Equal(t, 30*time.Minute, TurnStallCallTimeout(nil))` in `TestTurnStallCallTimeoutResolvesDefault` (20m ≠ 30m); the next three assertions of the same test (zero-value `&config.Options{}`, explicit `0`, `-5`) and the nil-options assertion of `TestApplyTurnStallCallTimeoutAssignsCallOptions` (`ApplyTurnStallCallTimeout(call, nil)` → 30m) fail too. No other test in scope is affected.
2. **Break override conversion/field path** (mistaken `* time.Minute` conversion, e.g. resolve `TurnStallTimeoutSeconds * time.Minute`): the first assertion to fail is `require.Equal(t, 45*time.Second, TurnStallCallTimeout(&config.Options{TurnStallTimeoutSeconds: 45}))` in `TestTurnStallCallTimeoutPositiveOverrideSeconds` — expected `45*time.Second` versus the buggy `45 * time.Minute` (45m). The 5400-second case also fails under a minutes conversion (`5400m` = 90h ≠ 90m), but the 45s assertion trips first; field-ignored variants are caught by the same 45s assertion (45s expected vs 30m).

## 8. Remaining doubts / unverified

- Tests and revert checks were NOT run (analysis only, phase 2); correct behavior and failure analysis are asserted from source reading, not execution.
- The §6b delegated pass did not use the exact requested command form (missing `capm 2g` and `env GOMEMLIMIT=700MiB`); only its §6a/§6c re-runs through the full wrapper count as compliant verification.
- `go vet` for `internal/app`/`internal/app/apprun` ran only for the native GOOS (windows), per instructions; cross-GOOS vet for importers was not run.
- goimports ran with `@latest` (network-resolved module version on first fetch if cached elsewhere); the exact resolved version was not captured.
- Whether the shared lock shim serializes against lanes outside this worktree was not verified (no lock-holder inspection was performed; commands were sequential regardless).
