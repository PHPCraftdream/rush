//go:build (darwin && (amd64 || arm64)) || (freebsd && (amd64 || arm64)) || (linux && (386 || amd64 || arm || arm64 || loong64 || ppc64le || riscv64 || s390x)) || (windows && (386 || amd64 || arm64))

package queueplan

import (
	"database/sql"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"
)

// openQueueConn opens one pooled writer on path with the pragmas the
// concurrency fixtures need: busy_timeout serializes the two writers,
// _txlock=immediate takes the write lock at BEGIN so a writer never hits
// BUSY_SNAPSHOT after reading inside its own transaction. Same recipe as
// internal/app/appbatch/local_driver_test.go.
func openQueueConn(t *testing.T, path string) *sql.DB {
	t.Helper()
	dsn := "file:" + filepath.ToSlash(path) +
		"?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)" +
		"&_pragma=busy_timeout(10000)&_txlock=immediate&_pragma=foreign_keys(ON)"
	conn, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	return conn
}
