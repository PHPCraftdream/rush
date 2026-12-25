# API tool permissions

API token permission mode controls tool calls made during API-originated runs. The token's selected mode is captured for the run and applied through the server's permission policy; it is separate from the request's API scope.

| Mode | Behavior |
|---|---|
| `ask` | Default. A tool permission request is listed by `GET /api/v1/permissions` and published as a `permission_request` event. The caller can allow that request once or deny it. If no decision arrives within five minutes, the broker denies it. |
| `readonly` | Does not prompt. Allows only the fixed read-only tool list and read-like actions; other tool/action combinations are denied. |
| `auto` | Automatically allows tool calls for the run. Token creation requires `admin` scope for this mode; the run backend also permits it for a non-admin token only when the listener sets `allow_auto_approve`. Use with care. |

The readonly allowlist currently consists of `fs_find`, `fs_grep`, `fs_list`, `fs_read`, `git_read`, `glob`, `grep`, `ls`, `rush_info`, `rush_logs`, `sourcegraph`, and `view`. The action must be empty, `read`, or `list`; other actions are not treated as read-only. The allowlist is implemented in `internal/agent/safety/permission/session_policy.go` and may not coincide with tools called “read-only” in other contexts.

## Precedence between live modes

A mode stays live while its run, or the work the run detached, is live. When several runs on one session are live, the strictest mode applies to all of the session's calls, including its sub-agents': `readonly`, then `ask`, then `auto`. A newer `auto` run therefore does not loosen an older `readonly` or `ask` one until that work ends. A run that fails to start leaves the earlier live modes and their permission recipients in place.

While `ask` applies, earlier auto-approval of the session (for example from a web UI turn) and the server's skip-permissions override grant nothing: the call is sent to the ask run's permission requests. This includes calls of a web turn made on the session in that time. Three things still grant without a question:

- an operator's `PreToolUse` hook that allows the call;
- tools listed in `permissions.allowed_tools`;
- stored "always allow" rules of the session.

A restricted-run allowlist still denies what it does not list. Tools and commands that never request permission (read-only tools, safe read-only shell commands) run as before.

## WebSocket commands

WebSocket has no permission prompts and no readonly policy: agent work started there is auto-approved. A token therefore gets it only when it may auto-approve (mode `auto` with `admin` scope, or a listener with `allow_auto_approve`). For any other token these commands are refused with `forbidden: token permission mode does not allow agent work over WebSocket`: `send_message`, `interrupt_and_send`, `inject_message`, `rerun_message`, `summarize_session`, `initialize_project`, `batch_add`, `batch_answer`, `batch_drain`, `update_todos`, `set_system_prompt`, `update_message_content`, `update_message_thinking`, `update_message_part`. Scope checks still apply. `create_session` and `fork_session` work but never arm auto-approval for such a token. Use the REST API to run with `ask` or `readonly`. The web UI of `rush web` is not affected.

## Permission broker and REST endpoints

The API permission broker observes requests registered to an active API run, emits permission requests, and applies the decision through the existing permission service. Pending requests are scoped to the owning token, unless the caller has `admin` scope.

Requests of the run's sub-agents belong to the run too: `session_id` is then the sub-agent's session and `run_id` the run. Batches (`POST /tasks`, `POST /batches`) of an `ask` token are registered under the token's service session with `run_id` `batch-ask:<token id>`; if no broker can take them the submission is refused.

The `permission_request` event is sent on the SSE stream of the run's session (`GET /api/v1/sessions/{id}/events`, `read` scope), also for sub-agent requests; its data is the same object `GET /api/v1/permissions` returns. It is not sent over WebSocket, where no run uses `ask`.

- `GET /api/v1/permissions` lists pending requests visible to the caller. Optional `?session=<id>` filters by session; it must occur no more than once.
- `POST /api/v1/permissions/{id}` accepts JSON `{"decision":"allow"}` or `{"decision":"deny"}`. Both routes require `run` scope.
- `allow_session` is not accepted. An unsupported decision receives 400.
- A missing request receives 404; a request already decided receives 409. If the broker or principal is unavailable, the handlers return 404 (not 503).
- Work a run detached (a sub-agent, a detached batch call, a background job) can outlive the run's `succeeded` status. The run's permission mode and registration stay until that work ends, so its requests are still listed under the ended run's `run_id`. The next run on the session is accepted meanwhile.
- A pending request is denied when the run registration ends, the broker is unavailable/stops, or the five-minute timer expires. The permission service itself has no API timeout; the broker owns this timeout.

## Workspace and approval safety

The API operates against the one workspace selected when `rush serve` starts. Permission modes are not a filesystem or process sandbox. In particular, `readonly` is constrained by the API session policy's tool/action allowlist; do not assume a token binding or workspace selection confines an allowed tool's effects. `auto` is logged when used. Avoid auto-approval unless the remote caller and workspace are fully trusted.

An admin scope alone does not silently change an `ask` token to `auto`; the token must use `auto` mode, and the listener policy must still allow it unless the token has admin scope. Conversely, non-admin `auto` mode is rejected at run start unless `allow_auto_approve` is enabled on that listener.
