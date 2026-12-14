//go:build (darwin && (amd64 || arm64)) || (freebsd && (amd64 || arm64)) || (linux && (386 || amd64 || arm || arm64 || loong64 || ppc64le || riscv64 || s390x)) || (windows && (386 || amd64 || arm64))

package sesskit

// On these platforms production builds with modernc.org/sqlite (registered as
// "sqlite" by sessobs' build-tagged opener), and ncruces/go-sqlite3 also
// builds. Import the ncruces database/sql driver so the query-plan proof runs
// against BOTH shipped drivers on the same host, exactly as the migrater
// session-status tests do.

import (
	_ "github.com/ncruces/go-sqlite3/driver"
)

var evidencePlanDrivers = []string{"sqlite", "sqlite3"}
