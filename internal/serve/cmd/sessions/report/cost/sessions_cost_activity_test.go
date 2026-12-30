package sesscost

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdtest"
	"github.com/PHPCraftdream/rush/internal/session"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/stretchr/testify/require"
)

// Breaking edit: assign s.UpdatedAt only after the append, so the groups keep the date of the root row.
func TestSessionsCostSinceUsesSubtreeActivityForEveryGrouping(t *testing.T) {
	tmp := cmdtest.IsolateConfigEnvForTests(t)
	t.Chdir(tmp)
	dataDir := filepath.Join(tmp, "sessions-cost-data")
	cmd := NewSessionsCostCmd(cmdkit.SetupApp)
	if cmd.Flags().Lookup("debug") == nil {
		cmd.Flags().Bool("debug", false, "")
	}
	if cmd.Flags().Lookup("data-dir") == nil {
		cmd.Flags().String("data-dir", "", "")
	}
	require.NoError(t, cmd.Flags().Set("data-dir", dataDir))
	cmd.SetContext(context.Background())

	seed, err := cmdkit.SetupApp(cmd)
	require.NoError(t, err)
	seedActive := true
	t.Cleanup(func() {
		if seedActive {
			seed.Shutdown()
		}
		_ = db.Release(dataDir)
	})
	ctx := t.Context()
	root, err := seed.Sessions.Create(ctx, "idle root")
	require.NoError(t, err)
	child, err := seed.Sessions.CreateTaskSession(ctx, "busy-cost-child", root.ID, "busy child")
	require.NoError(t, err)
	_, err = seed.Sessions.IncrementCost(ctx, root.ID, 1.25)
	require.NoError(t, err)
	_, err = seed.Sessions.IncrementCost(ctx, child.ID, 2.50)
	require.NoError(t, err)

	ownerDB, release, err := session.NewBatchStore(seed.DB()).Routed(seed.Sessions).OwnerWriter(ctx, root.ID, seed.DB())
	require.NoError(t, err)
	ownerReleased := false
	releaseOwner := func() {
		if !ownerReleased {
			release()
			ownerReleased = true
		}
	}
	t.Cleanup(releaseOwner)

	// This schema trigger replaces updated_at with now() after every UPDATE.
	// Disable it in the isolated fixture so the two timestamps stay distinct.
	_, err = ownerDB.ExecContext(ctx, "DROP TRIGGER IF EXISTS update_sessions_updated_at")
	require.NoError(t, err)
	rootAt := time.Now().Add(-48 * time.Hour).Unix()
	activeAt := time.Now().Unix()
	_, err = ownerDB.ExecContext(ctx, "UPDATE sessions SET updated_at = ?, prompt_tokens = 11, completion_tokens = 7 WHERE id = ?", rootAt, root.ID)
	require.NoError(t, err)
	_, err = ownerDB.ExecContext(ctx, "UPDATE sessions SET updated_at = ? WHERE id = ?", activeAt, child.ID)
	require.NoError(t, err)
	var storedRootAt, storedChildAt int64
	require.NoError(t, ownerDB.QueryRowContext(ctx, "SELECT updated_at FROM sessions WHERE id = ?", root.ID).Scan(&storedRootAt))
	require.NoError(t, ownerDB.QueryRowContext(ctx, "SELECT updated_at FROM sessions WHERE id = ?", child.ID).Scan(&storedChildAt))
	require.Equal(t, rootAt, storedRootAt)
	require.Equal(t, activeAt, storedChildAt)

	releaseOwner()
	seed.Shutdown()
	seedActive = false

	for _, grouping := range []string{"model", "day", "session", "total"} {
		t.Run(grouping, func(t *testing.T) {
			require.NoError(t, cmd.Flags().Set("since", "24h"))
			require.NoError(t, cmd.Flags().Set("by", grouping))
			require.NoError(t, cmd.Flags().Set("json", "true"))
			stdout := cmdtest.CaptureStdout(t, func() {
				require.NoError(t, cmd.RunE(cmd, nil))
			})

			switch grouping {
			case "model", "day":
				var rows []struct {
					Key      string  `json:"key"`
					Sessions int     `json:"sessions"`
					Tokens   int64   `json:"tokens"`
					CostUSD  float64 `json:"cost_usd"`
				}
				require.NoError(t, json.Unmarshal([]byte(stdout), &rows))
				require.Len(t, rows, 1)
				require.Equal(t, 1, rows[0].Sessions)
				require.Equal(t, int64(18), rows[0].Tokens)
				require.InDelta(t, 3.75, rows[0].CostUSD, 1e-9)
				if grouping == "model" {
					require.Equal(t, costModelUnknownKey, rows[0].Key)
				} else {
					require.Equal(t, time.Unix(activeAt, 0).Format("2006-01-02"), rows[0].Key)
				}
			case "session":
				var rows []struct {
					ID        string  `json:"id"`
					Tokens    int64   `json:"tokens"`
					CostUSD   float64 `json:"cost_usd"`
					UpdatedAt int64   `json:"updated_at"`
				}
				require.NoError(t, json.Unmarshal([]byte(stdout), &rows))
				require.Len(t, rows, 1)
				require.Equal(t, root.ID, rows[0].ID)
				require.Equal(t, activeAt, rows[0].UpdatedAt)
				require.Equal(t, int64(18), rows[0].Tokens)
				require.InDelta(t, 3.75, rows[0].CostUSD, 1e-9)
			case "total":
				var total struct {
					Sessions         int     `json:"sessions"`
					Tokens           int64   `json:"tokens"`
					CostUSD          float64 `json:"cost_usd"`
					UnpricedSessions int     `json:"unpriced_sessions"`
				}
				require.NoError(t, json.Unmarshal([]byte(stdout), &total))
				require.Equal(t, 1, total.Sessions)
				require.Equal(t, int64(18), total.Tokens)
				require.InDelta(t, 3.75, total.CostUSD, 1e-9)
				require.Equal(t, 1, total.UnpricedSessions)
			}
		})
	}
}
