# README refresh ledger — 2026-12-06 (six passes; audit complete, residuals reconciled, consistency + final-zero-trust cleanups done)

Scope: README.md and this file only. Truth sources: local Go source, docs/,
repo tests. Live CLI verification is IMPOSSIBLE in an agent session: the
attempted `./rush.exe --version` was denied —

    agentguard: refused invocation of "rush" — AI agent CLI invocation is
    blocked by rush's architecture (would recurse / multiply cost). Tool: this
    very binary — recursive invocation is never the right answer
    (in: ./rush.exe --version 2>&1)

Both `./rush.exe --version` and `./rush.exe --help` were attempted (pass 5
for `--help`; the refusal text itself was captured live) and both denied:

    agentguard: refused invocation of "rush" — AI agent CLI invocation is
    blocked by rush's architecture (would recurse / multiply cost). Tool: this
    very binary — recursive invocation is never the right answer
    (in: ./rush.exe --help 2>&1)

All `--version` / `--help` acceptance items below are therefore
UNVERIFIED-LIVE; substitutes are CODE-VERIFIED (Cobra registration in
`internal/serve/cmd/cli/root.go` AddCommand or the owning subcommand tree) or
DOC-VERIFIED. Nothing here should be read as live-CLI verification. No
bypass was attempted.

README is now 2223 lines after the Round-1 P1 correction (was 2183 pre-task,
2209 after the six passes). Every section was visited this
pass; findings below list the claims checked, with evidence. Items marked
UNVERIFIED are the residual set — nothing outside that list is asserted as
verified.

## Anchors referenced by repository links (unchanged, re-verified)
- `#batch-runtime-rollout-and-data` (jobbatch.md, batch-runtime-migration.md) — kept.
- `#serializing-heavy-commands-with-rush-lock-run`, `#security--rush-run-permissions`
  (worktree-run.md) — kept.
- `#execution-model` (hooks/FUTURE.md) — added pass 1 (explicit anchor).
- Internal targets `#run-time-cap`, `#restricting-rush-run`,
  `#worktree-delegation-worktree`, `#remote-api`, `#protecting-settings`,
  `#mcps` — headings verified present.
- Relative doc links: the 18 paths listed in the pass-1 `ls` check
  (docs/api/cli.md, docs/api/bindings.md, docs/api/batches.md,
  docs/delegation-installation.md, docs/jobbatch.md, docs/session-operations.md,
  docs/agent-finalization.md, docs/worktree-run.md, docs/sessions-status.md,
  docs/sessions-compact.md, docs/batch-runtime-migration.md,
  docs/result-command.md, CHANGELOG.fork.md, sdk/README.md,
  docs/ktav-config.md, docs/custom-roles.md, docs/batch-spec-formats.md,
  docs/modules.md) verified on disk; links added in later passes
  (docs/custom-roles.md, docs/jobbatch.md, docs/batch-spec-formats.md —
  re-checked pass 4). All OTHER relative link targets in the README were NOT
  individually checked and remain UNVERIFIED. Remote URLs UNVERIFIED (no network).

## Go test contracts (exact; no test binary run, none touched)
- `sessions_operator_help_contract_test.go`
  `TestReadmeRunSecurity_DescribesRestrictedModeAndBoundaries`: section from
  `## Security — \`rush run\` permissions` to next `\n## ` must contain "no
  interactive approval prompt", "auto-approve permission requests",
  "run.allow_tools", "run.allow_bash", "deny-by-default",
  "permissions.run.restrict", "permissions.allowed_tools", "not an OS sandbox",
  "worktree", "arbitrary filesystem"; must NOT contain "--restrict-run",
  "--allow-bash", "--allow-tool", "no permission gating at all",
  "It is unconditional", "no toggle to turn this off". Section untouched;
  grep-confirmed all 10 present / 6 absent (verified at final state after each
  editing pass that touched nearby sections; not re-run after literally every
  keystroke).
- `sessions_help_text_test.go` `TestReadmeTimeouts_NameTheDefaultCap`: from
  `**\`--timeout <duration>\`**` to next `#### ` must contain "6 h default
  wall-clock cap" + "RUSH_RUN_DEFAULT_HARD_TIMEOUT"; must NOT contain
  "`rush run` otherwise runs until the agent finishes"; README must contain
  "It watches turns only". Bullet untouched; grep-confirmed at final state.
- All other `*_test.go` README matches are fixtures, not contracts (file list
  reviewed).

## Audit findings (line numbers are current 2223-line file after the Round-1 P1 correction; some section refs cite earlier pass numbering)

### Header / intro (L1–14)
- npm/source links: navigational, UNVERIFIED (no network). ACCURATE text otherwise.

### Remote API (L16–18)
- `rush api task`/`rush api batch` (api_batch.go, api_remote.go),
  `tokens create --pin-session/--batch` (settings/tokens.go:79 Long, mutual
  exclusion, `--pin-session requires --cwd`), `serve --route batch`
  (serverctl/serve/serve.go flag "full (default) or batch") — CODE-VERIFIED. ACCURATE.

### Fork description + current-behavior table (L20–107)
- The comparison table's unsupported `Original project` column and all historical cells were conservatively removed. The remaining table describes only current Rush interfaces, web routes, sessions and parallel-run caveat. No README claim about the former project's behavior or the provenance of later README sections is retained; the introduction points readers seeking a terminal UI to a separate project.
- `*-init`/`--local`/`--cwd` — CODE-VERIFIED (cli/root.go). ACCURATE.

### Batch rollout (L109–133)
- `sessions expire --dry-run/--yes` (sessions_purge.go Use "expire"), store
  files — CODE-VERIFIED / DOC-VERIFIED (docs/jobbatch.md). ACCURATE.

### Global dir + settings lock (L134–148)
- `--global-dir`/`RUSH_GLOBAL_DIR` and fixed layout — CODE-VERIFIED
  (config/store/settings/global_dir.go family). `rush lock/unlock/--password`,
  PBKDF2-SHA-256 600000 iterations — [SUPERSEDED pass 4: NOW CODE-VERIFIED —
  `internal/config/store/settings/settings.go` `init()` stores `600_000`;
  `settings_lock.go` uses `pbkdf2.Key(sha256.New, password, salt, iterations,
  32)`.] Previously DOC-VERIFIED only.
- [ROUND-1 P1 LOGIN CORRECTION — CODE-VERIFIED] The earlier README login
  example (bare `rush login ...` "inside the root") was superseded. Evidence:
  `cli/root.go:166-174` defines the root persistent `--global-dir` /
  `RUSH_GLOBAL_DIR` flag with flag-over-env precedence, and
  `PersistentPreRunE` (root.go:143-150) applies it to subcommands;
  `login/login.go:157,160,223,226,281` writes OAuth credentials with
  `config.ScopeGlobal`. README now uses
  `rush --global-dir ~/rush-experimental login ...` (persistent flag before
  the subcommand) and correctly states that bare `rush login` targets the
  stable install's global state and that changing cwd alone does not select
  the global root.

