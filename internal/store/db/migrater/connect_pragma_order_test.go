package migrater

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestOpenDBWaitsOnBusyTimeoutWhileAnotherConnectionWrites(t *testing.T) {
	for i := 0; i < 24; i++ {
		path := filepath.Join(t.TempDir(), "rush.db")
		holder, err := sql.Open("sqlite", "file:"+path)
		require.NoError(t, err)
		holder.SetMaxOpenConns(1)
		_, err = holder.ExecContext(t.Context(), "CREATE TABLE t (id INTEGER)")
		require.NoError(t, err)
		tx, err := holder.BeginTx(t.Context(), nil)
		require.NoError(t, err)
		_, err = tx.ExecContext(t.Context(), "INSERT INTO t VALUES (1)")
		require.NoError(t, err)
		release := time.AfterFunc(300*time.Millisecond, func() { _ = tx.Commit() })
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		db, openErr := OpenWriter(ctx, path)
		cancel()
		release.Stop()
		_ = tx.Rollback()
		_ = holder.Close()
		if db != nil {
			_ = db.Close()
		}
		require.NoError(t, openErr)
	}
}

func TestConcurrentOpenDBOnFreshFileNeverBusy(t *testing.T) {
	for round := 0; round < 8; round++ {
		path := filepath.Join(t.TempDir(), "rush.db")
		const openers = 8
		errs := make(chan error, openers)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := 0; i < openers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				defer cancel()
				db, err := OpenWriter(ctx, path)
				if err != nil {
					errs <- err
					return
				}
				defer db.Close()
				errs <- db.PingContext(ctx)
			}()
		}
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			require.NoError(t, err, "round %d", round)
		}
	}
}

func TestPragmaListStartsWithBusyTimeout(t *testing.T) {
	require.Equal(t, "busy_timeout", pragmaList[0].name)
	for _, p := range pragmaList {
		require.NotEqual(t, "auto_vacuum", p.name)
	}
}

func TestWriterPragmasForStoreModeDecision(t *testing.T) {
	for _, tc := range []struct {
		name     string
		newStore bool
		wantAuto bool
	}{
		{name: "new store", newStore: true, wantAuto: true},
		{name: "legacy existing store", newStore: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pragmas := writerPragmasForStore(tc.newStore)
			auto, wal := -1, -1
			for i, p := range pragmas {
				if p.name == "auto_vacuum" {
					auto = i
				}
				if p.name == "journal_mode" {
					wal = i
				}
			}
			if tc.wantAuto {
				require.True(t, auto >= 0 && auto < wal, "new-store initialization precedes WAL")
			} else {
				require.Equal(t, -1, auto, "legacy conversion mode is selected only by explicit compact")
			}
		})
	}
}

func TestWriterPragmaOrderAndConditionalModes(t *testing.T) {
	// REVERT CHECK (requirement 1): removing new-file INCREMENTAL initialization
	// or applying it to existing files breaks the active driver's persisted-mode assertions below.
	for _, tc := range []struct {
		name, seed string
		want       int
	}{
		{name: "new", want: 2},
		{name: "existing none", seed: "CREATE TABLE t(id INTEGER)", want: 0},
		{name: "existing full", seed: "PRAGMA auto_vacuum=FULL; CREATE TABLE t(id INTEGER)", want: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "store.db")
			if tc.seed != "" {
				seed, err := sql.Open("sqlite", path)
				require.NoError(t, err)
				for _, stmt := range strings.Split(tc.seed, ";") {
					if strings.TrimSpace(stmt) != "" {
						_, err = seed.ExecContext(t.Context(), stmt)
						require.NoError(t, err)
					}
				}
				require.NoError(t, seed.Close())
			}
			order := writerPragmas(path)
			auto, wal := -1, -1
			for i, p := range order {
				if p.name == "auto_vacuum" {
					auto = i
				}
				if p.name == "journal_mode" {
					wal = i
				}
			}
			if tc.want == 2 {
				require.True(t, auto >= 0 && auto < wal, "new-file initialization must precede WAL")
			} else {
				require.Equal(t, -1, auto, "existing file mode is never modified")
			}
			db, err := OpenDB(path)
			require.NoError(t, err)
			require.NoError(t, db.PingContext(t.Context()))
			var mode int
			require.NoError(t, db.QueryRowContext(t.Context(), "PRAGMA auto_vacuum").Scan(&mode))
			require.Equal(t, tc.want, mode)
			require.NoError(t, db.Close())
			reopened, err := OpenDB(path)
			require.NoError(t, err)
			defer reopened.Close()
			require.NoError(t, reopened.PingContext(t.Context()))
			require.NoError(t, reopened.QueryRowContext(t.Context(), "PRAGMA auto_vacuum").Scan(&mode))
			require.Equal(t, tc.want, mode, "mode persists after close/reopen")
		})
	}
}

func TestIsBusyRecognisesBothDrivers(t *testing.T) {
	require.True(t, IsBusy(errors.New("database is locked (5) (SQLITE_BUSY)")))
	require.True(t, IsBusy(errors.New("sqlite3: database is locked")))
	require.False(t, IsBusy(errors.New("no such table: t")))
	require.False(t, IsBusy(nil))
}
