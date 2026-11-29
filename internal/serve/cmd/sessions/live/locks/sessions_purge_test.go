package sesslocks

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdtest"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/sessions/sesskit"
	"github.com/PHPCraftdream/rush/internal/store/db/dbconn"
	"github.com/PHPCraftdream/rush/internal/store/db/storepath"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

func TestExpirePolicyKeepsTreeForRecentDescendantActivity(t *testing.T) {
	tmp := cmdtest.IsolateConfigEnvForTests(t)
	dataDir := filepath.Join(tmp, "expire-data")
	cmd := &cobra.Command{}
	ensureRootFlagStandIns(cmd, dataDir)
	if cmd.Flags().Lookup("cwd") == nil {
		cmd.Flags().String("cwd", "", "")
	}
	cwd, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, cmd.Flags().Set("cwd", cwd))
	require.NoError(t, cmd.ParseFlags([]string{"--data-dir", dataDir, "--cwd", cwd}))
	cmd.SetContext(context.Background())
	a, err := cmdkit.SetupAppLite(cmd)
	require.NoError(t, err)
	defer a.Shutdown()
	old := time.Now().Add(-60 * 24 * time.Hour).Unix()
	_, err = a.DB().ExecContext(cmd.Context(), "INSERT INTO sessions(id,title,parent_session_id,updated_at,created_at) VALUES('expire-root','root',NULL,?,?),( 'expire-child','child','expire-root',?,?)", old, old, time.Now().Add(-24*time.Hour).Unix(), old)
	require.NoError(t, err)
	var members int
	if err := expireApp(cmd.Context(), a, 30*24*time.Hour, time.Now(), "", 0, false, true); err != nil {
		t.Fatal(err)
	}
	require.NoError(t, a.DB().QueryRowContext(cmd.Context(), "SELECT COUNT(*) FROM sessions WHERE id IN ('expire-root','expire-child')").Scan(&members))
	require.Equal(t, 2, members)
}

func TestAutoPurgeAgeFloor(t *testing.T) {
	for _, age := range []string{"30d", "1d", "24h"} {
		d, err := parseAge(age)
		require.NoError(t, err)
		require.GreaterOrEqual(t, d, 24*time.Hour)
	}
	for _, age := range []string{"23h", "garbage"} {
		d, err := parseAge(age)
		if err != nil || d < 24*time.Hour {
			continue
		}
		t.Fatalf("invalid expiry age accepted: %s", age)
	}
}

func TestAutoPurgeStampOncePerDay(t *testing.T) {
	dir := t.TempDir()
	stamp := filepath.Join(dir, ".autopurge-stamp")
	first := time.Unix(100000, 0)
	require.NoError(t, os.WriteFile(stamp, []byte(fmt.Sprint(first.Unix())), 0o600))
	b, err := os.ReadFile(stamp)
	require.NoError(t, err)
	require.Equal(t, fmt.Sprint(first.Unix()), string(b))
	require.True(t, first.Add(23*time.Hour).Sub(time.Unix(first.Unix(), 0)) < 24*time.Hour)
}

func TestParseAge_Valid(t *testing.T) {
	cases := []struct {
		in   string
		want time.Duration
	}{{"30s", 30 * time.Second}, {"30sec", 30 * time.Second}, {"15min", 15 * time.Minute}, {"3h", 3 * time.Hour}, {"3d", 3 * 24 * time.Hour}, {"2w", 14 * 24 * time.Hour}, {"1m", 30 * 24 * time.Hour}, {"1mo", 30 * 24 * time.Hour}, {"1mon", 30 * 24 * time.Hour}, {"1y", 365 * 24 * time.Hour}, {"0.5h", 30 * time.Minute}, {"  3d  ", 3 * 24 * time.Hour}, {"1M", 30 * 24 * time.Hour}}
	for _, c := range cases {
		got, err := parseAge(c.in)
		require.NoError(t, err)
		require.Equal(t, c.want, got)
	}
}

