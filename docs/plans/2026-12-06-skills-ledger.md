# Skills lane ledger — CLI-fact audit of the four editable command sources (Task #266, lane skills, 2026-12-06)

Scope honored (all four passes, 1–4): only `internal/serve/cmd/admin/install/claude_slash_command.yaml`,
`claude_crush_fallback_command.yaml`, `claude_wrush_command.md`,
`claude_wcrush_command.md`, tests under `internal/serve/cmd/admin/install/`
that pin those source texts (installer_template_contract_test.go, new
skills_cli_facts_test.go), and this ledger. No other files touched; no git
writes; no binary invocation.

**Build/vet verification (orchestrator-verified, post-ledger pass, BEFORE
this follow-up round):** all six
caller-prescribed build/vet commands were run through the required lock
wrapper and each exited 0: `go build` and `go vet` on the installer package,
on the cli package, and on the repository root. No `go test` was run
(prohibited). Binary help was not used: invoking the built `rush` binary is
agentguard-blocked and was not bypassed; no template rendering was executed
and all rendered output remains UNVERIFIED. These builds predate this follow-up
round's edits (ledger corrections, fixture regeneration) and therefore do
NOT verify them; build/vet for this round remain PENDING (`go test` remains
prohibited and was not run).

**Binary help unavailable:** the caller asked every CLI claim to be audited
against `rush <command> --help`, but the repository-root rush binary
invocation is agentguard-blocked in the parent session. The guard was NOT
bypassed and no `rush --help` text was observed. Every VERIFIED verdict below
instead cites the exact help string or flag/command registration source that
cobra renders help from. Binary help text itself is UNVERIFIED throughout.

Method: every CLI fact in the four sources was checked against
`internal/serve/cmd/run/run_help.go` (canonical `rush run` help), the cobra
registrations under `internal/serve/cmd/` and `internal/serve/ops/verify/`,
and the docs that mirror code. The two testdata `*.original.md` fixtures —
`claude_slash_command.original.md` and
`claude_crush_fallback_command.original.md` — are live-source mirrors, not
frozen snapshots: `TestRushClaudeSourcePreservesOriginalBodyVerbatim`
(targets/multi_cli_convert_test.go) compares the first against the current
`claude_slash_command.yaml` claude output, and
`TestClaudeInit_CreatesFallbackCommand` (claude_init_test.go) compares
installed fallback output byte-for-byte against the second. they were
corrected in the same passes as the source-yaml edits, and no contract test
was deleted (pins were updated, not removed). Equality of both fixtures with
their live sources WAS verified independently: a temporary Python/PyYAML
derivation plus byte comparison confirmed (a) the slash fixture's front-matter
description and body match the current `claude_slash_command.yaml` claude
target output exactly, and (b) the fallback fixture equals the rendered
fallback output plus its final newline exactly — both PASS. The Go equality
tests themselves were NOT run (no `go test`), so test-execution verification
remains outstanding.

## Summary counts

| Category | Count | Items |
|---|---|---|
| STALE (outdated path / nonexistent command or flag) | 2 occurrences across 2 inventory rows, fixed in 2 edits | nonexistent `rush sessions truncate` (1); retired `internal/agent/peak_hours_stop.go` path (1) = 2 stale occurrences. Fix round 1 recategorized the 3 prior fork `--cwd` "invented flag" occurrences to ACCURATE/RESTORED — the flag is real (see fix-round section); those 3 now count under ACCURATE |
| MISSING (verified current CLI facts absent from the guidance) | 7 added statements (6 in pass 2; +1 in fix round 1: the stale-result warning) | custom roles (`rush roles …`), `rush verify guards`, `rush ps`, `rush logs summary`, batch `run/add/stop` semantics, settings-lock refusal behavior, stale-result warning in the `rush result` table row |
| GENERICITY (repository-specific/private reference in an installed source; added in pass 3, same date) | 8 edits/replacements across 3 files (counted as edits, not occurrences — the wcrush `init.go` edit removed the private path and the `lifecycleMu.Lock()` symbol together in a single replacement) | private task id `task 371` (rush yaml ×1); private repo doc link `docs/sessions-compact.md` (rush yaml ×1); concrete local Agent ids `sh`/`oh`/`fm` (fallback ×1, pass 3); concrete local Agent id `sh` in the two pass-4 marker-task example subjects, each generalized to `<agent>` as its own edit (fallback ×2, pass 4); private source path `internal/agent/runtime/policy/usage/quota_peak_hours.go` (fallback ×1, pass 3); private source path `internal/agent/tools/mcp/init.go` + symbol `lifecycleMu.Lock()` removed together (wcrush ×1, pass 3); project-internal file `web/dist/.gitkeep` (wcrush ×1, pass 3) — safety/refusal meaning of each sentence preserved, wording generalized |
| WRONG (assertion contradicting the implementation, beyond the stale items) | 0 | — |
| ACCURATE (audited, Action KEEP) | 45 inventory rows | see inventory below — 42 originally plus the 3 former fork `--cwd` occurrences (rush ×2, wrush ×1) recategorized ACCURATE/RESTORED in fix round 1 |

