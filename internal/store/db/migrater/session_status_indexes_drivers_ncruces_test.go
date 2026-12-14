//go:build !((darwin && (amd64 || arm64)) || (freebsd && (amd64 || arm64)) || (linux && (386 || amd64 || arm || arm64 || loong64 || ppc64le || riscv64 || s390x)) || (windows && (386 || amd64 || arm64)))

package migrater

// On these platforms production builds with ncruces/go-sqlite3
// (connect_ncruces.go), which registers the "sqlite3" driver; modernc does not
// build, so the plan proof runs against the one shipped driver.

var shippedSessionStatusDrivers = []sessionStatusDriver{
	{
		Driver: "sqlite3",
		DSN: func(path string) string {
			return sessionStatusFileDSN(path, "_txlock=immediate")
		},
	},
}