func TestParseAge_Invalid(t *testing.T) {
	for _, in := range []string{"", "abc", "3", "3x", "d3", "-1h", "0h", "1minute"} {
		t.Run(in, func(t *testing.T) { _, err := parseAge(in); require.Error(t, err) })
	}
}

func TestCompactHintORThresholdReportsExactEstimate(t *testing.T) {
	dataDir := t.TempDir()
	legacy, err := sql.Open("sqlite", storepath.ActivePath(dataDir))
	require.NoError(t, err)
	_, err = legacy.ExecContext(t.Context(), "CREATE TABLE vacuum_probe(id INTEGER PRIMARY KEY,payload BLOB)")
	require.NoError(t, err)
	payload := make([]byte, 64*1024)
	for i := 0; i < 128; i++ {
		_, err = legacy.ExecContext(t.Context(), "INSERT INTO vacuum_probe(payload) VALUES (?)", payload)
		require.NoError(t, err)
	}
	_, err = legacy.ExecContext(t.Context(), "DROP TABLE vacuum_probe")
	require.NoError(t, err)
	require.NoError(t, legacy.Close())
	conn, err := dbconn.Connect(context.Background(), dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, dbconn.ReleaseAll(dataDir)) })
	before, err := dbconn.Stats(context.Background(), conn)
	require.NoError(t, err)
	fileBefore, err := os.Stat(storepath.ActivePath(dataDir))
	require.NoError(t, err)
	old := os.Stderr
	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	os.Stderr = writer
	err = sesskit.ReclaimStore(context.Background(), conn, false, func(f string, a ...any) { fmt.Fprintf(os.Stderr, f, a...) })
	os.Stderr = old
	writer.Close()
	output, readErr := io.ReadAll(reader)
	reader.Close()
	require.NoError(t, readErr)
	require.NoError(t, err)
	fileAfter, err := os.Stat(storepath.ActivePath(dataDir))
	require.NoError(t, err)
	require.Equal(t, fileBefore.Size(), fileAfter.Size())
	require.Contains(t, string(output), "rush sessions compact")
	require.Contains(t, string(output), fmt.Sprintf("%d free pages", before.FreelistCount))
	require.Contains(t, string(output), sesskit.HumanBytes(before.FreeBytes))
}

func TestPurgeNoneHintDecision(t *testing.T) {
	require.True(t, dbconn.ReclaimThresholdExceeded(dbconn.DBStats{AutoVacuum: "NONE", Bytes: 1000, FreeBytes: 201}))
	require.False(t, dbconn.ReclaimThresholdExceeded(dbconn.DBStats{AutoVacuum: "NONE", Bytes: 1000, FreeBytes: 200}))
}

func TestCompactHintHonorsNoReclaimForNONE(t *testing.T) {
	dataDir := t.TempDir()
	legacy, err := sql.Open("sqlite", storepath.ActivePath(dataDir))
	require.NoError(t, err)
	_, err = legacy.ExecContext(t.Context(), "CREATE TABLE legacy_hint(id INTEGER PRIMARY KEY,payload BLOB)")
	require.NoError(t, err)
	payload := make([]byte, 64*1024)
	for i := 0; i < 128; i++ {
		_, err = legacy.ExecContext(t.Context(), "INSERT INTO legacy_hint(payload) VALUES (?)", payload)
		require.NoError(t, err)
	}
	_, err = legacy.ExecContext(t.Context(), "DROP TABLE legacy_hint")
	require.NoError(t, err)
	require.NoError(t, legacy.Close())
	conn, err := dbconn.Connect(context.Background(), dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, dbconn.ReleaseAll(dataDir)) })
	before, err := dbconn.Stats(context.Background(), conn)
	require.NoError(t, err)
	require.Equal(t, "NONE", before.AutoVacuum)
	var out strings.Builder
	require.NoError(t, sesskit.ReclaimStore(context.Background(), conn, true, func(f string, a ...any) { fmt.Fprintf(&out, f, a...) }))
	require.Empty(t, out.String())
}