Aggregate net source-text change across passes 1–4: pass 1 edited the rush
yaml ×3 (truncate sentence, two fork `--cwd` sentences) and wrush ×1 (fork
`--cwd`); pass 2 added six rows to the rush source's flag-mapping table only;
pass 3 edited the rush yaml ×2 (task-371 sentence, sessions-compact link),
fallback ×2 (opening Agent ids, quota-peak-hours path), and wcrush ×2
(`lifecycleMu.Lock()`/`init.go` sentence, `web/dist/.gitkeep`); pass 4 edited
fallback ×2 (the two marker-task example subjects, `sh` → `<agent>`).
Totals: rush yaml edited in passes 1 and 3 (5 edits), wrush edited in pass 1
only (1 edit), fallback edited in passes 3 and 4 (4 edits), wcrush edited in
pass 3 only (2 edits) — wrush was NOT touched by the genericity passes.
Fix round 1 (same date) additionally edited rush yaml ×3 (stale-result
warning sentence; two fork `--cwd` restorations), wrush ×1 (fork `--cwd`
restoration), and recategorized the pass-1 fork verdicts — see the fix-round
section below.

## Changes made — pass 3 (genericity corrections, same date)

Installed sources ship into any project, so no private task IDs,
project-internal source paths, or user-config-only model names. Safety and
refusal meaning preserved in every rewrite; path protections generalized,
not dropped. Machine paths and generic placeholders untouched.

| File | Old (private/concrete) | New (generic, meaning preserved) |
|---|---|---|
| claude_slash_command.yaml (recovery block) | "no task size, including task 371, is guaranteed to fit" | "no task size is guaranteed to fit" |
| claude_slash_command.yaml (compact paragraph) | "See [docs/sessions-compact.md](docs/sessions-compact.md)." | "See the CLI help for `rush sessions compact`." |
| claude_crush_fallback_command.yaml (opening) | "arms local `Agent` type `<agent>` (e.g. `sh`, `oh`, `fm`)" | "arms a configured local `Agent` type `<agent>`" |
| claude_crush_fallback_command.yaml (marker example subjects, pass 4) | `...do not complete): sh — armed...` / `...do not complete): sh — ACTIVE (hard-limit)...` | same subjects with the generic `<agent>` placeholder instead of `sh` — marker schema semantics unchanged |
| claude_crush_fallback_command.yaml (Trigger 1) | "emitted by `internal/agent/runtime/policy/usage/quota_peak_hours.go`'s `PeakHoursGuidance`" | "emitted by Rush's peak-hours guidance (`PeakHoursGuidance`) for top-level refusal" — refusal semantics kept |
| claude_wcrush_command.md (Why paragraph) | "injecting `lifecycleMu.Lock()` around a disk read in `internal/agent/tools/mcp/init.go`" | "injecting a lock around a disk read in production code" — revert-check hang warning kept |
| claude_wcrush_command.md (forbidden files) | "`web/dist/.gitkeep`" | "tracked placeholder/generated files (such as `.gitkeep`), or anything the repo marks do-not-modify" — protection principle generalized, not dropped |

Test updates (pass 3): installer_template_contract_test.go — the one pin on
the task-371 sentence updated; skills_cli_facts_test.go — the
quota_peak_hours.go path pin replaced by a generic `PeakHoursGuidance`
presence pin, plus negative checks for `task 371`, `docs/sessions-compact.md`,
`internal/agent/`, `(e.g. `sh`, `oh`, `fm`)`, `: sh — armed`,
`: sh — ACTIVE`, and `web/dist/.gitkeep`, plus
presence checks for the generalized wording. No stale/missing counts above
were altered.

## Changes made — pass 1 (STALE fixes; the fork `--cwd` row was later REVERSED — see fix round 1)

