# Settings lock and the trusted-UI write exception

## 1. Overview

The settings lock lets a user forbid changes to settings while work is in
progress. Locking stores a PBKDF2-SHA256 password hash in the `sync_rev` key of
the global or workspace settings document
(`internal/config/store/settings/settings_lock.go`: `HashPassword`, `VerifyPassword`,
`LockSettings`, `UnlockSettings`). While a lock hash is present, the write
guard vetoes protected writes with `ErrSettingsLocked` (or `ErrWrongPassword`
when a process password is configured and does not match). OAuth token refresh
writes and `recent_models.*` writes persist through their own pre-existing
exemption mechanisms and are unaffected.

While a lock is set, a reload also keeps the previous `hooks` and `permissions`
blocks: Rush never writes them, so a change on disk is a direct edit. Direct
edits of `providers` and `mcp` are detected by their own signature (section 1a).

## 1a. Signatures

The global-data and workspace settings documents carry two signatures. Both are
reserved keys and are obfuscation, not cryptographic protection.

| Key | Covers | Checked |
|---|---|---|
| `cache_rev` | `models`, custom `roles` | always (unsigned is accepted only without a lock) |
| `cache_tag` | `providers`, `mcp` | only while a lock is set |

`cache_tag` is separate so that hand edits of providers stay free while nothing
is locked. It ignores number spelling, which Ktav rewrites on disk.

A mismatch under a lock:

- Start-up records `ErrProvidersEditedDirectly`; commands refuse to run.
  `rush lock` and `rush unlock` still work.
- Reload is refused as a whole, before any provider value is expanded by the
  shell, so the previous configuration stays in effect.
- Later writes by Rush leave the stale signature, so they never accept the edit.
- Repair: unlock, fix the file, lock again.

Who keeps `cache_tag` valid (`Store.SealSections` signs a write only if a lock
exists and the previous bytes verify):

| Write path | Where |
|---|---|
| Set / remove of a config field (CLI, web UI, API key, `login`, peak hours, context window, Codex headers) | `cfgstore/write.go` |
| OAuth token refresh, Codex refresh and journal recovery | `oauthcred/store_oauth.go` |
| MCP add, replace, remove, enable, disable | `mcpstore/store_mcp_transaction_apply.go` |
| `rush lock` | `settings/settings_lock.go`; the first lock also signs the other document |
| Load of a file locked before `cache_tag` existed | `Store.SealUnsignedSections`; skipped with a wrong process password |
| Ktav migration | copies the key as is |

`rush migrate` rewrites only `options`. Model discovery writes its own cache
files, not the settings documents.

Limits: project files (`rush.json`, `.mcp.json`) and `GlobalConfig()` are not
signed. A document locked before `cache_tag` existed is signed as it is at the
next start, so an edit made before that start, including removal of the key, is
accepted then. A running process refuses a removed key. A Rush build without
`cache_tag` that writes providers or MCP under a lock leaves the signature stale.

Task #57 adds one narrow exception: a write that arrives through the
web server's UI-authenticated listener can present a per-call
`SettingsAuthorityTrustedUI` authority (`internal/config/model/settings_authority.go`),
which lifts ONLY the settings-lock veto for that single write call. Everything
else about the lock — and everything else about the write pipeline — is
unchanged.

## 2. The write pipeline

`ConfigStore.guardSettingsWriteForAuthority`
(`internal/config/store/settings/settings_lock.go`) checks, in order:

1. **Reserved keys (always).** Any write touching `sync_rev`, `cache_rev` or
   `cache_tag` (`reservedSettingsKeys`) is refused for every authority.
2. **`recent_models.` exemption (always).** If every key in the write starts
   with `recent_models.`, the write proceeds for every authority.
3. **Settings-lock veto (guarded only).** Otherwise the write consults the
   current lock sources (`checkExternalSettingsSources`, which re-reads the
   global/workspace lock hashes under the write lock). This is the ONLY check
   that `SettingsAuthorityTrustedUI` skips (`liftsSettingsLock`).

What is NEVER lifted by any authority, including the trusted-UI one:

- Reserved `sync_rev` / `cache_rev` writes.
- Model-integrity `cache_rev` signing (`applyModelsIntegrity`).
- CAS / atomic commit of the settings document.
- Scope and path ownership rules (which file a write targets and who owns it).
- Interprocess locks around settings files.
- Atomic commit / reload semantics after a successful write.
- Failure outcomes: a refused write still returns `ErrSettingsLocked` and still
  emits an audit event with a refused outcome.

## 3. Where the trusted-UI authority comes from

The authority is derived from the transport, and from nothing else:

- ONLY the standard UI listener (the `uiAuth` server) grants it. On that
  listener every connection passes `Auth.Middleware` — verifying the session
  cookie or Bearer token — before the WebSocket upgrade is accepted.
