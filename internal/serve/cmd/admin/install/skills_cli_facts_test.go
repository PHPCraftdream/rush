package install

// Pins the corrected CLI-fact statements and the current-CLI additions in the
// editable command sources so a regression turns red. Every pinned string was
// audited against the CLI implementation (2026-12-06 skills ledger,
// docs/plans/2026-12-06-skills-ledger.md):
//   - `rush sessions fork <id> --cwd <path>` IS valid: --cwd is an inherited
//     root persistent flag (cli/root.go) and the fork writes the new session
//     into the invoking process's workspace (session service ForkSessionTx);
//   - `rush sessions truncate` does not exist; reset/delete do
//     (sessions_reset.go, sessions_delete.go);
//   - genericity: no private task IDs, project-internal source paths, or
//     user-config-only model names may appear in the installed sources
//     (task 371, docs/sessions-compact.md, internal/agent/... paths,
//     `sh`/`oh`/`fm` agent ids, web/dist/.gitkeep all removed 2026-12-06);
//   - additions: roles.go (custom roles), verify/command.go + verify.go
//     ("all seven guards passed"), diag/ps.go, diag/logs_summary.go,
//     queuecmd/batch_cli.go Long texts, settings/lock.go + the
//     ErrSettingsLocked refusal pinned in
//     internal/serve/cmd/cli/command_journal_fallback_test.go.
//   - 2026-12-07 corrections: `rush run --worktree` rejects --cwd but
//     accepts --data-dir (explicit data-dir overrides the isolated per-
//     session store); the fallback no longer mandates an unconditional
//     same-session retry (caller/operator authorization + safe-resume rules
//     govern) and a `RESUME AT: unknown` refusal arms no timed cron; the
//     batch row distinguishes the owner agent's batch_add tool from the
//     standalone CLI; `rush lock` non-interactive use needs `--yes`.

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/PHPCraftdream/rush/internal/serve/cmd/admin/install/targets"
)

func TestSkillSourcesDoNotInventStaleCLIFacts(t *testing.T) {
	rushBody, err := loadSkillBody(t, "claude_slash_command")
	require.NoError(t, err)
	require.Contains(t, rushBody, "`rush sessions fork <id> --cwd <path>` (optionally `--session <new-id>`) to continue there",
		"--cwd is a valid inherited root flag for sessions fork")
	require.Contains(t, rushBody, "Output truncation and `sessions reset`/`delete` are not context compaction",
		"there is no `rush sessions truncate` command")
	require.Contains(t, rushBody, "See the CLI help for `rush sessions compact`",
		"compaction pointer is generic, not a private repo docs link")
	require.NotContains(t, rushBody, "task 371",
		"no private task IDs in installed sources")
	require.NotContains(t, rushBody, "docs/sessions-compact.md",
		"no private repo doc paths in installed sources")

	wrushBody, err := loadSkillBody(t, "claude_wrush_command")
	require.NoError(t, err)
	require.Contains(t, wrushBody, "`rush sessions fork <id> --cwd <path>` (optionally `--session <new-id>`) to continue elsewhere",
		"--cwd is a valid inherited root flag for sessions fork")
	// --worktree lane flag compatibility (run_worktree.go): the worktree
	// defines the working directory, so --cwd is refused, but an explicit
	// --data-dir is NOT refused and overrides the per-session isolated store.
	require.Contains(t, wrushBody, "is incompatible with `--cwd` (the worktree defines the working directory",
		"--worktree rejects --cwd")
	require.Contains(t, wrushBody, "`--data-dir` is not refused — an explicit `--data-dir` overrides `--isolated-store`'s per-session store",
		"--worktree accepts --data-dir; explicit data-dir overrides the isolated store")

	fallbackBody, err := loadSkillBody(t, "claude_crush_fallback_command")
	require.NoError(t, err)
	require.Contains(t, fallbackBody, "Rush's peak-hours guidance (`PeakHoursGuidance`) for top-level refusal",
		"peak-hours full-guidance shape and top-level refusal meaning must stay")
	require.NotContains(t, fallbackBody, "internal/agent/",
		"installed command sources must not reference private repo source paths")
	require.NotContains(t, fallbackBody, "(e.g. `sh`, `oh`, `fm`)",
		"installed command sources must not name private local Agent type ids")
	require.NotContains(t, fallbackBody, ": sh — armed",
		"marker task example subjects must use a generic <agent>, not a private local Agent type id")
	require.NotContains(t, fallbackBody, ": sh — ACTIVE",
		"marker task example subjects must use a generic <agent>, not a private local Agent type id")
	// The fallback no longer mandates an unconditional same-session retry:
	// recoverable issues are retried only when caller/operator-authorized and
	// permitted by /rush's safe-resume rules.
	require.NotContains(t, fallbackBody, "all of those mean **re-run `rush run` against the same `--session`**, not switch",
		"no unconditional same-session retry mandate for recoverable issues")
	require.Contains(t, fallbackBody, "all of those are recoverable issues, not triggers: switch nothing, and re-run `rush run` against the same `--session` only when caller/operator-authorized",
		"same-session retry is gated on caller/operator authorization and safe-resume rules")
	// Full guidance gives the timestamp shape only when a reopen time is known;
	// with no usable reset time PeakHoursGuidance emits `RESUME AT: unknown`.
	require.Contains(t, fallbackBody, "**Full guidance:** includes `RESUME AT:` with a local date-time and RFC3339 timestamp when a reopen time is known, or `RESUME AT: unknown` when no usable reset time exists; it also includes `peak-hours window`; emitted by Rush's peak-hours guidance (`PeakHoursGuidance`) for top-level refusal.",
		"full guidance must distinguish known and unknown reopen times")
	require.NotContains(t, fallbackBody, "RESUME AT: (local date-time + RFC3339)",
		"full guidance must not promise a timestamp unconditionally")
	// `RESUME AT: unknown` (or no usable time) means NO timed cron: no
	// CronCreate, no assumed armed cron; only /rush-fallback clear or explicit
	// operator direction resumes rush run in that state.
	require.Contains(t, fallbackBody, "If it says `RESUME AT: unknown` or supplies no usable time, there is no timed resume: set `UNTIL: unknown` and `CRON_JOB_ID: none`, create no cron, and do not assume an active cron already exists",
		"unknown RESUME AT arms no timed cron")
	require.Contains(t, fallbackBody, "Only with a concrete reopen time, create the one-shot auto-revert cron below and save its id as `CRON_JOB_ID`; with no timed resume, skip this step",
		"cron creation is conditional on a concrete reopen time")
	require.Contains(t, fallbackBody, "For `TRIGGER: hard-limit` or peak-hours with no timed resume (no cron), only `/rush-fallback clear` or explicit operator direction — honoring `/rush`'s caller/operator authorization and safe-resume rules — ends this state",
		"no-cron fallbacks end only via clear or explicit operator direction, honoring authorization rules")
	// Hard-limit section itself must agree with the active-state rule: clear OR
	// explicit operator direction under authorization/safe-resume rules.
	require.Contains(t, fallbackBody, "Only `/rush-fallback clear` or explicit operator direction — honoring `/rush`'s caller/operator authorization and safe-resume rules — ends it",
		"hard-limit ending must allow explicit operator direction like the active-state rule")
	require.NotContains(t, fallbackBody, "Only `/rush-fallback clear` ends it",
		"old hard-limit wording contradicted the active-state rule")

	wcrushBody, err := loadSkillBody(t, "claude_wcrush_command")
	require.NoError(t, err)
	require.NotContains(t, wcrushBody, "internal/agent/tools/mcp/init.go",
		"installed command sources must not reference private repo source paths")
	require.Contains(t, wcrushBody, "injecting a lock around a disk read in production code",
		"the revert-check hang warning must stay, generically worded")
	require.NotContains(t, wcrushBody, "web/dist/.gitkeep",
		"installed command sources must not name project-internal files")
	require.Contains(t, wcrushBody, "tracked placeholder/generated files (such as `.gitkeep`)",
		"path-protection principle must stay, generalized")
}

