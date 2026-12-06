# .github/scripts — active tiered CI selector and gate helpers

`ci_plan.py` implements package selection from `--base`/`--head` SHAs: it diffs merge-base..head, maps changed files to Go packages, builds reverse-dependency closures over per-OS `go list` graphs, and emits package selections, race selection, native-required prefixes, fallback reasons, and `not_run` entries. The selector and gate unit tests run in the `checks` job.

## Files

- `ci_plan.py` — selector CLI.
- `ci_plan/` — stdlib-only implementation package.
- `ci_gate_decide.py` — plan preparation, gate decisions and cancellation helpers.
- `../ci-policy.toml` — selector thresholds and path lists. `always_run`,
  `native_suffixes`, and `inert_patterns` are TOP-LEVEL keys and must stay
  above the first `[[non_go_mappings]]` header: in TOML, bare keys after an
  array-of-tables header belong to that last table entry, not to the root.
  `always_run` entries ending in `/` use prefix semantics; other entries are
  globs (`policy.hit_pattern`): `.githooks/check_*.sh`, `.githooks/*selftest*`,
  `.githooks/pre-push` plus the `.github/scripts/` prefix, `ci.yml`, and the
  policy file itself. Guard ratchet DATA files (`.githooks/*_allowlist.txt`,
  `layer_exceptions.txt`, `layer_test_exceptions.txt`) are NOT matched by
  `always_run` and are NOT inert: they are read at runtime by native Go
  guards (`internal/serve/ops/verify/static/guards.go` `readAllow`, plus
  `pkgnames.go`/`layers.go`), so a `[[non_go_mappings]]` entry maps each
  exact data path to the reader packages (`internal/serve/ops/verify`,
  `internal/serve/ops/verify/static`); data-only edits select those owners
  plus reverse dependencies and stay tier1 — never unknown-ownership full,
  never always_run. Inert set is conservative and reader-audited (whole-repo
  `git grep` over `*.go`, zero readers): plan ledgers under
  `docs/plans/*-ledger.{tsv,md}`, `.editorconfig`, `renovate.json`, and the
  exact root `LICENSE` (deliberately NOT `LICENSE*`, which would also match
  Go test filenames; `policy.is_inert` additionally never matches a `.go`
  path) — comment references only; `README.md`, `docs/api/cli.md`, and
  `.gitignore` are deliberately NOT inert (Go tests and
  `internal/kit/fs/fsext/ls.go:197` read them), so their edits keep the
  unknown-ownership full fallback.

## Run

```sh
python -I -m unittest discover -s .github/scripts
python .github/scripts/ci_plan.py --base <sha> --head <sha> --dry-run
```

The active plan/check orchestration is `.github/workflows/ci.yml`: `plan` always selects work and `checks` runs helper unit tests. There is no separate active shadow planning workflow. Prepared plans always export `heavy_allowed=true`; there is no cheap/minimal-plan bypass. Full mode is requested by a main-bound PR's `full-ci` label, an exact `CI: full` commit-message line, a manual `Actions` → `ci` → `Run workflow` dispatch with `full` checked, or a push to `main`. Example: `git commit -m "fix: x" -m "CI: full"`. A directive anywhere in the PR's commit range adds full validation only and persists until that commit is removed or rewritten. Selector prefixes/fanout and guard files still choose automatic work; the run title remains quick for directive/selector escalations. CI cutover rollback is one revert of the eventual cutover commit; its exact hash is supplied by the orchestrator. Historical references to `ci-plan.yml` identify a retired workflow restored only by that rollback.

## macOS lane

The macOS lane (`tests / test-native (macos-latest)`, `native-lint (macos-latest)`, `purity (macos-latest)`) is switched off while hosted macOS runners are unavailable: `MACOS_LANE_ENABLED = False` in `ci_gate_decide.py` makes the plan export `macos_needed=false`, the gate stops expecting the job, `native-lint` takes its matrix from that output and `ktav-purity.yml` no longer lists macOS. To re-enable: set the constant to `True` and add `macos-latest` back to the `ktav-purity.yml` matrix (the `ci.yml` and `ci-tests.yml` matrices follow the plan output).