| File | Old claim | Reality (evidence) | Fix |
|---|---|---|---|
| claude_slash_command.yaml (recovery block) | "`sessions truncate`/`reset` are not context compaction" | No `rush sessions truncate` command exists (no truncate cobra `Use:` anywhere under internal/); `sessions reset <id>` (sessions_reset.go) and `sessions delete <id>` (sessions_delete.go, `Use: "delete <id>"`) exist | Reworded to "`sessions reset`/`delete`" |
| claude_slash_command.yaml ×2, claude_wrush_command.md step 2 | "use `rush sessions fork <id> --cwd <path>` to continue elsewhere" | PASS 1 VERDICT WRONG — REVERSED in fix round 1: `--cwd` is the root persistent flag (cli/root.go:157, "Applies to every subcommand") inherited by `rush sessions fork`, and the fork service reads the source session from the store the destination workspace resolves to and binds the new session to the invoking workspace (session_inject.go:550,583). Valid only when the destination store can see the source session — not from any arbitrary checkout | "`rush sessions fork <id> --cwd <path>` (optionally `--session <new-id>`)" — restored in all three places |
| claude_crush_fallback_command.yaml (Trigger 1) | "emitted by `internal/agent/peak_hours_stop.go`'s `PeakHoursGuidance`" | `PeakHoursGuidance` declared at internal/agent/runtime/policy/usage/quota_peak_hours.go:115 (test peak_hours_stop_test.go moved with it); old path gone | Cited current path |

Test updates (pass 1): installer_template_contract_test.go — the two entries
pinning the old truncate sentence updated to the new wording (no contract
test deleted; all other pinned statements byte-identical);
skills_cli_facts_test.go (new) — narrow mandatory-statement assertions.

## Changes made — pass 2 (MISSING additions, all in the rush source's
"Map the need to the existing flag/command" table; the canonical rush source
converts for the command installers that render this table — NOT every family:
see the fix-round correction under "wrush / wcrush applicability" and the P2
backlog item (d) about `cli-refresh` scope)

| Added statement | Current CLI fact (evidence) | Verdict |
|---|---|---|
| `rush roles set <name> <provider/model[@effort]>` (`rush roles list` / `rush roles show <name>` / `rush roles remove <name>`), then `rush run --role <exact name>`; custom names never redefine the built-in smart/fast/worker/reviewer slots and grant no permissions | `Use: "roles"`, `Use: "set <name> <provider/model[@effort]>"`, `Use: "list"`, `Use: "show <name>"`, `Use: "remove <name>"` (internal/serve/cmd/admin/reports/roles.go:23-34); run.go:457 role flag help "Built-in model slot smart|fast|worker|reviewer, or an exact configured custom role name"; docs/custom-roles.md ("built-in smart/fast/worker/reviewer slots remain separate and cannot be redefined", "Selecting a custom name does not itself grant tools or permissions") | VERIFIED (source); binary help UNVERIFIED |
| `rush verify guards [path]` (`--json`) — exactly seven repo guards; a failed guard is reported, never suppressed | command.go:20-23 `Use: "verify"`, `Use: "guards [path]"`, `--json` flag; verify.go:180 stage summary "all seven guards passed" (Guard struct verify.go:19-23) | VERIFIED (source); binary help UNVERIFIED |
| `rush ps` — which rush processes run which models right now | diag/ps.go:35-37 `Use: "ps"`, Short "Show which rush processes are using which models right now" | VERIFIED (source); binary help UNVERIFIED |
| `rush logs summary` (strictly read-only) — why a log warned, errored, or went quiet | diag/logs_summary.go:1-8 "strictly read-only summary … what warned, what failed, which processes started, and where the log went quiet"; `Use: "summary"` under `rush logs` | VERIFIED (source); binary help UNVERIFIED |
| `rush batch add <root-or-parent>` — owner-process-only: a separate CLI process cannot add; standalone `rush batch run` is synchronous and unattended (waits; no detached execution); `rush batch show <root-id|prefix>` reads a live snapshot; `rush batch stop <root-id|node-id>` queues cancellation — an ack confirms acceptance, not termination | batch_cli.go Long texts: run "runs standalone and unattended … This command waits for the batch. There is no detached execution"; add "owner-process-only: a separate rush CLI process cannot access the owner's runtime and cannot add items"; show "reads a live snapshot"; stop "Queue a request to stop … An applied/accepted acknowledgement confirms the request was accepted, not that the node or process has terminated"; also docs/jobbatch.md | VERIFIED (source); binary help UNVERIFIED |
| settings-change refusal because settings are locked: report and stop — never bypass, unlock, or work around it; ask the user; `rush lock <password>` protects settings and `rush unlock <password>` removes it | settings/lock.go:20-21 `Use: "lock [password]"`, `Use: "unlock [password]"`; refusal text pinned at internal/serve/cmd/cli/command_journal_fallback_test.go:704-706: "settings change is forbidden by the user (settings are locked). Do not try to change models or any other settings and do not look for a way around this; ask the user instead" (`config.ErrSettingsLocked`); docs/settings-lock.md §1-2 (lock hash vetoes protected writes) | VERIFIED (source); binary help UNVERIFIED |

