# Rush

Rush is an AI coding agent in Go, built for delegation from orchestrators.
There is a CLI and a web UI, no terminal UI and no LSP integration.
Module: `github.com/PHPCraftdream/rush`.

## Read first

- `CLAUDE.md`: the development rules. It wins over this file.
- `docs/modules.md`: which package owns what.
- `docs/mcp-invariants.md`: read before changing `internal/agent/tools/mcp`.
- `README.md`: user-facing behaviour, hooks included.

## Layout

- `main.go`, `internal/serve/cmd/`: the CLI.
- `internal/serve/server/`, `web/`: the WebSocket server and the web UI.
- `internal/app/`, `internal/agent/`: wiring and the agent.
- `internal/config/`, `internal/session/`, `internal/store/`: configuration,
  sessions, SQLite (sqlc queries in `internal/store/db/sql/`).
- `sdk/`: the library API.

## Checks

- Locally run only the formatter (`gofumpt`) and `golangci-lint`.
- Do not run `go test`, `go build` or `go vet` locally: tests run in GitHub CI.
- The guards in `.githooks/check_*.sh` limit file and directory sizes.

## Style

- Comments as short as possible.
- Log messages start with a capital letter.
- Semantic commit messages (`fix:`, `feat:`, `docs:`, ...).
