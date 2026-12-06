# WakeSeam Ledger — 2026-12-06 (Task #250, phase 1)

## Scope and truthfulness
- Production code: NO production files were changed. Only `internal/agent/runtime/wakectl/wake_scheduler_test.go` was modified; `docs/plans/2026-12-06-wakeseam-ledger.md` is new.
- No moves, no export changes, no conversions, no candidate lists.
- The suspected "missing seam" already existed: unexported `now`/`after` fields on `Scheduler`, wired in `buildScheduler`; production `SetWakeScheduleStore` passes `time.Now, time.After`. No coordinator wiring was needed; the deterministic overdue test works against the existing seam.

## Touched files and counts (measured with `ls`/`wc -l`)
- Root directory `internal/agent/runtime/wakectl/`: 13 direct entries and no subdirectory (corrected by the orchestrator) (measured with `ls`). One modified: `wake_scheduler_test.go`, now 613 lines (was 530; under the 880 cap).
- Root directory `docs/plans/`: 225 direct entries, 3 direct subdirectories (measured with `ls` after adding this ledger; the pre-change count was never independently measured in this session, so it is UNVERIFIED).
- Receiving package root `internal/agent/`: 563 direct entries, 555 direct Go files, 8 direct subdirectories (measured with `ls`). No file touched.
- `git grep -l "runtime/wakectl"` found 4 importer Go files — that is the importer-file count, not the total package file count.

## Test added (existing file extended; no new test file)
- `TestWakeScheduler_OverdueOnceImmediateArmOnStart` in `wake_scheduler_test.go`: once schedule created 10s in the future of the fixture clock, clock advanced 30s past the deadline BEFORE start, scheduler started with injected clock; test `after` delivers immediately (pre-filled buffered channel) for zero-duration arms and records every arm. Asserts: first arm is exactly 0; owner `sess-1` woken once; exactly one durable `wake_fired` notice whose text contains the exact schedule ID; post-fire re-arm lands on the idle cap (`wakeSchedulerMaxWait`) as the sync point; a later tick produces no duplicate notice and no second wake. All pre-existing assertions/comments left intact.
- Proposed revert-check documented in a test comment but NOT performed: make `nextWait` ignore `s.now()` and use `time.Now()`. To keep this decisive regardless of the real clock, the test sets its fixture base to `time.Now().Add(time.Hour)` before creating the schedule; the due time is then clearly in the FUTURE relative to `time.Now()` (about 1h10m away), so a reverted `nextWait` would compute a positive wait (likely capped at `wakeSchedulerMaxWait`), failing the decisive assertion `require.Equal(t, time.Duration(0), <-fx.armed, "an overdue schedule must arm the timer at zero")`. (An earlier rationale relying on the fixed 2026-09-30 base was invalid once the real clock passed it and was corrected.)

## Verification (all Go commands via the user's wrapper, exit codes on the same line)
- `gofumpt -w` on the changed file (re-run after the revert-check correction): exit=0.
- `goimports -l` on the changed file (re-run): no output, exit=0.
- `go build ./internal/agent/runtime/wakectl/` GOOS linux (re-run): exit=0.
- `go build` GOOS darwin: exit=0; GOOS windows: exit=0 (both re-run).
- `go vet ./internal/agent/runtime/wakectl/` GOOS linux: exit=0; darwin: exit=0; windows: exit=0 (vet type-checks tests; all re-run).
- Importer package vet: `go vet ./internal/agent/` GOOS linux: exit=0 (re-run).
- Tests: NOT run, per explicit instruction — the new test's runtime behavior (including that the overdue arm is truly 0 and the fire path completes) is therefore UNVERIFIED by execution; it is proven by inspection against the existing harness (`schedFx`, `start`, `armed`, `noticeCount`, `schedule`) used by five sibling tests.
- `check_layers.sh`: not run (not authorized).

## Remaining doubt
- Whether `go test` would pass is UNVERIFIED (prohibited). The zero-arm assertion depends on `nextWait` clamping the negative `next.Sub(s.now())` to 0 — read directly from `wake_scheduler.go` lines 163–171, but not executed.
- The `go vet ./internal/agent/` importer check was run for GOOS linux only; darwin/windows for that package are UNVERIFIED.