The `rush result <session-id>` table row originally covered only
result/--review/--field final_text/--json (result.go:28,64-67); fix round 1
appended the stale-result warning to this row (see inventory rows 5/5a and
the MISSING count above), so the earlier "no addition needed" note for this
row no longer applies and is superseded.

### wrush / wcrush applicability

CORRECTED in fix round 1: the earlier claim that "the new rows inherit
through the rush source conversion for every target family" was too broad.
`cli-refresh` targets only Claude, Codex, Gemini, Grok and Qwen
(cli_refresh.go `cliRefreshTools` list, cli_refresh.go:55); Claude installs
only the rush/rush-fallback command pair (installClaudeCommands,
cli_refresh.go:112-117), and Gemini/Grok/Qwen likewise install only that base
pair. Codex, OpenCode and OMP each install all four skills (rush,
rush-fallback, wrush, wcrush — codex.go InstallCodexSkills; opencode.go and
omp.go install all four). OMP and OpenCode are not targeted by cli-refresh
itself, but their own init commands do install the four skills. The canonical
rush source is converted by each target's installer for the commands that
tool receives — not "all four commands in every family", and not "all
families everywhere". No change to the wrush
and wcrush sources themselves: both state they inherit `/rush`'s playbook in
full and add only worktree/phase rules, so duplicating the CLI table there
would create a second copy to keep in sync.

### Fallback applicability

Not applicable. The fallback source governs provider peak-hours/quota
refusals and provider switching; the settings lock is a local
settings-protection refusal with no provider-switch interaction (a settings
refusal is never a reason to switch providers or agents). Adding it there
would blur the trigger taxonomy, so the fallback source is unchanged.

## Changes made — fix round 1 (review must-fixes + stale correction, same date)

Scope: only the four command sources, the two pinning test files, the slash
mirror fixture, and this ledger. The fallback source was NOT modified this
round (so the fallback fixture is untouched), and no P2 finding was
implemented in code (backlog only, below).

1. MISSING fix — stale-result warning: `rush run --worktree`'s finish()
replaces the mirrored `.out` only when this run's captured stdout tail is
non-empty; with empty stdout the previous `<main>/.rush/stdin/<session>.out`
 stays in place (run_worktree.go:184-198 and the len(outTail) gate), so
`rush result <session-id>` can show the previous envelope. `rush result
<session-id> --history` lists the timestamped archived runs instead
(result.go:35,51,90). One sentence appended to the `rush result` row of the
rush source's flag table (the only location that both names `rush result`
and could hit the stale `.out`; wrush/wcrush name the mirroring but never
instruct reading the result file, and the /rush envelope paragraph describes
the caller's own redirect, not the worktree mirror). MISSING count +1.
Second review follow-up (orchestrator edit): `--history` lists archives, not
the live `.out` (result.go:149), and a non-empty stdout is not proof either
(the mirror write can fail, run_worktree.go:193), so the row now says to
redirect this invocation's own stdout to a file and read it with
`rush result <path>` (the command accepts a session id or a path, result.go:28);
the second mention (the worktree paragraph naming `rush result <session-id>`)
points back to that note.
2. Stale correction — fork `--cwd` restored: pass 1 concluded
`sessions fork <id> --cwd <path>` was an invented flag, judging only from
the subcommand's own registrations (sessions_fork.go). That conclusion was
false: `--cwd` is the root persistent flag inherited by every subcommand
(cli/root.go:157, "Applies to every subcommand"), and the fork service reads
the source session from the store the destination workspace resolves to and
binds the new session to the invoking workspace (session_inject.go:550,583,
"The fork belongs to THIS process's workspace, not to the source's"), so
`--cwd <path>` legitimately selects the destination workspace — the source
session must be visible in the store that workspace resolves to (not true
from any checkout). Restored
`rush sessions fork <id> --cwd <path>` (optionally `--session <new-id>`)
in the /rush launching clause, the /rush safe-resume clause, and /wrush
step 2. The prior 3 STALE occurrences are recategorized ACCURATE/RESTORED
(this was NOT a CLI error in the original sources); STALE count for the
lane drops to the 2 genuine occurrences. wcrush has no fork instruction,
so nothing to restore there.
3. Test updates: skills_cli_facts_test.go — the two negative
`require.NotContains(... "sessions fork <id> --cwd")` assertions and their
false no-flag comment removed, replaced by positive pins for
`rush sessions fork <id> --cwd <path>` (optionally `--session <new-id>`) in
the rush and wrush bodies; TestSkillSourcesPinCurrentCLISurface gained a
presence pin for the stale-result warning sentence (no second CLI-behavioral
test added). testdata claude_slash_command.original.md regenerated to the
current yaml claude output; byte equality with the source derivation
verified independently (PyYAML, EQUAL). Fallback source and fixture
untouched.