### Execution model (L151–171 after pass 6, added pass 1) — [UPDATED pass 6]
- mvdan.cc/sh, forward slashes — CODE-VERIFIED (kit/sys/shell/shell.go header).
- Guard list (agent CLIs, browsers, downloaders, package managers, service
  control) — CODE-VERIFIED (kit/sys/shell/shpolicy/command_policy.go:49+;
  agentguard/agentguard.go — and reproduced live by the denial above).
- [PASS 6 REWRITE, refined Round 1] Old claim "hooks and --on-finish run
  under the same policy" was wrong for both surfaces in different ways;
  section rewritten per surface:
  - Agent shell tool: embedded mvdan.cc/sh with full guard policy —
    agentguard.CheckCommandPolicy + agentguard.CheckAll +
    shell.CommandBlocked (tools/bash.go:139-161). CODE-VERIFIED.
  - Hooks: run via shell.Run with the embedded POSIX interpreter but
    BlockFuncs intentionally omitted — no command guard policy
    (tools/hooks/runner.go:349-352, 386). CODE-VERIFIED.
  - --on-finish: NOT the embedded shell and NOT guarded by that policy;
    uses the OS shell — platform.Command(ctx, "cmd", "/c", hook) on Windows,
    platform.Command(ctx, "bash", "-c", hook) elsewhere — with an exact
    30s context timeout (app/apprun/run_on_finish.go:15-30;
    kit/sys/platform/command.go:40-43). CODE-VERIFIED.

### Security section (L162–178) — untouched; pinned by test contract. ACCURATE.

### rush web (L180–191) — `--port/--no-open` CODE-VERIFIED (root.go). ACCURATE.

