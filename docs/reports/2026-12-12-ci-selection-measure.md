# CI selection cost of typical edits (measured 2026-12-12)

Source: read-only research lane `cisel` (task #390), run on `origin/main` `24c87e898`. Observations come from the offline CI planner and from archived CI job timings; every claim the lane could not verify is marked UNVERIFIED or UNMEASURED. The two hypotheses at the end were checked afterwards: the first (moving the root-to-app test) is blocked by a test-only seam in the agent root, the second does not hold (see the note at the end).

**Task #390 — CI selection cost at `origin/main` `24c87e898`.** A production edit to a private `internal/agent` method selected **60 packages**; an edit to a runtime leaf with only two immediate importers selected **65**. Neither fell back to full CI. The strongest measured cut is a **test import**, not a production file move.

**Observed selections.** Counts are distinct packages, not jobs: Linux, Darwin and Windows selected identical names in each row. `D/P/T` = direct owner / reverse importer reachable using production imports alone / additional importer reachable only through at least one test import. No policy rule added packages to these eight closures. `race` includes the agent root, whose race pass runs in its own job.

| Edit: changed package / file | Selected; D/P/T | Heavy packages or groups selected | Native reason; race | Full? | CI jobs and measured duration |
|---|---:|---|---|---|---|
| 1. `internal/agent/agent_turn_step.go` | **60**; 1/53/6 | agent, app, CLI, server | `race_roots`; 1 | No | B+U+A+W; exact mix UNMEASURED |
| 2. `internal/agent/runtime/batch/batchinst/gate/finalization_gate.go` | **65**; 1/58/6 | same as 1, plus gate and four runtime importers | `race_roots`; 6 | No | B+U+A+W+R; exact mix UNMEASURED |
| 3. `internal/config/load.go` | **116**; 1/109/6 | config, agent, app, CLI, server, tools/mcp | `native_required_prefixes`; 50 | No | **B+U+A+W+R; exact selection matched:** U 15:42, A 15:06, W 1:22:39, R 2:44 |
| 4a. `internal/session/session_notice_store.go` | **103**; 1/89/13 | session, agent, app, CLI, server; **not** config | both keys; 44 | No | B+U+A+W+R; exact mix UNMEASURED |
| 4b. `internal/session/jobbatch/engine.go` | **137**; 1/117/19 | session, agent, app, CLI, server; config and tools/mcp through tests | both keys; 70 | No | B+U+A+W+R; exact mix UNMEASURED |
| 5. `internal/app/app.go` | **60**; 1/49/10 | app, CLI, server; **agent through tests** | `native_required_prefixes`; 1 | No | B+U+A+W; exact mix UNMEASURED |
| 6. `internal/agent/agent_turn_step_test.go` | **1**; 1/0/0 | agent only | `race_roots`; 1 | No | B+U+A+W; W skips exact agent; exact mix UNMEASURED |
| 7. `docs/ci-speed.md` (no Go owner) | **0**; 0/0/0 | none; no embed, mapping, testdata or static test reader | none; 0 | No | **B only**, not zero CI; docs-only duration UNMEASURED |

**Where the time went.** Main quick run `48763461510` (Dec 11, `bec83fa6a`) changed WebSocket code, not config. Its archived plan matched row 3 **by package name on all three OSes and by race set**, not just by count. Its times are observations for that selection, not predictions for other rows.
- **B**, common even to docs: plan **0:33**, checks **5:29**, Windows native lint **14:25**, ktav-purity Ubuntu **0:24** / Windows **1:23**, licenses **1:04**, ci-gate **0:09**. Checks include repository-wide build, vet and lint. Windows lint alone spent **6:34 saving its build cache**, versus **3:56 linting**. Jobs overlap; do not sum them as wall time.
- **W** = Windows native. Its sequential selected-package step took **1:20:26 of 1:22:39**; the API does not split it by package. **U** = test-ubuntu: app group **4:49**, CLI **2:31**, catch-all **2:08**, disk cleanup **1:54**, server/session and permission/config groups **1:11 each**. **A** = agent-ubuntu: eight batches **3:16**, whole-root race **11:06**. **R** = separate race-ubuntu, excluding exact agent. The ordinary Ubuntu catch-all also includes exact agent; tier-1 Windows explicitly skips it (`.github/workflows/ci-tests.yml:151`, `:278`, `:333`, `:534`).
- Historical main full run `43041635528` (Nov 11; **not** substituted for tier-1): U **26:21**, A **10:28**, R **6:28**; Windows plan **0:26**, shards A/B/C/D **31:12 / 17:43 / 39:38 / 24:51**, Windows agent **16:32**, summary **0:23**. Its longest shard was C. `docs/ci-speed.md:83` is a local Windows remeasurement, not current CI job timing.
- **Why it widens:** selection follows package imports, not symbols. Row 1's callbacks are private (`internal/agent/agent_turn_step.go:34`); the leaf in row 2 has just `batchcore/finalize` and exact agent as immediate importers, the latter importing it in tests. Production edits take the transitive union of normal, internal-test and external-test imports (`.github/scripts/ci_plan/golist.py:109`, `:193`). `race_roots` widens **jobs**; `native_required_prefixes`, `native_suffixes` and OS presence differences route native coverage. A nonempty Windows set also schedules W. Darwin is enumerated but its runner is disabled; `heavy_allowed` is true even for docs (`.github/scripts/ci_gate_decide.py:172`).
- `core_prefixes`, `fanout_max_packages` and `fanout_max_ratio` **do not force full**. Actual full causes: `always_run` CI machinery, root `go.mod`/`go.sum`, Windows filename evidence or `selector_full_patterns` together with exact agent selected on Windows, or explicit `full=true` / `full-ci`. The Windows exception is executable despite the policy's documentation-only comment (`.github/scripts/ci_plan/selector.py:413`, `:484`; `.github/workflows/ci.yml:77`).

**Exact package names and reasons.** Each eight-character signature below corresponds, in order, to the eight table rows: `d`, `p`, `t` as above; `-` absent. Prefix shorthand: `I=internal`, `A=I/agent`, `R=A/runtime`, `B=R/batch`, `C=I/serve/cmd`, `S=I/serve/server`, `J=I/session`. Braces enumerate exact suffixes, not recursive globs; `.` is the module root.
```text
dpppptd- A                         pppppd-- I/app                       ----d--- J/jobbatch
pppppp-- . sdk C/admin/{diag,install,install/targets,login,migrate,reports,serverctl/api,serverctl/api/remote,serverctl/api/runs,serverctl/api/sessions,serverctl/queuecmd,serverctl/serve,settings} C/{cli,cli/cmdkit,cli/cmdkit/out,cli/cmdtest,modelctl/models,modelctl/models/opts,modelctl/models/use,modelctl/ping,modelctl/providers,modelctl/providers/peakhours,run,run/finish,run/wtree,sessions,sessions/cleanup,sessions/live,sessions/live/locks,sessions/report/audit,sessions/report/batch,sessions/report/cost,sessions/sesskit,sessions/state,sessions/view,sessions/view/scan} S/{listener,rest/api,rest/apibatch,rest/servertest,server,server/r15bfixture,wire/finalgate,ws/wsapi,ws/wsconfig,ws/wswork}
pppppt-- I/app/{appbatch,apprun,apprun/review}    ttptpt-- C/modelctl/models/atoms    ttpttt-- C/cli/cmdkit/journal
tttttt-- I/app/itest C/cli/{batchclitest,clie2etest,cmdkit/proc}
-d------ B/batchinst/gate           -pppp--- B/batchcore/finalize R/{bground,exec/sessionowner,interrupt}
--d-t--- I/config                   --t-p--- A/provider/codexprovider    --t-t--- A/safety/lockwrap
--p-p--- A/provider/nettransport B/batchexec/batchdispatch A/{tools,tools/fs,tools/toolcore} I/serve/client/proto S/{apiauth,hub}
--p-t--- A/{prompt,prompt/commands,prompt/skills,runtime/policy/promptcache,tools/hooks,tools/mcp,tools/mcp/mcpdial} I/app/{apprecovery,projects} I/serve/ops/deploy
--ppp--- B/{batchadapter,batchadapter/delegation,batchcli,batchcore,batchcore/modelcontrol,batchexec,batchexec/childagent,batchexec/childagent/state,batchflow,batchinst,batchinst/diskport,batchinst/installwire,batchlife,batchmeta} R/{contract/agentcall,exec/drainctl,exec/mailbox,exec/responsesws,exec/sessionprompt,exec/titlegen,exec/toolset,exec/turnstep,modelkit,policy/callbeat,policy/clibridge,policy/provauth,policy/retrycls,policy/supervision,policy/toolwrap,policy/usage,wakectl}
---dp--- J                          ---tp--- J/{batch/finholds,batch/sessionbatch,run/sessionrun,state/sessionfacts,state/sessionwake}
---tt--- J/{batch/sessionbatchread,state/sessionhosts}
----p--- cmd/batchlab A/provider/{cliprovider,cliprovider/clipmcp,cliprovider/clipstream} S/wire J/{batch/findebt,batch/finfacts,jobbatch/lab,jobbatch/lab/controlled,jobbatch/lab/process,service,service/components/sessguard}
```

**Sprint 1 hypotheses, in priority order.**
1. Move the app-wiring integration test at `internal/agent/supervision_notice_binding_app_test.go:16` to the app integration-test owner, preserving its assertions. **Observed counterfactual:** removing only the root→app test-import edge in memory reduced row 5 **60→55**, dropping agent, appbatch, apprun, apprun/review and app/itest. That removes the condition for A, including its measured **11:06** race step. **UNVERIFIED:** the relocated test's final graph and wall-clock saving; Windows may still dominate.
2. Move pure step-classifier tests such as `internal/agent/step_progress_test.go:29` beside `turnstep`, keeping root wiring coverage. An actual `turnstep/tool_flight_test.go` test-only control selected **one leaf, no agent**; a production `turnstep/step_progress.go` control selected **62**, including agent. This supports localizing **test iteration**, not promising cheaper production edits. **UNVERIFIED:** per-package Windows times, new test durations, and any general “short root run” claim.

**Command audit.** Shell notation below factors repeated arguments; all completed with exit **0** except the first cleanup attempt (**1**). No tests, CI dispatches, watches or git writes. Eight `gh api` GET invocations, no pagination or job logs.
```sh
git rev-parse HEAD origin/main && git ls-remote origin refs/heads/main
git ls-tree --name-only HEAD:internal/agent | rg '^[^/]+\.go$' | rg -v '_test\.go$'; git ls-tree --name-only HEAD:internal/session/jobbatch | rg '\.go$' | rg -v '_test\.go$'; rush lock list
git diff --name-only bec83fa6a^1 bec83fa6a; git diff --name-only HEAD^1 HEAD; git ls-tree --name-only HEAD:internal/agent | rg '^agent_codex_recovery.*_test\.go$'; for d in app config session; do git ls-tree --name-only HEAD:internal/$d | rg -v '_test\.go$' | rg '\.go$'; done
git ls-tree --name-only HEAD:internal/agent | rg 'codex_recovery|reaction_component|contract_bridge|disk_provider_capability'; rg -n '^(func|type|const|var) ' internal/agent/{reaction_component,batch_install_ingress,disk_provider_capability}.go; git ls-tree -r --name-only HEAD internal/agent/runtime | rg '/retrycls/|/transportnote/'; git ls-tree --name-only HEAD:internal/agent | rg -c '_test\.go$'
rg -n '^(func|type|var|const) ([A-Z]|\([^)]*\) [A-Z])' internal/agent/{agent_codex_recovery,agent_turn_step,agent_turn_stream,agent_turn,coordinator_summarize}.go; git ls-tree --name-only HEAD:internal/agent/runtime/policy; rg -l 'runtime/policy/transportnote"' -g '*.go'
git ls-tree --name-only HEAD:internal/agent/runtime/exec/turnstep; rg -l 'runtime/exec/turnstep"' -g '*.go'; git ls-tree --name-only HEAD:internal/agent | rg 'step.*test.go' | rg -m 5 '.'; git ls-tree --name-only HEAD:internal/session; git ls-tree --name-only HEAD:internal/config | rg '\.go$' | rg -v '_test\.go$'
rg -l 'runtime/exec/watchdog"' -g '*.go'; git ls-tree --name-only HEAD:internal/agent/runtime/exec/watchdog; rg -n 'watchdog\.|stall' internal/agent/agent_turn_step.go -m 6; rg -n '^func' internal/agent/agent_turn_step_test.go -m 6; rg -n '^(func|type|const|var) ' internal/agent/agent_turn_step.go
git diff --name-status bec83fa6a HEAD; git diff -U0 bec83fa6a HEAD -- '*.go' | rg '^(@@|diff --git|[+-](import|//go:|// \+build|package |\s*"|\s*[a-z][A-Za-z0-9_]* "))'; rg -n '"github.com/PHPCraftdream/rush/internal/app"' internal/agent --maxdepth 1 -g '*_test.go' -m 1 | rg -m 6 '.'; git diff --quiet bec83fa6a HEAD -- .github go.mod go.sum
mkdir -p .rush/tmp; python -I .rush/tmp/graphs390.py "$(git rev-parse --path-format=absolute --git-common-dir)/../.rush/tmp/golock.sh"
# Child argv, serially for linux/amd64, darwin/arm64, windows/amd64; CGO_ENABLED=1; $wrapper resolved absolute:
capm 2g bash "$wrapper" env GOMEMLIMIT=700MiB go list -deps -test -json ./...
python -I .rush/tmp/cisel390.py  # twice: turnstep control, then gate leaf. Synthetic gitinput.Change; real CLI main and gate adapter.
# CLI argv per input: --base HEAD --head HEAD --go-list-json linux=.rush/tmp/linux.json --go-list-json darwin=.rush/tmp/darwin.json --go-list-json windows=.rush/tmp/windows.json --out .rush/tmp/sel390.json
jq -r 'select((.ImportPath|contains("/internal/agent/runtime/")) and (.ForTest==null) and (.ImportPath|endswith(".test")|not) and ([.Imports[]?|select(startswith("github.com/PHPCraftdream/rush/"))]|length)==0) | .ImportPath' .rush/tmp/linux.json
git ls-tree --name-only HEAD:internal/agent/runtime/policy/agenticfetch; rg -l 'runtime/policy/agenticfetch"' -g '*.go'; rg -l 'runtime/batch/batchinst/gate"' -g '*.go'
a=repos/PHPCraftdream/rush/actions; m="$a/workflows/ci.yml/runs?branch=main&status=success&per_page=100"
gh api "$m" --jq '.workflow_runs | group_by(.display_title) | map({title:.[0].display_title,id:.[0].id,head:.[0].head_sha,date:.[0].created_at})'
gh api "$a/workflows/ci.yml/runs?status=success&per_page=100" --jq '[.workflow_runs[] | select(.display_title=="ci [full]") | [.id,.head_branch,.head_sha,.created_at]][:1]'
for id in 48763461510 43041635528; do gh api "$a/runs/$id/jobs?per_page=100" --jq 'def dur: (.completed_at|fromdateiso8601)-(.started_at|fromdateiso8601); .jobs[] | select(.conclusion!="skipped") | [.name,.conclusion,dur,([.steps[]|select(.conclusion=="success" and .completed_at!=null)|[.name,dur]|select(.[1]>=30)]|tostring)]|@tsv'; done
gh api "$m" --jq '[.workflow_runs[:12][]|[.id,.display_title,.event,.run_attempt,.created_at,.head_sha[:9]]]'
gh api "$a/runs/48763461510/artifacts?name=ci-plan" --jq '.artifacts[] | [.id,.expired,.size_in_bytes]|@tsv'; python -I .rush/tmp/confirm390.py 16512050313  # child: gh api "$a/artifacts/16512050313/zip"
gh api "$a/artifacts?name=shard-assignment&per_page=1" --jq '.artifacts[]|[.workflow_run.id,.workflow_run.head_branch,.workflow_run.head_sha[:9],.created_at]|@tsv'
# First rm with "--": exit 1 (shell rejected separator); retry:
rm .rush/tmp/{graphs390.py,cisel390.py,confirm390.py,sel390.json,gate390.json,linux.json,darwin.json,windows.json} && rmdir .rush/tmp .rush && git --no-optional-locks status --porcelain=v1 --untracked-files=all && git rev-parse HEAD origin/main
```
**Final state:** status output empty; HEAD and `origin/main` identical. No repository files changed, no scratch retained, no local command reached 30 minutes.

## Follow-up note (orchestrator, 2026-12-12)

- Hypothesis 1 (move `supervision_notice_binding_app_test.go` to `internal/app/itest`) is blocked: the test uses `supervision_notice_binding_export_test.go`, a test-only seam in package `agent` (`SupervisionNoticeStoreForTest`, `NewSupervisionNoticeProbeForTest` over the unexported coordinator, the supervision state and the sub-agent driver registry). Moving the test needs a small exported diagnostic accessor in production code or a split of that seam: input for the Sprint 1 cut (#377).
- Hypothesis 2 does not hold: `step_progress_test.go` uses unexported root classifier and coverage types, so it tests root code, not `turnstep`.
