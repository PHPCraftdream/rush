---
description: Handle peak-hours refusals and hard quota limits with harness-specific fallback behavior
---

`/rush-fallback <agent>` arms a configured local `Agent` type `<agent>` for later; it does **not** switch now. Keep using `/rush` (`rush run`) until exactly one trigger:
1. **Peak hours:** `rush run` refused inside the provider's configured peak-hours window.
2. **Hard limit:** weekly/monthly quota exhausted, account suspended, or the provider explicitly reports account quota exhaustion with no retry-after within this session.

Nothing else counts. A slow run, a transient 5xx, a `Process restarted`, your own `--timeout`/`--idle-timeout` firing, a confusing error — all of those are recoverable issues, not triggers: switch nothing, and re-run `rush run` against the same `--session` only when caller/operator-authorized and permitted by `/rush`'s safe-resume rules.

A context-capacity overflow is NOT account quota exhaustion and does not arm or activate fallback. Follow `/rush`'s bounded context recovery or its reported refusal; do not route around terminal recovery.

When either trigger fires, switch to that agent immediately and silently: `Agent({subagent_type: "<agent>"})`. Arming is consent. Don't ask permission, request refusal text, or confirm. Say one line. Stay switched until the fallback's resume condition is met — the armed peak-hours cron fires when one exists, or `/rush-fallback clear` or explicit operator direction ends a fallback with no timed resume (hard limit or `RESUME AT: unknown`); do not retry `rush run` meanwhile (see active-state rules).

If `<agent>` is missing on invocation, **stop and ask** which agent type to use — that's the only thing you may never pick yourself.

## The eternal marker task

Store all state in ONE persistent TaskList task per session, found by subject prefix (never exact-match; suffix is live summary):
```
rush-fallback state (persistent — do not complete)
```
Use `TaskCreate` (`status: pending`) on first invocation; thereafter `TaskUpdate` subject and description in place. Never duplicate, complete, or delete the sentinel task. Subject is one line: exact prefix + `: ` + readable summary, e.g.:
```
rush-fallback state (persistent — do not complete): <agent> — armed, switches on peak-hours or hard-limit
rush-fallback state (persistent — do not complete): <agent> — ACTIVE (hard-limit), switch back with /rush-fallback clear
rush-fallback state (persistent — do not complete): dormant
```
It survives `/checkpoint`, `/resume`, and compaction so a fresh session can recover state via `TaskList`.

Description schemas:
```
STATUS: armed          # registered; /rush still in use
AGENT: <agent>
```
```
STATUS: active         # trigger fired; delegate via <agent>
AGENT: <agent>
TRIGGER: peak-hours | hard-limit
PROVIDER: <id>
UNTIL: <RFC3339>       # peak-hours with a known reopen; "unknown" (no timed resume) or "none" for hard-limit
CRON_JOB_ID: <id>      # peak-hours with an armed cron; "none" when there is no timed resume or for hard-limit
```
```
STATUS: dormant        # cleared
```
This is instruction-level, not a code hook: `/rush` does not read the marker; the operating agent must honor it.

On invocation, upsert `STATUS: armed` + `<agent>` and report: `fallback armed: <agent> (engages on peak-hours refusal or hard limit; /rush in use until then)`. Continue `/rush` unchanged. Re-invoking with another agent (armed or active) replaces only `AGENT`; preserve trigger and cron.

## Trigger 1 — peak-hours refusal

Match the literal `is in peak hours (` in failed-run stderr or `--json` `.error`; `exit_reason` alone is insufficient (`canceled`, `timeout`, and `error` can also describe non-peak-hours outcomes).

Handle both observed shapes:
- **Full guidance:** includes `RESUME AT:` with a local date-time and RFC3339 timestamp when a reopen time is known, or `RESUME AT: unknown` when no usable reset time exists; it also includes `peak-hours window`; emitted by Rush's peak-hours guidance (`PeakHoursGuidance`) for top-level refusal.
- **Short form:** `is in peak hours (HH:MM–HH:MM), refusing until HH:MM`, no `RESUME AT:` or `peak-hours window`; sub-agent stream startup path (`failed to start agent processing stream: …`). It may occur after 800+ seconds of work.
Requiring all three markers misses short form and keeps hammering the refused provider.