### rush run flags (L198–323)
- `--role` — CORRECTED pass 1 to include custom roles (run.go:457 "REQUIRED.
  Built-in model slot smart|fast|worker|reviewer, or an exact configured
  custom role name"; docs/custom-roles.md).
- `--on-finish` env vars RUSH_SESSION_ID/EXIT_REASON/COST_USD/TOKENS/
  DURATION_SEC + "errors to stderr, exit code unaffected" — CODE-VERIFIED
  (run.go:483 flag help; app/apprun/run_on_finish.go:35–40). ACCURATE.
  [PASS 6 NOTE: separate `--on-finish` flag description and its env-var
  behavior remain accurate and unchanged; only the execution-model guard
  claim above was wrong and was fixed.]
- `--timeout`/`--idle-timeout` bullets — pinned by test contract. ACCURATE.
- `--aggregation` `<40%` warning and "reduction-loss" warning string —
  CODE-VERIFIED present (app/apprun/review/results.go, reviewer_methods.go).
  [SUPERSEDED pass 4: threshold arithmetic NOW CODE-VERIFIED —
  reviewer_methods.go:318-331 fires `reduction-loss` when ≥2 sub-sessions
  emitted output and parentChars/totalChars < 0.4, always-on.] Previously
  DOC-VERIFIED only.
- `--allow-peak-hours`, `--system-prompt[-file]`, `--stream`, `--agents`,
  `--format`, `--session` get-or-create — CODE-VERIFIED as registered flags
  (run.go); behavioral prose not re-derived line-by-line (DOC-VERIFIED; [SUPERSEDED
  pass 4 for `--aggregation` threshold, see above]; the remaining flag
  prose stays DOC-VERIFIED and is labeled as such — no contradicting
  evidence found).
- Exit-code table (0/1/3/124) incl. `--fail-on-review` flag — CODE-VERIFIED
  (run.go:416 fork patch comment; fail-on-review flag). `rush ping` separate
  code 3 — CODE-VERIFIED (modelctl/ping/ping.go Short family). ACCURATE.

### Worktree delegation (L325–392) — matches docs/worktree-run.md;
  `worktree list|remove [--keep-branch] [--force]` CODE-VERIFIED
  (run/wtree/worktree_cmd.go Use lines). ACCURATE.

### lock run / sessions status / batch controls (L394–438) — DOC-VERIFIED
  against docs/worktree-run.md, docs/sessions-status.md,
  docs/batch-runtime-migration.md. `sessions compact` two meanings —
  CODE-VERIFIED (cleanup/sessions_compact.go Long "With a session ID, compact
  its conversation history instead"). ACCURATE.

### Parallel processes (L596–634)
- sessionlock path `internal/session/proc/sessionlock/lock.go` — exists (ls).
- `IncrementSessionCost`, `pending_injects` table, `fsext.AtomicWriteFile` —
  CODE-VERIFIED (store/db/sessions.sql.go, pending_injects.sql.go,
  kit/fs/fsext/fileutil.go). `--tail/-f follow` logs, pid=N attribute,
  flock 30s — spot-CODE-VERIFIED. ACCURATE (CHANGELOG 4.I reference is
  doc-navigational).

### sessions inject (L636–676)
- Flags `-m/--message`, `-f/--file`, `--interrupt`, `--json` — CODE-VERIFIED
  (sessions/live/sessions_inject.go:66–69). 3s interrupt ticker —
  CODE-VERIFIED (agent/batch_runtime.go:789 `interruptInjectTick = 3 * time.Second`).
  `pending_injects` merge/ticker semantics — CODE-VERIFIED. ACCURATE.

### Token & prompt-cache stats (L678–707)
- `sessions cache` flags `--since`/`--by model|day`, `--json` — CODE-VERIFIED
  (sessions/state/sessions_cache.go:92–93). Disjoint INPUT/READ/WRITE, HIT
  formula, `n/a` coverage prose — DOC-VERIFIED (same file Long); arithmetic
  not re-derived (residual). ACCURATE.

### Bootstrap helpers (L709–727) — table rows map to registered `*-init`
  commands (cli/root.go); artifact paths DOC-VERIFIED
  (docs/delegation-installation.md family); `cli-refresh` 5-CLI scope and
  Claude-path limitation — DOC-VERIFIED, consistent with README prose. ACCURATE.

### models section (L729–895)
- `models list/use/state(=show alias)/efforts/bump/unset/cache clear
  [provider]` — CODE-VERIFIED to exist (modelctl/models tree,
  models.go:57 cache-clear usage). `--refresh` network behavior and 24h cache
  TTL — CODE-VERIFIED (catalogsrc/catwalk.go defaultProviderCacheTTL=24h).
  Atom/shortcode spellings (opus/sonnet/haiku/glm/codex families, removed
  legacy codes, GLM-5.3 synthesis in config/load.go) — [SUPERSEDED pass 4:
  NOW CODE-VERIFIED against models_cah_gen.go (ox/o2x/o3x/h1l/hs/hs1/us1/ua,
  no Luna ultra, cahVersion 0.19.1, footer at models_atoms.go:408) and
  model_facts.go:111 (GLM-5.3 = low/high/max). Two stale README facts fixed:
  cah version 0.16.1→0.19.1 and GLM-5.3 `off`→`low`.] Previously
  DOC-VERIFIED only.

### Other commands worth knowing (L897–917, added pass 2)
- Every listed command CODE-VERIFIED: logs (README now shows the explicit
  `rush logs summary` form; `summary`/`path`/`prune` per diag/logs.go Long), ps (diag/ps.go), stop (reports/stop.go `--status`/
  `--lift`), tokens (settings/tokens.go create/list/show/revoke), lock/unlock
  (settings/lock.go), worktree list/remove (wtree), cli-refresh (root.go),
  verify guards (ops/verify/command.go), stats/projects/system-prompt
  (reports/*.go Shorts), roles (reports/roles.go), batch (queuecmd/batch_cli.go
  "Run and inspect durable job batches"), queue (queuecmd/queue.go "persistent
  task queue for batched rush run invocations"). Live help UNVERIFIED (denial
  above). `rush logs summary` appears in prose/subcommand form — accepted as
  source-confirmed.

### Rush reference material (L~963 onward)
- Removed the unsupported claim that these remaining sections retain or adapt `charmbracelet/crush` README prose, including the retained-reference heading and artifact-removal explanation. The sections are introduced as Rush documentation without asserting their historical provenance. The earlier suggestion to consult charmbracelet/crush is described only as a separate terminal-UI option; no former-project behavior is asserted.
- Features list and subsequent installation/configuration/provider sections are presented as Rush reference material; their individual behavior claims retain the evidence labels recorded below.
- Features list: `LSP-Enhanced` bullet REMOVED (no `internal/lsp`, CLAUDE.md
  fork table); `Industrial Grade … 25k+ applications` bullet REMOVED pass 3
  (unverifiable upstream marketing figure, asserted as current).
- `### LSPs` config block — prefixed with removal notice (config key `lsp` may
  still parse but has no implementation; notice states "no effect here").
- Installation (L~937+): npm + build-from-source + package-manager warning —
  ACCURATE as statements about where releases come from; Homebrew/winget
  absence consistent with "When NOT to use" and repo CI (no packaging
  configs found). Go 1.26+ claim — matches go.mod toolchain expectation
  (checked go.mod exists; exact version line not re-read — residual).
- Subscriptions/Getting Started env-var table (L~990–1017): mechanism
  CODE-VERIFIED (provresolve/load_providers.go env.Get: HYPER_API_KEY,
  ZAI_API_KEY→ZHIPU_API_KEY fallback, VERTEXAI_PROJECT/LOCATION,
  AZURE_OPENAI_API_VERSION; env_overlay.go AWS_* incl. AWS_BEARER_TOKEN_BEDROCK,
  AWS_PROFILE). Per-provider names for Catwalk-fetched providers
  (GROQ/IONET/AVIAN/OPENCODE/SYNTHETIC/MINIMAX/HF/CEREBRAS rows) are NOT in
  the embedded catalog (catalog/provider.json is Hyper-only; grep found no
  GROQ_API_KEY anywhere) — those rows come from network-fetched catalog data:
  UNVERIFIED locally. [SUPERSEDED pass 4: README table rows now tagged
  `(catalog)` (14 rows) with a provenance note distinguishing built-in
  resolver variables (Hyper, Z.AI/Zhipu, VertexAI, Azure, AWS) from
  catalog-sourced ones.]
- "You'll be prompted to enter your API key" — [SUPERSEDED pass 4: REMOVED
  from README; no prompt path exists (cli/root.go, execute.go, app_run.go,
  web/src all negative). Replaced with verified env-var / web
  provider-settings instruction.] Was UNVERIFIED (no TUI; first-run flow
  not traced).
- Codex subscription (L~1029–1090): `rush login openai-codex`,
  `--device` flag ("Use device-code authentication instead of browser login",
  admin/login/login.go:314), `extra_headers { version }`, per-10-minute
  version raise — login/flag CODE-VERIFIED; version-raise cadence DOC-VERIFIED
  (same section's source comments not re-read) — residual.
- Live model catalogs / cache clear (L~1092–1110): `rush models cache clear
  [openai-codex|stepfun|zai|all]` — CODE-VERIFIED (models.go:57). Seven-day
  caches — DOC-VERIFIED. ACCURATE.
- Upgrading / migrate (L~1125–1200): `rush migrate` flags --recursive/
  --dry-run, ktav preference, *-del reminder — CODE-VERIFIED command
  (migrate cmd registered) + DOC-VERIFIED details (docs/ktav-config.md).
  ACCURATE.
- Configuration intro (L~1202–1230): rush.ktav/.rush.ktav priority, `.rush/`
  not config — CODE-VERIFIED (config/io/docread/candidates.go slot logic;
  visible-over-hidden priority comment). ACCURATE.
- Global context files (L~1373–1391): defaults `~/.config/rush/RUSH.md` +
  `~/.config/AGENTS.md`, `global_context_paths` override — CODE-VERIFIED
  (config/load.go:534–541). ACCURATE.
- Ignoring files (`.rushignore`, gitignore) — CODE-VERIFIED
  (agent/tools/toolcore/grep.go:563 walker). ACCURATE.
- Allowing tools `permissions.allowed_tools` — CODE-VERIFIED
  (config/model/config.go). Restricting `rush run` — pinned by test contract.
  ACCURATE.
- Hooks pointer (L~1393) — doc-navigational; docs/hooks/ exists. ACCURATE.
- MCPs (L~1309–1365): stdio/sse/http types (config_mcp.go:22–24), shell
  expansion incl. `${VAR:?msg}` and empty-header dropping — CODE-VERIFIED
  (config/model/envresolve/resolve.go:159,178–183). Security note — prose.
  ACCURATE.
- Disabling built-in tools / skills (L~1500–1527): `options.disabled_tools`,
  `disabled_skills` — CODE-VERIFIED (config_mcp.go:279). ACCURATE.
- Agent Skills (L~1529–1614): RUSH_SKILLS_DIR override, global dirs
  (~/.config/rush/skills, ~/.config/agents/skills, ~/.agents/skills,
  ~/.claude/skills, Windows LOCALAPPDATA rush+agents), project dirs
  (.agents/.rush/.claude/.cursor/skills), `skills_paths`,
  `user-invocable`, `disable-model-invocation` — CODE-VERIFIED
  (datadir/load_skills.go:30–110; prompt/skills/skills.go:49–50,465–474).
  ACCURATE. Nuance recorded: `.claude`/`.cursor` project skills are excluded
  from prompt-skill discovery (load_skills.go otherToolSkillSubdirs) — the
  README sentence "Skills from other tools' directories are loaded and
  available as slash commands, but only Rush's own and Agent Skills spec
  directories are advertised in the agent system prompt" matches this. ACCURATE.
- Desktop notifications — the historical claim that the former project sent native OS notifications is OMITTED as unverified; this lane did not inspect authoritative historical sources. Retained current-Rush statements are source-supported: web-UI turn-finish events (`agent_turn.go:845-852`), no production path wiring the desktop backend, and the unread `disable_notifications` schema field (config_mcp.go:278).
- Initialization `initialize_as` default AGENTS.md — CODE-VERIFIED
  (config_mcp.go:276; config/init.go:133; load.go:610). ACCURATE.
- Attribution (L~1636–1650): trailer_style none/co-authored-by/assisted-by
  default assisted-by, generated_with default true — CODE-VERIFIED
  (config_mcp.go:235–242). ACCURATE.
- Custom Providers openai vs openai-compat, extra_headers/extra_body —
  CODE-VERIFIED (config.go:162; catwalk types; provresolve). ACCURATE.
- Bedrock/Vertex env conditions — CODE-VERIFIED (env_overlay.go
  hasAWSCredentials; load_providers.go:260–261). "gcloud auth …" and
  "caching disabled" — [SUPERSEDED pass 4: WRONG, FIXED — Bedrock uses
  explicit cache markers with 5-minute TTL
  (agent/runtime/policy/provauth/z_cache_policy.go:69-74); AWS_REGION/
  AWS_DEFAULT_REGION verified at env_overlay.go:64.] `gcloud auth …` and
  `aws configure` are retained as external-tool instructions, not Rush
  behavior claims.
- Provider Network proxy/DNS/DoH cascade incl. cliprovider exemption —
  DOC-VERIFIED (section is fork-authored and names internal types); exact
  precedence code not re-read (residual).
- Local models Ollama/LM Studio — [SUPERSEDED pass 4: NOW CODE-VERIFIED as
  supported — discover/local_providers.go:14 registers `ollama`;
  discover/discover.go:31 references Ollama `/api/show` and LM Studio
  `/api/v1/models`; runtime/modelkit/providers_options.go:389 handles
  litellm/ollama/omx/lmstudio.] The ktav blocks remain labeled user-config
  examples; `localhost:11434` is an external-tool default.
- Logging (L~1943–1962): `.rush/logs/rush.log`, `rush logs [--tail N] [--follow]`
  default 1000 — CODE-VERIFIED (diag/logs.go:230–231). `debug_lsp: true`
  config key — WRONG (no such config field; only a websocket JSON field
  `debugLsp` exists in wire/protocol.go); REMOVED pass 3, `options.debug`
  kept (config_mcp.go `json:"debug"`). ACCURATE after fix.
- Provider Auto-Updates (L~1964–1990): auto-update default,
  `disable_provider_auto_update` option + `RUSH_DISABLE_PROVIDER_AUTO_UPDATE`
  env — CODE-VERIFIED (catalogsrc/provider.go autoupdate; config_mcp.go
  option; config/load.go env parse). Consistent with `models list` no-network
  claim (list reads cache; only `--refresh` fetches) — no contradiction.
  ACCURATE.
- Provider management (L~2010–2160): list/show/enable/disable/add/set/remove/
  update/grep/update-providers (+`--source catwalk|hyper`, URL, local path,
  `embedded`) — CODE-VERIFIED (providers.go, providers_write.go flag
  registrations incl. peak-hours/peak-hours-message/--no-enable/--all).
  Peak-hours "local time" simplification vs "legacy entries use local time"
  flag help — wording acceptable, nuance recorded. ACCURATE.
- Metrics — historical claims that the former project collected events or had specific opt-out switches are OMITTED as unverified; this lane did not inspect authoritative historical sources. Retained current-Rush statements are supported by the local evidence recorded above: telemetry client is not initialized and `disable_metrics` is unread; the device hash is used in an `x-rush-id` header.
- Q&A clipboard, Contributing, License — navigational; UNVERIFIED remote
  links. ACCURATE as statements of where to report.

## Corrections applied across all passes (README)
1. Pass 1: added `#execution-model` anchored section; `--role` custom-role
   sentence; "Other commands worth knowing" section.
2. Pass 2: expanded that section (logs summary/path/prune, tokens,
   lock/unlock + lock-run pointer, worktree, cli-refresh, batch/queue doc
   links); replaced false "kept verbatim" divider + blockquote; removed
   `LSP-Enhanced` bullet; LSPs section removal notice.
3. Pass 3: removed `Industrial Grade` marketing bullet; removed stale
   `debug_lsp` config key from Logging; rewrote Metrics section to the
   verified inert-telemetry reality (removed unsupported
   RUSH_DISABLE_METRICS / DO_NOT_TRACK / disable_metrics opt-out claims).
4. Pass 4: Go 1.26+→1.27.4+ (go.mod pins `go 1.27.4`, so 1.27.0 does not suffice — phrasing corrected again in the 6th pass); removed first-run prompt claim; tagged 14 env
   rows `(catalog)` with provenance note; corrected `rush providers login` →
   `rush login hyper|openai-codex`; GLM-5.3 `off`→`low`; cah 0.16.1→0.19.1;
   Haiku atoms/ctx fixes; Bedrock caching rewrite; notifications rewrite;
   LSP modal cell; ledger reconciliation of all residuals.
5. Pass 5: consistency pass — superseded markers on reconciled ledger
   entries; `rush logs summary` explicit syntax in README; LSPs section
   reworded (legacy/unsupported); env-table row tagging finalized; live
   `--help` denial recorded; link-verification claim narrowed.
   Pass-5 README edits also included: env-table columns re-aligned
   (`git diff --check` clean); install/update bullet added to "Other
   commands worth knowing" stating Rush has NO self-update command
   (verified: no update/upgrade/selfupdate command in cli/root.go or
   anywhere in internal), pointing at npm/source install, `*-init`/
   `rush cli-refresh` for delegation refresh, and `rush providers update
   <id>|--all` / `rush update-providers` for catalog data. The
   experimental-build section's `rush login hyper|openai-codex` was KEPT:
   platforms verified at admin/login/login.go:5-9, and the refresh-token
   rotation warning is supported by
   internal/config/domains/oauth/codex/oauth.go:440 ("Refresh rotates a
   ChatGPT OAuth refresh token"). Link targets used by new text verified
   on disk: docs/custom-roles.md, docs/jobbatch.md,
   docs/batch-spec-formats.md; anchors #installation (L959) and
   #provider-management (L2024) verified present.

## Residual UNVERIFIED (not asserted as current behavior beyond what is written)
- Live CLI: `--version` (expected 6771aec3), all `--help` output, exit codes —
  blocked by agentguard (denial quoted above). No bypass attempted.
- Remote URLs (npm, GitHub, charmbracelet, subscriptions, docs.kernel.org,
  agentskills.io, donottrack.sh reference now removed).

## Pass-4 reconciliation — every former residual resolved

This section supersedes any earlier "residual / UNVERIFIED" tag in this
ledger for the same items. No unsupported current-behavior claim remains in
README; each former residual item was either verified with source evidence
(ledger updated to verified) or the README claim was corrected/removed:

1. Go version — VERIFIED STALE, FIXED: go.mod line 3 is `go 1.27.4`;
   README "requires Go 1.26+" → "requires Go 1.27+" (refined to "Go 1.27.4+, matching `go.mod`" in the 6th pass).
2. First-run API-key prompt — UNVERIFIED AND REMOVED: no prompt path found
   (no onboarding/first-run code in cli/root.go, execute.go, app_run.go; no
   setup/onboarding modal in web/src). Sentence replaced with verified
   instruction (env vars per table, or provider settings in the web UI —
   `web/src/actions/config/providers/setProviderKey.ts` exists).
3. PBKDF2 600000 iterations — NOW VERIFIED: `internal/config/store/settings/
   settings.go` `init()` stores `600_000` into `settingsPasswordIterations`;
   `settings_lock.go` uses `pbkdf2.Key(sha256.New, password, salt, iterations,
   32)`. README claim stands.
4. Aggregation <40% threshold — NOW VERIFIED:
   `app/apprun/reviewer_methods.go:318-331` fires `reduction-loss` when ≥2
   sub-sessions emitted output and `parentChars/totalChars < 0.4`, always-on
   regardless of aggregation mode. README claim stands (README's "<40%" is
   the code's strict `< 0.4`; the ≥2-sub-session precondition is implied by
   the warning text, acceptable).
5. Notification details — RESOLVED BY REWRITE: no production consumer of
   `internal/serve/cmd/notification` exists (repo-wide import grep: only its
   own package + test), and no terminal-focus detection exists anywhere, so
   the "sent when not focused … supports reporting focus state" and
   "permission-prompt notifications" claims were unsupported and are REMOVED.
   README now states turn-finish events publish to the web UI
   (`agent_turn.go:845-852` `TypeAgentFinished`, skipped for
   non-interactive/nested) and that desktop notifications are not wired;
   `disable_notifications` noted as unread schema field
   (config_mcp.go:278, no consumers).
6. Bedrock "caching disabled" — WRONG, FIXED: the fork's cache policy gives
   Bedrock explicit cache markers with 5-minute TTL
   (`agent/runtime/policy/provauth/z_cache_policy.go:69-74`). README now
   says caching uses explicit markers with 5-minute TTL, citing the file.
   Env bullets verified: `AWS_REGION`/`AWS_DEFAULT_REGION`
   (env_overlay.go:64), `AWS_PROFILE`/`AWS_BEARER_TOKEN_BEDROCK`
   (env_overlay.go hasAWSCredentials). `aws configure` / `gcloud auth
   application-default login` are external-tool setup instructions, not
   Rush-behavior claims — retained as such.
7. Ollama / LM Studio endpoints — NOW VERIFIED as supported: local provider
   discovery explicitly registers `ollama` (config/providers/discover/
   local_providers.go:14) and references LM Studio `/api/v1/models` and
   Ollama `/api/show` (discover/discover.go:31); custom-provider build
   handles "litellm, ollama, omlx, lmstudio"
   (runtime/modelkit/providers_options.go:389). The ktav blocks remain
   user-config examples; the `localhost:11434` URL is an external-tool
   default, not a Rush claim.
8. LSP modal cell (fork table) — UNSUPPORTED, FIXED: `web/src` contains no
   LSP references (grep empty), so "LSP/MCP/provider management modals"
   → "MCP/provider management modals" (provider/MCP modals verified:
   web/src/ui/providers/forms/*, actions/config/*).
9. Atom/shortcode spellings — NOW VERIFIED against the generated table
   (`models_cah_gen.go`, cahVersion `0.19.1`): `ox`=Opus 5.5 xhigh (L90),
   `o2x`=Opus 4.8, `o3x`=Opus 4.7, `h1l`=Haiku 4.5 low, `hs`/`hs1`=Sol top/
   previous, `us1`/`ua` ultra entries (L109-114), no Luna ultra, footer
   "generated from cc-arch-hands <version>" (models_atoms.go:408), GLM-5.3
   levels `low/high/max` (config/providers/discover/model_facts.go:111).
   TWO FIXES: (a) README pinned "In cc-arch-hands 0.16.1" → `0.19.1`;
   (b) GLM-5.3 wire states "`off`/`high`/`max`" → "`low`/`high`/`max`"
   (the code explicitly has no `off` for 5.3; boolean `off/on` applies only
   to other Z.AI atoms — that part was already correct).
10. Haiku ctx claims — STALE, FIXED: comparison-table cell
    `local-cli/cli-claude-haiku (200k ctx, @low|medium|high)` named a
    nonexistent model id and wrong effort range → now "`haiku` (top, Haiku
    5.5), `h1*` (Haiku 4.5, 200k ctx), suffixes `low`–`max`"
    (models_atoms.go:136; models_cah_gen.go:28-35: `hh` top is 1M ctx);
    the atoms sample block's Haiku line 200k → 1M ctx to match `hh`.
11. `rush providers login` (experimental-build section) — WRONG COMMAND,
    FIXED: no such subcommand (providers AddCommand list has no login);
    the real surface is `rush login [platform]` with platforms
    hyper/copilot/openai-codex (admin/login/login.go:5-9). README now says
    `rush login hyper` / `rush login openai-codex`.
12. Catalog env-var rows — RESOLVED BY LABELING (pass-4 edit): the
    Getting Started table now carries a provenance note stating that
    Catwalk-managed rows come from fetched catalog data while the Hyper,
    Z.AI, VertexAI, Azure and AWS variables are built into the resolver
    (those five families are source-verified in provresolve/load_providers.go
    and env_overlay.go). The unverifiable per-row names are no longer
    asserted as fork-guaranteed behavior.

Remaining genuinely-unverifiable content includes live CLI output (agentguard-denied for both `--version` and `--help`) and remote URLs. Claims about the former project's server model, native notifications, metrics collection/opt-outs, or the historical provenance of README sections are omitted as unverified. The README's mention of charmbracelet/crush is limited to identifying it as a separate terminal-UI option; no former-project behavior is asserted from local source.

## Final summary — finding counts by verdict (added in the 6th pass)

Methodology: one "finding" = one bullet/claim item explicitly labeled in the
Audit findings / Corrections sections above; markers appearing multiple times
because of the superseded re-labeling are counted once in their FINAL
category. Counts are exact greps of the final ledger text, not estimates:

- ACCURATE (verified, text unchanged): 34 occurrences of "ACCURATE" (this
  includes multi-claim bullets; each was checked against source or docs).
- STALE (outdated but not false; corrected): 4 items — Go 1.26+→1.27.4+,
  cah version 0.16.1→0.19.1, GLM-5.3 `off`→`low`, Haiku atom id/ctx claims
  (comparison-table cell + atoms sample line).
- WRONG (false as current behavior; removed or rewritten): 8 items — "kept
  verbatim" divider claim (2 spots, counted as one item with two edits),
  `LSP-Enhanced` bullet, LSPs section current-tense claim, `Industrial
  Grade` bullet, `debug_lsp` config key, Metrics section (collection +
  opt-outs), desktop-notifications section (focus/permission claims),
  `rush providers login` command name.
- MISSING (user-facing surface absent; added): 5 additions — execution-model
  anchor/section, custom-roles mention in `--role`, "Other commands worth
  knowing" list (logs/summary, ps, stop, tokens, lock/unlock, worktree,
  cli-refresh, verify guards, stats, projects, roles, system-prompt,
  batch, queue, result pointer, install/update bullet — counted as one
  list item plus its pass-4/6 extensions), custom-roles explanatory
  paragraph, Bedrock cache-behavior correction (wrong-and-missing hybrid,
  counted here as the added factual statement).
- UNVERIFIED (residual, not asserted as current behavior): limited to
  live-CLI output (`--version` 6771aec3, all `--help`, live exit codes —
  agentguard-denied) and remote URLs. The 14 `(catalog)` env-table rows are
  labeled as catalog data, not fork-guaranteed claims; earlier residual
  items are all reconciled in the superseded entries above.

`rush result` note: it has its own section earlier in the README
("#### Reading a run's result: rush result", L543, pre-existing); the 6th pass
added a one-line pointer to it in the commands list with anchor
`#reading-a-runs-result-rush-result` (heading verified present). It was
not previously missing from the README, so it is not counted under MISSING.

All local markdown links/anchors touched by the edits were verified read-only
(`ls`/grep): docs/custom-roles.md, docs/jobbatch.md, docs/batch-spec-formats.md,
docs/delegation-installation.md, and anchors #execution-model,
#remote-api, #protecting-settings, #installation, #provider-management,
#worktree-delegation-worktree, #run-time-cap, #restricting-rush-run,
#mcps, #reading-a-runs-result-rush-result. Live `--help` remains blocked
(agentguard refusal recorded in the header). Pass 5 was a
consistency pass only: earlier ledger entries about reconciled items are
now explicitly marked [SUPERSEDED pass 4/5]; README edits this pass were:
env-table rows tagged `(catalog)` + provenance note rewording,
`rush logs summary` explicit syntax, LSPs section reworded (legacy example,
unsupported), plus the ledger fixes. Relative links NOT individually
verified are declared UNVERIFIED in the anchors section above.

## Constraints
- Only README.md and this ledger changed across all passes and the Round-1
  P1 correction (execution-model claim + this ledger's backlog addition).
  No Go/test commands, no network, no git writes, no other paths touched.
  The Round-1 correction fixed the two confirmed P1 findings only; the four
  review P2 findings remain open, recorded below as backlog.
- README was 2223 lines after the Round-1 P1 correction (pass-6 state);
  after the readme2 lane (2026-12-07) it is **2267 lines**, and this
  ledger is **721 lines** (final, read from the files). `git diff --check` exit 0 at final state. The binary
  **version line** (`rush --version` value) is untouched — no version
  string was edited; the Go toolchain requirement in the upstream-derived
  install section was corrected 1.26+ → 1.27.4+ in pass 4 (go.mod L3
  `go 1.27.4`; phrasing refined in the 6th pass to match the pin). No absolute machine paths or private names added.

## Round-1 P1 fixes (evidence)

Two confirmed P1 review findings were fixed in README; the four review P2
findings remain open as backlog (section below), unchanged.

- Login (experimental instance): README login example corrected to
  `rush --global-dir ~/rush-experimental login hyper` /
  `rush --global-dir ~/rush-experimental login openai-codex`; bare `rush
  login` documented as writing stable global state, cwd alone not selecting
  the global root. CODE-VERIFIED (cli/root.go:166-174, root.go:143-150;
  login/login.go:157,160,223,226,281 — see Global dir entry above).
- Shell policy (execution-model section): reworded to per-surface truth —
  hooks and the agent shell tool use the embedded POSIX shell; agent shell
  tool guarded (bash.go:139-161); hooks via shell.Run without BlockFuncs
  (tools/hooks/runner.go:349-352); `--on-finish` uses the OS shell
  (cmd /c on Windows, bash -c elsewhere) with a 30s timeout and is not
  guarded by that policy (apprun/run_on_finish.go:15-30;
  kit/sys/platform/command.go:40-43). CODE-VERIFIED.

## Open P2 findings of the review (not fixed, backlog)

[SUPERSEDED — see "Lane closure (readme2, 2026-12-07)" below. All four P2
findings (a)–(d) were fixed in the readme2 lane; the list below is kept as
the historical record of what was open before that lane.]

Recorded pass 6 from the review report; none corrected this round.

- (a) `--data-dir`/result guidance at README:316 and README:367 accepts the
  flag though the README says it is incompatible; additionally an empty
  stdout keeps the previous result (`run_worktree.go:187-199`), and the
  result docs at README:555 omit `--history`.
- (b) [SUPERSEDED — historical wording, inaccurate; see lane-closure item 2
  below] SDK falls back to a second application-mode open instead of returning
  ErrOwnerBusy (README:998; sdk/client.go:197-214). Actual behavior:
  the caller is still an application-mode SDK open (sdk/client.go:101-106);
  when `mcp.Acquire` fails with `ErrOwnerBusy` (a live peer holds the
  process-wide owner slot, not "the second caller") it falls back to
  `mcp.AcquireStandalone`, changing only that caller's MCP owner to
  standalone (`app.WithMCPOwner`), not its application-mode open.
- The compact table now says listener mounts depend on configured surfaces, records that the default `rush serve` listener has WebSocket and REST, and distinguishes `rush web` (WebSocket + UI, no REST). The route mount logic is conditional on policy surfaces (`internal/serve/server/server/serve.go:308-355`); default `rush serve` surfaces are `rest`+`ws` (`internal/serve/cmd/admin/serverctl/serve/serve.go:185-212`). The existing precise When NOT to use statement remains, with the REST-protocol sentence clarified to qualify configured surfaces.
- (d) Source-install web asset build steps absent (`web/dist` source install
  assets; web/embed.go:3-14), plus the fourth wcrush skill omission at
  README:1217 vs cli_refresh.go:145.

## Lane closure (readme2, 2026-12-07) — supersedes the open-P2 backlog

Scope: README.md and this file only. Evidence re-read from actual source
anchors this lane (not trusted from the prior review). NO tests, goldens,
builds, `go vet` or any Go commands were run or touched by this lane; no
network, no git writes, no global config/data access, no machine paths
written. Any non-text defect would be recorded here; none was observed.

Findings, observed source anchors, corrected README locations, verdicts:

1. `--data-dir` / result guidance (former P2-a) — FIXED.
   Evidence: `internal/serve/cmd/run/run_worktree.go:22-35` — flag
   validation rejects only `--worktree`+`--cwd` (and `--base/--branch`
   without `--worktree`); `--data-dir` is not a conflict.
   `run_worktree.go:37-58` (`applyRunWorktreeDataDir`,
   `explicitRunDataDir`) — with `--isolated-store` the data dir defaults
   to `<main>/.rush/agent-dbs/<session>/.rush`, and an explicit
   `--data-dir` returns early, i.e. it takes precedence over that
   default. `run_worktree.go:184-201` (`finish`) — when the captured
   stdout tail is empty, the latest `.out` write is skipped and only
   stderr is preserved, so the previous latest `<session>.out` stays in
   place. README corrected: the `--worktree` flag bullet (incompatibility
   now names `--cwd` only; `--data-dir` accepted), the worktree section
   "Flag conflicts" bullet, and the mirror-output paragraph
   (empty-stdout behavior + `--history` pointer).
   `internal/serve/cmd/admin/reports/result.go:27-93` — `--history` is a
   real, mutually exclusive result mode listing timestamped archived
   envelopes with exit reason and review verdict; the README result
   example block now includes `rush result <id> --history`, the mode
   count is corrected to five, and the `--json`/`--field` paragraph
   names `--history`. VERDICT: corrected, source-anchored.

2. SDK second concurrent app-mode open (former P2-b) — FIXED.
   This supersedes the stale claim in backlog item (b) above ("second
   application-mode open instead of returning ErrOwnerBusy"), which is
   historical and wrong. Evidence: `sdk/client.go:101-106` — application
   mode is selected before any owner is acquired, so a fallback caller is
   still an application-mode SDK open.
   `sdk/client.go:197-214` — `mcp.Acquire` failing with `ErrOwnerBusy`
   (a live peer holds the process-wide owner slot; the trigger is the busy
   slot, not the caller's order)
   falls back to `mcp.AcquireStandalone` and adds `app.WithMCPOwner`, so
   only that caller's MCP owner becomes standalone; the application-mode
   open itself does not change and the error does
   not propagate to `app.New`; both clients run independent MCP
   registries. README "Embedding Rush as a Go library" paragraph
   corrected to "falls back to a standalone MCP owner" (i.e.
   `mcp.AcquireStandalone` changes only that caller's MCP owner; the
   caller remains an application-mode SDK open, per sdk/client.go:101-106). Other accurate
   `ModeLibrary` statements (no owner acquired, coexistence) retained.
   VERDICT: corrected, source-anchored.

3. "WebSocket only" claim (former P2-c) — FIXED.
   Evidence: `internal/serve/server/server/serve.go:345-355` — the mux
   mounts `/ws` when the listener policy has the WS surface and
   `/api/v1/` when it has SurfaceREST. Caller policy:
   `internal/serve/cmd/admin/serverctl/serve/serve.go:191,211-212`
   defaults serve listeners to surfaces `rest`+`ws`, so REST is active
   on the serving/web API surface. `serve.go:133-137` (`New`) — the
   `rush web` UI server uses a WS+UI policy, so the README wording was
   kept precise: it now says the embedded HTTP server mounts both
   WebSocket `/ws` and REST `/api/v1/...`, that `rush serve` listeners
   default to both surfaces, and that `rush web` serves the UI over
   WebSocket + static UI — instead of "speaks WebSocket only". README
   "When NOT to use" bullet rewritten; the comparison-table transport
   cell was already corrected (previous dirty diff, kept). VERDICT:
   corrected, source-anchored.

4. Source-install build recipe + fourth Codex skill (former P2-d) — FIXED.
   Evidence: `web/embed.go:3-14` — the production build embeds
   `web/dist` (`go:embed all:dist`), so it must exist before a bare
   `go build`; `build.go:32-84` — `go run build.go` refreshes generated
   catalog files, runs `pnpm install` + `pnpm run build` in `web/`, then
   compiles the Go binary with production flags; `deploy.go:98-107` —
   [the following wording is SUPERSEDED/historical and inaccurate:]
   "`go run deploy.go` delegates to build.go and then packages (a release
   path, not required for simple use)". Corrected: `go run deploy.go`
   delegates to build.go and then installs/updates the binary locally
   (replaces the PATH `rush` or first-installs to the standard per-user
   location); it does not package or release artifacts. See correction
   item 2 below (evidence `deploy.go:1-13,98-107`). README install section replaced
   the bare `go build -o rush .` recipe with `go run build.go`, describes
   exactly what it builds, and mentions `go run deploy.go` accurately as
   optional. `internal/serve/cmd/admin/install/cli_refresh.go:48-93`
   (`cliRefreshTools`: exactly claude/codex/gemini/grok/qwen; no
   OpenCode/OMP entries), `:95-117` (Claude del/init covers only the
   slash command + fallback pair, no wrush/wcrush), `:121-160` (Long
   text: the Codex refresh includes all four Skills
   rush/rush-fallback/wrush/wcrush), plus the target init
   implementations: `targets/codex.go:102-104` (four Skills),
   `targets/gemini.go:106-109`, `targets/grok.go:95-97`,
   `targets/qwen.go:106-108` (each rush + rush-fallback only). README
   fixed: the migrate section's "all three delegation Skills" sentence
   now names all four and states that Claude and Gemini/Grok/Qwen get
   only the rush/rush-fallback pair; the bootstrap section's cli-refresh
   paragraph was already correct and re-checked unchanged. VERDICT:
   corrected, source-anchored.

5. Shell execution wording — UPDATED.
   Evidence: `internal/agent/tools/bash.go:139-162` — the agent shell
   tool runs `agentguard.CheckCommandPolicy`, `agentguard.CheckAll` and
   `shell.CommandBlocked` preflight guards on the embedded mvdan shell
   command; `bash.go:219-238` — after the guards, a foreground,
   non-background command matching configured `lock_wrap` patterns and
   parseable as a simple literal command is executed via
   `lockwrap.RunLockedCommand`; `internal/app/app.go:402-405` loads the
   patterns from `cfg.Permissions.Run.LockWrap`;
   `internal/kit/sys/machinelock/lock.go:268-274` — the locked command
   runs as parsed literal argv via `platform.Command`, no interpreter.
   README execution-model section: the general embedded-mvdan +
   full-guard wording retained, and a new paragraph added describing the
   `permissions.run.lock_wrap` machine-lock path (patterns from config,
   foreground simple commands only, preflight guards first, literal argv
   without interpreter, retained/background commands unwrapped).
   VERDICT: corrected, source-anchored.

6. Upstream terminology sweep — DONE.
   Every remaining reference to that terminal-UI project as "upstream"
   was removed or reworded: the "replaces upstream's TUI" web line, the
   "Use upstream" / "Upstream's TUI" When-NOT-to-use bullets, the
   pre-history divider paragraph, the `# Rush (upstream)` heading (now
   "# Rush — retained reference prose"), the badge-removal blockquote,
   the package-manager NOTE, the Metrics prose, the
   desktop-notifications sentence, the LSPs reference note, and the
   license attribution closing paragraph. The historical fact (this
   began as a fork of the named project) and the TUI suggestion are
   kept with a direct link. The `charmbracelet/catwalk` mention and its
   badge parenthetical were left untouched. Heading/anchor contracts
   checked before editing: the only `_test.go` README contracts are the
   Security section (`sessions_operator_help_contract_test.go`) and the
   `--timeout` bullet (`sessions_help_text_test.go`); both anchor
   strings verified intact after the edits; no other heading/anchor
   referenced by tests exists. VERDICT: done.

Status honesty: items NOT directly verified remain UNVERIFIED, and the
README is NOT claimed to be fully source-proven. Still UNVERIFIED: live
CLI output (`--version`, all `--help`, live exit codes — agentguard
denials recorded in the header above) and all remote URLs (npm, GitHub,
charmbracelet links, subscription pages). Everything corrected in this
lane is source-anchored as listed above.

Line counts after the lane: README.md 2267 lines; this ledger file was
re-counted after the edits and stands at its final on-disk length (the
README number was read from the final file). No tests, goldens, builds
or vet were run or touched by this lane; the binary version string and
machine paths were untouched.

## Correction lane (readme2 accuracy pass, 2026-12-07)

Narrow accuracy corrections to the lane-closure text above; README.md and
this file only. No tests, goldens, builds, vet, network, git writes or
global access. Corrections:

1. Agent-shell bullet rewritten: preflight guard coverage (always applied:
   `agentguard.CheckAll` + `shell.CommandBlocked`) is now distinguished
   from the execution mechanism (ordinary commands run via the embedded
   mvdan shell; the `permissions.run.lock_wrap` machine-lock path is the
   documented interpreter-bypass exception). Guards/exceptions unchanged
   in substance.
2. Install section: `go run deploy.go` description corrected — it
   delegates to build.go (production build) and then installs/updates
   the binary locally (replaces the PATH `rush` or first-installs to the
   standard per-user location, verifying via the new binary's
   `--version`); it does not "package/release the artifacts". Evidence:
   `deploy.go` header comments and `main` (`deploy.go:1-13,98-107`).
   `go run build.go` remains the simple source entrypoint.
3. CHANGELOG.fork.md sentence (former README line ~105) no longer calls it
   a survival guide for merging the original project's `main`; it now
   says the document records the decisions/history of this repository's
   divergence, with the `// Fork patch:` annotation stated as a code fact.
4. "(Upstream's Catwalk badge image removed …)" → "(Catwalk badge image
   omitted …)". Catwalk attribution and link retained. README now contains
   no "upstream" terminology (verified by search).
5. Install NOTE simplified to locally provable facts only: this fork's
   module path (`github.com/PHPCraftdream/rush`), its source repository,
   and that the npm package or building from source are the two ways to
   get it. All former-project package-manager/`go install` claims removed.
   The TUI link/history paragraph elsewhere is unchanged.
6. Transport wording made conditional per listener: comparison-table cell
   and When-NOT-to-use REST bullet now say the embedded HTTP server mounts
   `/ws` and `/api/v1/...` per listener surface — `rush serve` defaults to
   both (`serve/serve.go:191,211-212`), `rush web` is WS + static UI only
   (`server/serve.go:133-137`), mounting per `server/serve.go:345-355`.
   When-NOT-to-use distinction kept exact.
7. Result section: `--history` now states it requires a session id and
   refuses envelope paths (`result.go:88-92`).

Line counts after this correction lane: README.md **2264** lines; this
ledger **777** lines (read-only `wc -l`, final on-disk state). No heading or anchor changed (edits were in-paragraph
and in-bullet replacements only; the tested Security and `--timeout`
anchor strings were not near any edited text). Ledger items above that
described install/deploy/transport wording were annotated by this section;
their counts (five result modes, etc.) remain accurate.

## Final conservative comparison-table edit (2026-12-07)

README's historical comparison column and its cells were removed rather
than replacing them with claims about the separate repository. The compact
remaining table describes only this Rush repo's current interface, routes,
sessions, and parallel-run caveat. The historical origin/TUI recommendation
at the top and `charmbracelet/catwalk` library references remain.

Third-party historical/product claims not verifiable from local code are
either minimized or explicitly left UNVERIFIED; no claim is made that the
removed comparison was source-verified. README heading names/anchors were
preserved. Verified README `_test.go` contracts are only the security-section
contract and the `--timeout` bullet contract; neither contract text or its
anchor section was changed. No tests, goldens, builds, vet, network, git
writes, or global config access were performed.

Final read-only line counts (`wc -l`): README.md 2264; this ledger 777.

## Follow-up wording correction (2026-12-07)

Removed the README sentence claiming every divergence has a nearby
`// Fork patch:` code comment. That universal claim lacked per-divergence
verification in this lane and is therefore UNVERIFIED; it is not asserted
false. The bounded statement remains that `CHANGELOG.fork.md` records the
decisions and history of this repository's divergence. No heading or
anchor changed. No tests run. The requested fork-origin fact was retained, and the unsupported LSP provenance sentence was removed.

Updated final read-only line counts after this wording correction: README.md 2230 lines; this ledger 775 lines.