Round counts: MISSING +1 (stale-result warning, fixed); STALE correction
(-3 occurrences recategorized ACCURATE/RESTORED, not a CLI error); fork
`--cwd` restorations = revert of a wrong pass-1 fix (3 sites); test pins:
2 negative removed, 3 positive added; fixtures: slash mirror regenerated,
fallback untouched.

## Open P2 findings of the review (not fixed, backlog)

Per the review stop rule, P2/P3 findings are recorded here only; none were
implemented this round and the listed files/text were not otherwise changed.

- (a) `claude_wrush_command.md:29` says the one-command `--worktree` path is
  incompatible with `--data-dir`, but the implementation checks only `--cwd`
  (run_worktree.go:22-34) and an explicit `--data-dir` wins over
  `--isolated-store` (run_worktree.go:37-57).
- (b) `claude_crush_fallback_command.yaml:79,83` assumes a reopen
  timestamp/cron resume; `PeakHoursGuidance` can emit `RESUME AT: unknown —
  the provider is blocked around the clock; do not schedule a timed resume`
  with no timed resume scheduled (quota_peak_hours.go:115-121). The blanket
  same-session retry at fallback line 17 also conflicts with `/rush`'s
  authorization/safe-resume rules.
- (c) The /rush batch row says the separate `rush batch add` CLI cannot add,
  but omits the owner agent tool `batch_add` which CAN add
  (batch_model_tools.go:90); the lock row's noninteractive note is missing:
  `rush lock <password>` requires `--yes` when stdin is not a terminal
  (settings/lock.go:31).
- (d) Ledger correction (applied this round as a ledger/documentation
  correction only — no code change; the actual updater gap remains backlog):
  the earlier assertion that all target families inherit every added row is
  wrong. `cli-refresh`'s `cliRefreshTools` list targets only Claude, Codex,
  Gemini, Grok, Qwen (cli_refresh.go:55); `installClaudeCommands` installs
  only the rush/rush-fallback pair (cli_refresh.go:112-117), as do the
  Gemini/Grok/Qwen installers. Codex, OpenCode and OMP install all four
  skills (codex.go InstallCodexSkills; opencode.go; omp.go). The remaining
  backlog gap: `cli-refresh` does not cover OpenCode/OMP, and the non-Codex
  cli-refresh targets install only the base pair — wrush/wcrush for those
  tools are refreshed only by their standalone init commands, not by
  cli-refresh. The canonical sources convert for the relevant command
  installers — do not claim `cli-refresh --global` refreshes all four skills
  everywhere.

## Full inventory — Action per claim

Actions: KEEP (accurate, unchanged) / CHANGE (fixed this task) / ADD (added
this task) / DELETE (none warranted — nothing was removed wholesale).

### rush source (claude_slash_command.yaml)