- The trusted-UI gate lives in `hub.NewGate` (`internal/serve/server/hub/gate.go`),
  the WS gateway the server mounts in `internal/serve/server/server/serve.go`
  (there is no `Server.handleWS` method anymore). In `newClient` handling,
  when the gateway's `uiAuth` flag is set — i.e. only on the standard UI
  listener, where `Auth.Middleware` has already verified the operator's
  session cookie or Bearer token before the upgrade completed — the gate sets
  `Client.trustedSettingsWrite = true` on that one connection
  (`internal/serve/server/hub/gate.go`, UI-auth authority block); the accessor
  `Client.SettingsWriteAuthority()` returns `SettingsAuthorityGuarded` for
  every other client: policy serve / API listeners, synthetic clients, CLI and
  agent-facing writes, and unauthenticated connections.
- No JSON field, HTTP header, loopback source address, missing Principal, or
  the WebSocket transport itself can produce the trusted authority. The
  config-writing WS handlers (`internal/serve/server/ws/wsconfig/config.go`,
  `models.go`, `providers.go`) simply
  thread `c.SettingsWriteAuthority()` into the store calls, so a guarded
  client gets today's behavior with zero policy changes.
- Holding the full UI token or cookie means operator authority over that
  listener; it is not proof of a physical person.

## 4. MCP mutations

MCP configuration mutations must go through the current Owner
(`internal/agent/tools/mcp`). The TrustedUI variants —
`Owner.DisableServerTrustedUI`, `EnableServerTrustedUI`,
`AddServerTrustedUI`, `ReplaceServerTrustedUI`, `RemoveServerTrustedUI`
(`internal/agent/tools/mcp/mutation_fallback.go`) — reuse the identical lifecycle
machinery as their guarded counterparts and honor the same invariants:

- owner identity and `ConfigStore` binding,
- leases before lifecycle locks,
- admission checks and epoch fencing,
- pending-add handling,
- uncertainty fencing,
- token-conditional enable rollback,
- persist-before-invalidate ordering.

The trusted authority reaches exactly one place: the durable persistence
seam — the `Persist*WithAuthority` methods on `ConfigStore`
(`internal/config/store/mcpstore/store_mcp.go`). All lifecycle decisions are made before it,
unchanged.

## 5. Audit

`config.SettingsEvent` gained a `Source` field (`internal/config/store/settings/settings.go`).
It is either `""` (ordinary writes) or the fixed token `"ui"` (trusted-UI
writes, via `settingsAuditSource` in `internal/config/model/settings_authority.go`).
It never carries secrets, credentials, or user identifiers. The CLI audit sink
(registered with `config.SetSettingsAuditSink` in `internal/serve/cmd/cli/cmdkit/appopen.go`,
function `SetSettingsAudit`) records the `source` label alongside `scope` and
`outcome`.

## 6. Guarantees against bypass windows

- The authority is a **per-call parameter** on the `*WithAuthority` write
  methods (`internal/config/store/cfgstore/write.go`, `cfgstore/models.go`,
  `internal/config/store/oauthcred/store_oauth.go`,
  `internal/config/store/mcpstore/store_mcp.go`). There is no
  process-wide toggle, no context key, and no temporary unlock mode to
  forget to re-arm.
- The zero value of `SettingsWriteAuthority` is `SettingsAuthorityGuarded`,
  so every existing caller inherits the old behavior.
- A concurrent CLI or agent write keeps hitting the same veto, because each
  write re-reads the lock sources (`checkExternalSettingsSources`) under its
  own write lock at commit time. There is no cached "unlocked" decision that
  another process's write could slip through.

## 7. Testing map

- `internal/config/settings_authority_test.go` — pins the authority type
  itself: zero value is guarded, only trusted-UI lifts the settings-lock
  veto, reserved keys and recent-models rules apply to every authority, and
  the audit source mapping (`""` / `"ui"`).
- `internal/serve/server/server/handlers_config_lock_trusted_test.go` — pins that the
  UI-authenticated listener path actually carries the trusted authority into
  config writes under an active lock, and that non-UI transports do not.
- `internal/agent/tools/mcp/trusted_ui_test.go` — pins the TrustedUI Owner
  variants: lifecycle invariants hold and only the durable persistence call
  carries the trusted authority.
- `internal/serve/server/ws/wsconfig/handlers_config_lock_test.go` (pre-existing) — pins the
  guarded path: writes under lock are refused exactly as before.
- `internal/config/settings_lock_exemptions_test.go` (pre-existing) — pins
  the `recent_models.*` and OAuth refresh exemptions that stay.

## 8. Out of scope / unchanged

- The CLI lock/unlock commands and password verification (`LockSettings`,
  `UnlockSettings`, `VerifyPassword`, `CheckPasswordAgainstDisk`,
  `CheckProcessPassword`) are unchanged.
- The web UI cannot unlock settings without the password; the trusted
  authority lifts only the lock veto for individual writes, it is not an
  unlock.
- Weekly peak-hours scheduling is explicitly a separate task and is not part
  of this change.
