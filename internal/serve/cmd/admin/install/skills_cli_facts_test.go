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
	// Batch controls (queuecmd/batch_cli.go Long texts).
	require.Contains(t, rushBody, "`rush batch add <root-or-parent>` — owner-process-only")
	require.Contains(t, rushBody, "synchronous and unattended")
	require.Contains(t, rushBody, "an ack confirms acceptance, not termination")
	// Settings lock refusal (settings/lock.go; ErrSettingsLocked refusal text).
	require.Contains(t, rushBody, "never bypass, unlock, or work around it; ask the user")
	require.Contains(t, rushBody, "`rush lock <password>` protects settings and `rush unlock <password>` removes it")
	// Stale-result warning (run_worktree.go finish keeps the prior .out when
	// this run's stdout is empty; result.go --history lists archived runs).
	require.Contains(t, rushBody,
		"does not replace the session's `.out` when this run's stdout is empty, so `rush result` may show the previous envelope",
		"--worktree runs with empty stdout keep the previous envelope in place")
}

func loadSkillBody(t *testing.T, name string) (string, error) {
	t.Helper()
	_, body, err := targets.LoadSkillSource(name, targets.SkillTargetClaude)
	return strings.Join(strings.Fields(body), " "), err
}