func TestSkillSourcesPinCurrentCLISurface(t *testing.T) {
	rushBody, err := loadSkillBody(t, "claude_slash_command")
	require.NoError(t, err)
	// Custom roles (roles.go; run.go --role accepts an exact configured name).
	require.Contains(t, rushBody, "`rush roles set <name> <provider/model[@effort]>`")
	require.Contains(t, rushBody, "`rush run --role <exact name>`")
	require.Contains(t, rushBody, "never redefine the built-in smart/fast/worker/reviewer slots and grant no permissions")
	// Verify guards (ops/verify/command.go `guards [path]` + --json; verify.go
	// "all seven guards passed").
	require.Contains(t, rushBody, "`rush verify guards [path]` (`--json`) — exactly seven repo guards")
	// Diagnostics (diag/ps.go, diag/logs_summary.go).
	require.Contains(t, rushBody, "`rush ps`")
	require.Contains(t, rushBody, "`rush logs summary` (strictly read-only)")
	// Batch controls (queuecmd/batch_cli.go Long texts): the owner agent's
	// batch_add tool appends to an owned live root or nested parent; the
	// standalone CLI cannot add from a separate process. `rush batch run`
	// remains a distinct synchronous command.
	require.Contains(t, rushBody, "the owner agent appends items with its `batch_add` tool to an owned live batch root or nested parent. Standalone `rush batch add <root-or-parent>` is owner-process-only and cannot add from a separate CLI process",
		"batch guidance must lead with the owner agent tool and explain the standalone CLI limit")
	require.NotContains(t, rushBody, "`rush batch add <root-or-parent>` — owner-process-only",
		"batch guidance must not lead with the unusable standalone CLI")
	require.Contains(t, rushBody, "The argument identifies a root or nested batch parent (not a leaf)")
	require.Contains(t, rushBody, "synchronous and unattended")
	require.Contains(t, rushBody, "an ack confirms acceptance, not termination")
	// Settings lock refusal (settings/lock.go; ErrSettingsLocked refusal text):
	// lock protects settings, non-interactive lock needs --yes, unlock removes.
	require.Contains(t, rushBody, "never bypass, unlock, or work around it; ask the user")
	require.Contains(t, rushBody, "`rush lock <password>` protects settings (non-interactive use needs `--yes`) and `rush unlock <password>` removes it",
		"non-interactive settings lock requires --yes")
	// Stale-result warning (run_worktree.go finish keeps the prior .out when
	// this run's stdout is empty; checked capture is invocation-owned evidence).
	require.Contains(t, rushBody, "--check-capture <attempt.out>", "strict capture mode must be documented")
	require.Contains(t, rushBody, "freshness is unverified", "capture bytes do not prove latest invocation")
	require.Contains(t, rushBody,
		"does not replace the session's `.out` when this run's stdout is empty, so `rush result` may show the previous envelope",
		"--worktree runs with empty stdout keep the previous envelope in place")
}

func loadSkillBody(t *testing.T, name string) (string, error) {
	t.Helper()
	_, body, err := targets.LoadSkillSource(name, targets.SkillTargetClaude)
	return strings.Join(strings.Fields(body), " "), err
}