| # | Claim | Action | Reason |
|---|---|---|---|
| 1 | `/rush <task>` opt-in | KEEP | harness convention, not CLI |
| 2 | smart = launch and wait; only `--role`/`--session`/`--json` | KEEP | guidance, not an exhaustive CLI contract (the same source's table lists other flags) |
| 3 | run internals not yours to manage | KEEP | policy prose |
| 4 | `rush run --worktree <slug>` (+`--base`,`--branch`; `rush worktree list`/`remove <slug>`) | KEEP | run_help.go:280,284; worktree_cmd.go:32,66 |
| 5 | `rush result <session-id>` (`--review`, `--field final_text`, `--json`) | KEEP (fix round 1: stale-result warning appended to this row) | result.go:28,64-67; stale trap: run_worktree.go finish() replaces the mirrored `.out` only when this run's stdout is non-empty (run_worktree.go:184-198), so an empty-stdout run leaves the previous envelope in place; `--history` lists timestamped archives (result.go:35,51,90) |
| 5a | stale-result warning sentence in row 5 (fix round 1) | ADD | previously missing; evidence as row 5 |
| 6 | `--findings-from <session-id>` | KEEP | run.go:467 |
| 7 | `--fail-on-review` exit 3 exactly on verdict `fail` | KEEP | run.go:468; run_fail_review.go:15 |
| 8 | `sessions status <id> --json`; why/locks/watch snapshots | KEEP | sessions_status.go:42,95; why/locks/watch registered |
| 9 | timeout flags `--timeout`, `--timeout-extends-on-progress`, `--stall-timeout`, `--idle-timeout`, `--timeout-hard-cap` | KEEP | run_help.go:219 |
| 10 | `--format json-schema:<file>` | KEEP | run_help.go:187 |
| 11 | `--on-finish` env vars | KEEP | run.go:483 |
| 12 | `permissions.run`; per-run permission CLI flags removed | KEEP | run_help.go:326-334 |
| 13 | custom roles: roles set/list/show/remove, `run --role <exact name>`, cannot redefine built-ins, no permissions | ADD | previously missing; roles.go:23-34, run.go:457, docs/custom-roles.md |
| 14 | `rush verify guards [path]` (`--json`), seven guards | ADD | previously missing; verify/command.go:20-23, verify.go:180 |
| 15 | `rush ps` | ADD | previously missing; diag/ps.go:35-37 |
| 16 | `rush logs summary` read-only | ADD | previously missing; diag/logs_summary.go:1-8 |
| 17 | `rush batch add` owner-process-only; run synchronous/unattended; show live snapshot; stop queued cancellation (ack ≠ termination) | ADD | previously missing as semantics (only `batch show` was named); batch_cli.go Long texts; docs/jobbatch.md |
| 18 | settings-lock refusal: report and stop, never bypass/unlock; `rush lock`/`unlock <password>` | ADD | previously missing; settings/lock.go:20-21; refusal pinned command_journal_fallback_test.go:704 |
| 19 | `rush lock run` serialization; `permissions.run.lock_wrap` | KEEP | execute.go:375; config_mcp.go:228 |
| 20 | `--isolated-store` lane | KEEP | run.go:509 |
| 21 | fork `<id> --cwd <path>` (×2 occurrences) | CHANGE in pass 1 → REVERSED; ACCURATE/RESTORED in fix round 1 | pass 1 wrongly judged the flag invented; `--cwd` is the root persistent flag (cli/root.go:157, applies to every subcommand) and the fork service reads the source from the destination store and binds the fork to the invoking workspace (session_inject.go:550,583) |
| 22 | `sessions truncate`/`reset` not compaction | CHANGE | no truncate command; now reset/delete |
| 23 | peak-hours `providers set --peak-hours HH:MM-HH:MM` / `off` / `--peak-hours-message` / `--local`; one-invocation bypass | KEEP | providers.go:383-384; run_help.go:364-373 |
| 24 | `awaiting_answer` deliberate stop; resume same session + role after real exit | KEEP | app_run_async_wait.go:352,405; run.go:457 REQUIRED |
| 25 | orchestrator mode: worker lifts sub-agent ban, agentic_fetch banned | KEEP | run_help.go:28-43,111-125 |
| 26 | reviewer auto-pass semantics | KEEP | run_help.go:47-73 |
| 27 | SUB-AGENT QUESTION / inspect_agent held_question / inject_agent routes | KEEP | agent_tool.go:41-46; childagent/question.go:52; inspect_agent.md |
| 28 | session IDs, worktree-shared `<main>/.rush`, `belongs to <root>` refusal | KEEP | drain_attempt.go:281 (fork wording fixed in #21) |
| 29 | no explicit `--timeout` by default; 6h cap; idle 15m | KEEP | run_help.go:242-258 |
| 30 | background-run protocol (.rush/stdin redirection, no `&`) | KEEP | run_help.go:297-309 (mirroring) |
| 31 | `permissions.run` JSON shape and pattern grammar | KEEP | run_help.go:326-361 |
| 32 | liveness paragraph (why/locks/watch/jobs, batch show, end_turn/between_turns/unknown) | KEEP | subcommands registered; sessions_status.go:81 |
| 33 | safe-resume paragraph (fork to continue elsewhere) | KEEP | after fix-round 1 restoration of `--cwd <path>` |
| 34 | compact paragraph (default worker, built-in roles only, DB-only flags, direct-provider-only) | KEEP | sessions_compact.go:38,84-117,182-196; coordinator_summarize.go:456-463 |
| 35 | Codex context-overflow recovery block | KEEP (UNVERIFIED) | not audited line-by-line this lane; left byte-identical |
| 36 | repo defaults (`./.rush/system-prompts/default.md`, models efforts/bump) | KEEP | run_help.go:98-105; models_bump.go:29 |
| 37 | stuck-lock paragraph (kill --wait, reset --force refuses live work, reap) | KEEP (partly UNVERIFIED) | sessions_kill.go:123,144; sessions_reset.go:30; sessions_reap.go:26; taskkill detail not re-read |
| 38 | zero-trust verification paragraph | KEEP | policy prose, CI-only wording pinned by contract test |
| 39 | Time limits paragraph | KEEP | run_help.go:242-258; pinned by guidance_time_limits_test.go |
| 55 | "task 371" capacity example | CHANGE (pass 3) | private task id in an installed source; now "no task size is guaranteed to fit" |
| 56 | `docs/sessions-compact.md` link | CHANGE (pass 3) | private repo doc path; now "See the CLI help for `rush sessions compact`" |

### wrush source (claude_wrush_command.md)

| # | Claim | Action | Reason |
|---|---|---|---|
| 40 | one-command `rush run --worktree <slug> [--base][--branch]`, output mirroring, lifecycle flags | KEEP | run_help.go:284-315; worktree_cmd.go:84 |
| 41 | worktrees under `<repo-root>/worktrees/`, .gitignore warning only | KEEP | run_help.go:293-295,311-312 |
| 42 | shared-mode marker `<main>/.rush/workspaces/<hash>`; `<wt>/.rush/dev` | KEEP | datadir.go:442,48 |
| 43 | fork `<id> --cwd <path>` | CHANGE in pass 1 → REVERSED; ACCURATE/RESTORED in fix round 1 | same evidence as rush #21 (cli/root.go:157; session_inject.go:550,583) |
| 44 | session belongs to creating checkout | KEEP | drain_attempt.go:281 |
| 45 | parent owns integration/commit/cleanup gates | KEEP | policy prose |

### wcrush source (claude_wcrush_command.md)

| # | Claim | Action | Reason |
|---|---|---|---|
| 46 | two-phase split, CI-only honoring, handover contract | KEEP | policy prose; contract test pins "Phase-2 verification follows caller policy" |
| 47 | same-session resume from worktree; `--role` mandatory, exits 1 | KEEP (exit code UNVERIFIED) | run_role_model.go:19 error verified; exit 1 inferred from error path, not observed |
| 48 | reviewer auto-pass on phase-2 resume | KEEP | run_help.go:47-73 |
| 49 | forbidden files list, no ReportFindings/code-review | CHANGE (pass 3, genericity) | `web/dist/.gitkeep` was project-internal; now "tracked placeholder/generated files (such as `.gitkeep`), or anything the repo marks do-not-modify" |
| 55 | Why paragraph: `lifecycleMu.Lock()` / `internal/agent/tools/mcp/init.go` | CHANGE (pass 3) | private source path + symbol; now "injecting a lock around a disk read in production code"; hang warning preserved |

### fallback source (claude_crush_fallback_command.yaml)

| # | Claim | Action | Reason |
|---|---|---|---|
| 50 | peak-hours literal `is in peak hours (`; full/short forms | KEEP | quota_peak_hours.go:31,36 |
| 51 | PeakHoursGuidance emitted by peak_hours_stop.go | CHANGE (pass 1; genericized pass 3) | retired path fixed to quota_peak_hours.go:115; pass 3 removed the private path entirely — "Rush's peak-hours guidance (`PeakHoursGuidance`) for top-level refusal" |
| 56 | opening: local Agent ids `(e.g. `sh`, `oh`, `fm`)` | CHANGE (pass 3) | concrete private local Agent type ids; now "a configured local `Agent` type `<agent>`" |
| 52 | "failed to start agent processing stream" short-form marker | KEEP | outcome.go:67 |
| 53 | armed fallback never authorizes `--allow-peak-hours` | KEEP | run_help.go:364-373 |
| 54 | settings lock refusal behavior | Not applicable / no ADD | settings lock is a local settings-protection refusal with no provider-switch interaction; adding it would blur the fallback trigger taxonomy (documented above) |

## Test/golden state

- installer_template_contract_test.go: two pinned strings updated to match the
  corrected yaml sentence; every other contract string and all live-source
  conversions unchanged — codex/gemini/grok/qwen/opencode/omp outputs are
  generated from the yaml at test time; the added rows and corrections reach
  the families whose installers render these sections — the rush source is
  converted by each target's installer, and cli-refresh
  covers only Claude/Codex/Gemini/Grok/Qwen; Claude/Gemini/Grok/Qwen install
  only the rush/rush-fallback pair, while Codex/OpenCode/OMP install all four
  skills (see P2 backlog item (d) for the exact scope and the corrected
  "wrush / wcrush applicability" section — not unconditionally "all
  families"); the test file's pins were updated in
  place and no contract test was deleted. (Golden/live-source fixture files
  were also updated — see the testdata items below; "no golden edits" is
  therefore not accurate for the two `testdata/*.original.md` fixtures.)
- skills_cli_facts_test.go (new): pins the three corrections and all six
  additions; pass 3 replaced the quota_peak_hours.go path pin with a generic
  `PeakHoursGuidance` presence pin and added negative checks for the removed
  private identifiers (`task 371`, `docs/sessions-compact.md`,
  `internal/agent/`, `sh`/`oh`/`fm` ids, `web/dist/.gitkeep`) plus presence
  checks for the generalized wording, and the installer contract pin on the
  task-371 sentence was updated to the generic sentence.
- testdata `claude_slash_command.original.md` and
  `claude_crush_fallback_command.original.md`: regenerated to mirror the
  current `claude_slash_command.yaml` / `claude_crush_fallback_command.yaml`
  claude-target output (front-matter description + body, no sentinel — the
  tests/callers prepend `ClaudeSlashCommandSentinel`). These are active
  expected-text fixtures, not frozen snapshots:
  `TestRushClaudeSourcePreservesOriginalBodyVerbatim`
  (targets/multi_cli_convert_test.go) requires the first to equal the current
  source description/verbatim body, and `TestClaudeInit_CreatesFallbackCommand`
  (claude_init_test.go) requires installed fallback output to equal
  sentinel + the second byte-for-byte. Both fixtures were updated together
  with the source-yaml edits (the fallback fixture additionally corrected
  after the pass-4 marker-example genericity edit, `sh` → `<agent>`).
  Equality was independently verified by a temporary Python/PyYAML derivation
  and byte comparison: slash description+body equality PASS, and fallback
  rendered-plus-final-newline exact equality PASS. The Go equality tests
  themselves were NOT run (no `go test`), so test-execution verification of
  fixture equality remains outstanding — but the fixtures are NOT pending
  verification or left untouched: they are corrected and independently
  confirmed byte-equal to their live sources.
- Verification status (orchestrator-verified): `go build` and `go vet` were
  run via the caller's prescribed lock wrapper for the installer package, the
  cli package, and the repository root — all six commands exited 0. `go test`
  was NOT run (prohibited by the caller), so no test — including the two
  fixture-equality tests above — has been executed. No template rendering was
  performed and no binary help was obtained (built-binary invocation is
  agentguard-blocked); rendered output remains UNVERIFIED.

## Unresolved uncertainty

1. Binary `rush --help` text for every audited command: UNVERIFIED
   (agentguard block; not bypassed). All verdicts cite help-string or
   registration source instead.
2. Exit code 1 for a role-less resume: error text verified, exit code inferred
   (UNVERIFIED).
3. `taskkill /F /T /PID` kill-tree detail and the exact `final_text is empty`
   warning string: not re-read; claims left untouched (UNVERIFIED).
4. Codex auto-recovery prose block: left byte-identical, not line-audited.
5. Go test execution remains UNVERIFIED (prohibited): fixture equality was
   independently checked by derivation, but no Go test ran.
6. Both fixture-equality Go tests (`TestRushClaudeSourcePreservesOriginalBodyVerbatim`,
   `TestClaudeInit_CreatesFallbackCommand`): NOT RUN (no `go test`); however,
   fixture equality was independently verified via temporary Python/PyYAML
   derivation and byte comparison (both PASS) — fixtures are corrected, not
   pending verification.
7. Rendered/installed template output for every target family: UNVERIFIED —
   no rendering was run; the built binary could not be invoked
   (agentguard-blocked).
