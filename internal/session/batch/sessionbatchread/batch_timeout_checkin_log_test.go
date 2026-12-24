package sessionbatchread

import (
	"bytes"
	"database/sql"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"
)

// Not parallel: swaps slog.Default.
func TestTickLogsOverloadOnceAsWarning(t *testing.T) {
	conn, err := sql.Open("sqlite", ":memory:")
	require.NoError(t, err)
	var out bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&out, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	s := NewBatchTimeoutCheckin(conn)
	s.passBudget = -time.Second // expired before the first query
	s.tick()
	s.tick()

	require.Equal(t, 1, strings.Count(out.String(), "level=WARN"), out.String())
	require.NotContains(t, out.String(), "level=ERROR")

	// A real failure stays an error.
	require.NoError(t, conn.Close())
	s.passBudget = time.Minute
	s.tick()

	require.Contains(t, out.String(), "level=ERROR")
}
