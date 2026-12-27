//go:build !((darwin && (amd64 || arm64)) || (freebsd && (amd64 || arm64)) || (linux && (386 || amd64 || arm || arm64 || loong64 || ppc64le || riscv64 || s390x)) || (windows && (386 || amd64 || arm64)))

package queuewire

import (
	"database/sql"
	"testing"

	"github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/driver"
)

// openInjectConn is the ncruces variant of the inject fixture opener (same
// guarantees as the modernc one, expressed through the ncruces connect
// hook; mirrors queueplan's fixture split).
func openInjectConn(t *testing.T, path string) *sql.DB {
	t.Helper()
	conn, err := driver.Open("file:"+path+"?_txlock=immediate", func(c *sqlite3.Conn) error {
		for _, pragma := range []string{
			"journal_mode = WAL",
			"synchronous = NORMAL",
			"foreign_keys = ON",
			"busy_timeout = 10000",
		} {
			if err := c.Exec("PRAGMA " + pragma + ";"); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}
