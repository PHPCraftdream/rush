//go:build !((darwin && (amd64 || arm64)) || (freebsd && (amd64 || arm64)) || (linux && (386 || amd64 || arm || arm64 || loong64 || ppc64le || riscv64 || s390x)) || (windows && (386 || amd64 || arm64)))

package sesskit

// On these platforms production builds with ncruces/go-sqlite3 (registered as
// "sqlite3" by sessobs' build-tagged opener); modernc does not build, so the
// query-plan proof runs against the one shipped driver.

var evidencePlanDrivers = []string{"sqlite3"}
