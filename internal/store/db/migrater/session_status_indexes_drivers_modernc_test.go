//go:build (darwin && (amd64 || arm64)) || (freebsd && (amd64 || arm64)) || (linux && (386 || amd64 || arm || arm64 || loong64 || ppc64le || riscv64 || s390x)) || (windows && (386 || amd64 || arm64))

package migrater

// The platforms above build with modernc.org/sqlite (connect_modernc.go), and
// ncruces/go-sqlite3 also builds here, so the session-status plan proof runs
// against BOTH shipped drivers on the same host. The ncruces import registers
// the "sqlite3" database/sql driver.

import (
	_ "github.com/ncruces/go-sqlite3/driver"
)

var shippedSessionStatusDrivers = []sessionStatusDriver{
	{
		Driver: "sqlite",
		DSN: func(path string) string {
			return sessionStatusFileDSN(path,
				"_pragma=busy_timeout(30000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)")
		},
	},
	{
		Driver: "sqlite3",
		DSN: func(path string) string {
			return sessionStatusFileDSN(path, "_txlock=immediate")
		},
	},
}
