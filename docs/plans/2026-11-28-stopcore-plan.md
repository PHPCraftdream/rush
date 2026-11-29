# rush stop, part 1: design record

Scope of this change: the stop record and its checks, the `rush stop` command, the refusal of new `rush run` and `rush lock run` work, and the docs page `docs/stop.md`. Part 2 (running agents check the stop before each model step and tool call, hand control up with the reason, hold background shells and wake schedules) is a separate change.

## Design

1. **Record.** `internal/kit/fs/stopcontrol` keeps one JSON record per data directory (`stop.json`): UTC `end`, `created_at`, `reason`, `scope` (`global` or `local`) and optional password-lock metadata (salt, hash, iteration count). The global record lives in the global data directory, a local record in the effective workspace data directory (the same resolution as `rush run`, including `--data-dir`, `options.data_directory` and linked worktrees). A global stop wins over a local one.
2. **Fail closed.** A record that cannot be read or fails validation counts as a stop in force (reason `unreadable`). A missing record means no stop and creates nothing on disk: no data directory, no lock file.
3. **Mutation lock.** Every change (set, extend, lift, expiry removal) runs under a per-record OS file lock, a sidecar named after the record in the same directory (never in a temporary root), so processes with different temp directories still share it. The password of a locked stop is verified while that lock is held.
4. **Password lock.** `--lock` stores a salted PBKDF2-HMAC-SHA256 hash (standard library, 600000 iterations, bounds enforced on read). Replacing or lifting a locked stop needs the password; three wrong stdin lines exit with 76. A replacement keeps the existing lock.
5. **Admission.** `rush run` checks before provider or session setup (exit 75, `exit_reason: "stopped"` in the `--json` envelope) and again immediately before the first model request, through the data directory the run actually uses. `rush lock run` checks before queueing and again after the lock is acquired, through the small `machinelock.Options.AfterAcquire` hook (the lock is released and no child starts when the hook returns an error). The earlier idea of a hidden child process re-executing rush for every `lock run` was rejected: it would change the supervised process tree of the machine-wide build lock.
6. **Exit codes.** A stop refusal is 75. A supervised child that itself exits 75 is passed through as a plain child exit, not reported as a stop.

## Tests and what each protects

1. `stopcontrol`: round trip and permissions, expiry, global precedence, fail-closed on a malformed record, no side effects without a record, cache behavior, cross-process lock (also across different temp roots), lift/expiry/replacement serialization with callbacks that prove the contention point, PBKDF2 known vector.
2. `reports`: lift and replace require the password through the real command, three-attempt limit, status text and JSON, scope errors.
3. `run`: early refusal through the real `RunE`; late refusal through the real `RunE` with a fake provider server that counts requests (a control run proves the provider is reached); worktree and `--data-dir` resolution.
4. `cli` and `machinelock`: queued `rush lock run` waiter refused after a stop set while it waited (the child's marker file never appears); the hook releases the lock on error; linked-worktree integration through real commands.

## Known limits

1. A malformed record blocks all new work until it is removed by hand; `rush stop --lift` cannot read it. The path is the one printed by `rush stop --status`.
2. There is no stale-lock stealing for the record sidecar; the OS releases the file lock when its holder dies.
3. Provider requests already in flight when a stop is set are not interrupted. That is part 2.