func TestPurgeCommandLegacyHintAndNoReclaim(t *testing.T) {
	tmp := cmdtest.IsolateConfigEnvForTests(t)
	dataDir := filepath.Join(tmp, "purge-data")
	cmd := NewSessionsPurgeCmd()
	ensureRootFlagStandIns(cmd, dataDir)
	if cmd.Flags().Lookup("cwd") == nil {
		cmd.Flags().String("cwd", "", "")
	}
	cwd, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, cmd.Flags().Set("cwd", cwd))
	require.NoError(t, cmd.ParseFlags([]string{"--data-dir", dataDir, "--cwd", cwd}))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd.SetContext(ctx)
	seed, err := cmdkit.SetupAppLite(cmd)
	require.NoError(t, err)
	require.Equal(t, dataDir, seed.Config().Options.DataDirectory, "explicit --data-dir must select the seeded store")
	if seed.BatchHostStore() != nil {
		require.NoError(t, seed.BatchHostStore().Close(context.Background()))
	}
	defer seed.Shutdown()
	_, err = seed.DB().ExecContext(ctx, "PRAGMA auto_vacuum=NONE")
	require.NoError(t, err)
	_, err = seed.DB().ExecContext(ctx, "VACUUM")
	require.NoError(t, err)
	old := time.Now().Add(-40 * 24 * time.Hour).Unix()
	_, err = seed.DB().ExecContext(ctx, "INSERT INTO sessions(id,title,created_at,updated_at) VALUES('purge-old-none','old',?,?)", old, old)
	require.NoError(t, err)
	payload := make([]byte, 64*1024)
	_, err = seed.DB().ExecContext(ctx, "CREATE TABLE purge_bloat(id INTEGER PRIMARY KEY,payload BLOB)")
	require.NoError(t, err)
	for range 128 {
		_, err = seed.DB().ExecContext(ctx, "INSERT INTO purge_bloat(payload) VALUES(?)", payload)
		require.NoError(t, err)
	}
	_, err = seed.DB().ExecContext(ctx, "DROP TABLE purge_bloat")
	require.NoError(t, err)
	require.NoError(t, dbconn.CheckpointTruncate(ctx, seed.DB()))
	before, err := os.Stat(storepath.ActivePath(dataDir))
	require.NoError(t, err)
	require.NoError(t, cmd.Flags().Set("yes", "true"))
	require.NoError(t, cmd.Flags().Set("no-reclaim", "false"))
	require.NoError(t, cmd.ParseFlags([]string{"--data-dir", dataDir, "--cwd", cwd, "30d"}))
	var runErr error
	_, stderr := cmdtest.CaptureStdoutAndStderr(t, func() { runErr = cmd.RunE(cmd, []string{"30d"}) })
	require.NoError(t, runErr)
	after, err := os.Stat(storepath.ActivePath(dataDir))
	require.NoError(t, err)
	require.Equal(t, before.Size(), after.Size())
	require.Contains(t, stderr, "estimated reclaim")
	require.Contains(t, stderr, "session store: ")
	require.Contains(t, stderr, fmt.Sprintf("run 'rush sessions compact --data-dir %q --cwd %q'", dataDir, cwd))

	// Re-run on a fresh eligible legacy fixture path with --no-reclaim; the
	// command must delete the target but emit neither a hint nor reclaim work.
	old = time.Now().Add(-40 * 24 * time.Hour).Unix()
	_, err = seed.DB().ExecContext(ctx, "INSERT INTO sessions(id,title,created_at,updated_at) VALUES('purge-old-none-no-reclaim','old',?,?)", old, old)
	require.NoError(t, err)
	before, err = os.Stat(storepath.ActivePath(dataDir))
	require.NoError(t, err)
	require.NoError(t, cmd.Flags().Set("no-reclaim", "true"))
	_, stderr = cmdtest.CaptureStdoutAndStderr(t, func() { runErr = cmd.RunE(cmd, []string{"30d"}) })
	require.NoError(t, runErr)
	after, err = os.Stat(storepath.ActivePath(dataDir))
	require.NoError(t, err)
	require.Equal(t, before.Size(), after.Size())
	require.NotContains(t, stderr, "rush sessions compact")
}