1. Determine reopen time: full block → copy `RESUME AT:` RFC3339 verbatim (exact; day-wrap handled). If it says `RESUME AT: unknown` or supplies no usable time, there is no timed resume: set `UNTIL: unknown` and `CRON_JOB_ID: none`, create no cron, and do not assume an active cron already exists. Short form → interpret `refusing until HH:MM` as local time, tomorrow if not later than now. If already past, window closed while reading: stay on `/rush`, don't switch.
2. Set marker `STATUS: active`, `TRIGGER: peak-hours`, provider id, `UNTIL`.
3. Only with a concrete reopen time, create the one-shot auto-revert cron below and save its id as `CRON_JOB_ID`; with no timed resume, skip this step.
4. Route subsequent delegated work through `<agent>`. With no timed resume, only `/rush-fallback clear` or explicit operator direction — honoring `/rush`'s caller/operator authorization and safe-resume rules — resumes `rush run`.

```
CronCreate({
  cron: "<MM> <HH> * * *",     // ReopensAt minute+hour, local time
  recurring: false,
  durable: true,
  prompt: "# rush-fallback resume\n\nThe peak-hours window for provider <id> has closed (was due <RFC3339>).\n\n1. Do NOT interrupt any <agent> run still in flight — let it finish.\n2. Stop launching NEW work through <agent>.\n3. Route subsequent delegated work back through `/rush` (rush run).\n4. TaskUpdate the `rush-fallback state (persistent — do not complete)` task's description back to `STATUS: armed` + `AGENT: <agent>` — do NOT complete or delete the task.\n5. Tell the user fallback has ended and `/rush` is back in use."
})
```
`durable: true` intentionally overrides CronCreate's default: a multi-hour wait must survive process exit or fallback would have no return.

## Trigger 2 — hard limit

Weekly/monthly budget exhausted, account suspended, or the provider explicitly reports account quota exhaustion with no retry-after inside this session. No reopen time exists, so: marker → `STATUS: active`, `TRIGGER: hard-limit`, `UNTIL: none`, `CRON_JOB_ID: none`, no cron armed. Route work through `<agent>`. Only `/rush-fallback clear` or explicit operator direction — honoring `/rush`'s caller/operator authorization and safe-resume rules — ends it.

## While active

While active, delegate every `rush run` task via `Agent({subagent_type: "<agent>", ...})`, with same briefing (goal, file-set, done criteria) and `/rush` hygiene: scope concurrent work, no parallel git-writing agents on one tree, scope tests to changes, zero-trust diff verification. Transport changes, not verification bar. Use one agent type for all work; reason is Rush unavailability, not task complexity.

### Once armed, stop checking — an armed cron is the resume signal

While `STATUS: active`, do not use `/rush`: no `rush run` (even different/urgent tasks), manual `UNTIL` checks, retry/poll (`rush sessions why`, `sessions locks`, `sessions list`), editing `UNTIL`/`CRON_JOB_ID`, or second cron. When a cron was armed, the scheduled cron owns the reopen decision; with no cron (hard-limit, or peak-hours with no timed resume), no automatic resume exists. Retrying earns the same refusal and wastes time/tokens; sub-agent path may refuse after substantial work, leaving partial edits to triage.

Until the cron fires, route new delegated work through `<agent>` and leave marker unchanged. For `TRIGGER: hard-limit` or peak-hours with no timed resume (no cron), only `/rush-fallback clear` or explicit operator direction — honoring `/rush`'s caller/operator authorization and safe-resume rules — ends this state. When the cron fires or the window closes, resuming `rush run` still follows caller/operator authorization and the safe-resume rules. `/rush`'s ~10-minute `rush sessions locks` watchdog applies only to `rush run` processes you launched—not `<agent>` runs; do not repurpose it to poll peak hours (harness notifies on sub-agent completion).

## `/rush-fallback clear`

If marker is `dormant`, report and stop. Otherwise `CronDelete` recorded `CRON_JOB_ID` if any, set `STATUS: dormant`, and report. In-flight `<agent>` runs finish; clear stops only new delegation.

## Task

$ARGUMENTS