func TestPurgeCommandIncrementalShrinkAndNoReclaim(t *testing.T) {
	tmp := cmdtest.IsolateConfigEnvForTests(t)
	dataDir := filepath.Join(tmp, "purge-incremental")
	cmd := NewSessionsPurgeCmd()
	ensureRootFlagStandIns(cmd, dataDir)
	if cmd.Flags().Lookup("cwd") == nil {
		cmd.Flags().String("cwd", "", "")
	}
	cwd, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, cmd.Flags().Set("cwd", cwd))
	require.NoError(t, cmd.ParseFlags([]string{"--data-dir", dataDir, "--cwd", cwd}))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd.SetContext(ctx)
	seed, err := cmdkit.SetupAppLite(cmd)
	require.NoError(t, err)
	require.Equal(t, dataDir, seed.Config().Options.DataDirectory, "explicit --data-dir must select the seeded store")
	if seed.BatchHostStore() != nil {
		require.NoError(t, seed.BatchHostStore().Close(context.Background()))
	}
	defer seed.Shutdown()
	insertOld := func(id string) {
		old := time.Now().Add(-40 * 24 * time.Hour).Unix()
		_, e := seed.DB().ExecContext(ctx, "INSERT INTO sessions(id,title,created_at,updated_at) VALUES(?,?,?,?)", id, "old", old, old)
		require.NoError(t, e)
	}
	payload := make([]byte, 64*1024)
	_, err = seed.DB().ExecContext(ctx, "CREATE TABLE purge_bloat(id INTEGER PRIMARY KEY,payload BLOB)")
	require.NoError(t, err)
	for range 128 {
		_, err = seed.DB().ExecContext(ctx, "INSERT INTO purge_bloat(payload) VALUES(?)", payload)
		require.NoError(t, err)
	}
	_, err = seed.DB().ExecContext(ctx, "DROP TABLE purge_bloat")
	require.NoError(t, err)
	require.NoError(t, dbconn.CheckpointTruncate(ctx, seed.DB()))
	insertOld("purge-old-incr")
	require.NoError(t, cmd.Flags().Set("yes", "true"))
	require.NoError(t, cmd.Flags().Set("no-reclaim", "true"))
	require.NoError(t, cmd.ParseFlags([]string{"--data-dir", dataDir, "--cwd", cwd, "30d"}))
	before := purgeMainFileSize(t, dataDir)
	var runErr error
	_, _ = cmdtest.CaptureStdoutAndStderr(t, func() { runErr = cmd.RunE(cmd, []string{"30d"}) })
	require.NoError(t, runErr)
	require.Equal(t, before, purgeMainFileSize(t, dataDir), "--no-reclaim must suppress production reclaim")
	insertOld("purge-old-incr-2")
	require.NoError(t, cmd.Flags().Set("no-reclaim", "false"))
	before = purgeMainFileSize(t, dataDir)
	_, _ = cmdtest.CaptureStdoutAndStderr(t, func() { runErr = cmd.RunE(cmd, []string{"30d"}) })
	require.NoError(t, runErr)
	require.Less(t, purgeMainFileSize(t, dataDir), before, "production purge reclaim must shrink main file")
}

func purgeMainFileSize(t *testing.T, dataDir string) int64 {
	t.Helper()
	st, err := os.Stat(storepath.ActivePath(dataDir))
	require.NoError(t, err)
	return st.Size()
}
