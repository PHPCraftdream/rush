package appbatch

import (
	"context"
	"database/sql"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/session"
	coresession "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/session/service/routed"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/PHPCraftdream/rush/internal/store/treestore"
	"github.com/stretchr/testify/require"
)

type walkFixture struct {
	data     string
	shared   *sql.DB
	tree     *treestore.Store
	sessions coresession.Service
	opened   map[string]bool
}

func (f *walkFixture) open(t *testing.T) (*treestore.Store, coresession.Service) {
	t.Helper()
	tree := treestore.OpenForLayout(context.Background(), f.data, "per_tree")
	require.NotNil(t, tree)
	t.Cleanup(func() { _ = tree.Close() })
	base := coresession.NewServiceWithWorkspace(db.New(f.shared), f.shared, nil, nil, "", "", true, coresession.WithTreeStore(tree))
	return tree, routed.Wrap(base, tree)
}

func (f *walkFixture) walked() []string { return slices.Sorted(maps.Keys(f.opened)) }

// newWalkFixture holds one summarized tree per kind of work, and an idle one:
// "checkin" has a due check-in, "live" a running root, "question" an open
// question on a settled node, "old" an old finished root, "adopted" a claimed
// handoff and "driver" a driver marker.
func newWalkFixture(t *testing.T) *walkFixture {
	t.Helper()
	ctx := context.Background()
	f := &walkFixture{data: t.TempDir(), opened: map[string]bool{}}
	shared, err := db.Connect(ctx, f.data)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.ReleaseConn(shared)) })
	f.shared = shared

	root := func(id, state string) string {
		return strings.NewReplacer("ID", id, "STATE", state).Replace(`INSERT INTO batch_nodes (node_id, root_id, owner_session_id, host_id, ordinal, kind, tool_call_id, input_hash, mode, origin_cli, state, created_at, updated_at)
			VALUES ('ID-root', 'ID-root', 'ID', 'host', 0, 'batch', 'call', 'hash', 'parallel', 1, 'STATE', 1, 1)`)
	}
	seeds := map[string][]string{
		"checkin": {
			root("checkin", "running"),
			`INSERT INTO batch_nodes (node_id, root_id, parent_id, owner_session_id, host_id, ordinal, kind, task_kind, task_payload, state, created_at, updated_at)
				VALUES ('checkin-task', 'checkin-root', 'checkin-root', 'checkin', 'host', 0, 'task', 'agent', '{"tool":"agent","timeout":{"kind":"wake_only","seconds":1}}', 'running', 1, 1)`,
		},
		"live": {root("live", "running")},
		"question": {
			root("question", "completed"),
			`INSERT INTO batch_questions (root_id, node_id, owner_session_id, logical_token, question_seq, child_session_id, parent_key,
				assistant_message_id, tool_call_id, call_position, question_text, route_revision, phase, created_at, expires_at)
				VALUES ('question-root', 'question-root', 'question', 1, 1, 'child', 'key', 'message', 'ask', 0, 'Which port?', 1, 'waiting_for_answer', 1, 100000)`,
		},
		"old": {root("old", "completed")},
		"adopted": {
			root("adopted", "completed"),
			`INSERT INTO batch_adoptions (root_id, epoch, claim_host_id, state, created_at, updated_at) VALUES ('adopted-root', 1, 'other', 'claimed', 1, 1)`,
		},
		"driver": {`INSERT INTO session_drivers(session_id, host_id, pid, claimed_at) VALUES('driver', 'host', 1, 1)`},
		"idle":   nil,
	}
	tree, sessions := f.open(t)
	for id, queries := range seeds {
		_, err := sessions.CreateWithID(ctx, id, id)
		require.NoError(t, err)
		conns, err := tree.Open(ctx, id)
		require.NoError(t, err)
		// The question's resume attempt row is not what the walks read.
		for _, query := range append(append([]string{`PRAGMA foreign_keys = OFF`}, queries...), `PRAGMA foreign_keys = ON`) {
			_, err := conns.Write.ExecContext(ctx, query)
			require.NoError(t, err, query)
		}
		require.NoError(t, tree.Release(id))
	}
	require.NoError(t, tree.Close())

	f.tree, f.sessions = f.open(t)
	f.tree.OnOpen(func(id string) { f.opened[id] = true })
	return f
}

// Each case fails if its walk loses its bit filter ("idle" is opened) or
// filters on a narrower one (a tree with its work is not).
func TestTreeWalksOpenOnlyTreesWithTheirWork(t *testing.T) {
	ctx := context.Background()
	live := []string{"adopted", "checkin", "live"}
	batches := []string{"adopted", "checkin", "live", "old", "question"}

	t.Run("check-in", func(t *testing.T) {
		f := newWalkFixture(t)
		checkin := session.NewBatchTimeoutCheckin(f.shared)
		checkin.SetTreeWalk(treeWalk(f.sessions))
		n, err := checkin.ScanTreesOnce(ctx)
		require.NoError(t, err)
		require.Equal(t, 1, n)
		require.Equal(t, live, f.walked())
	})

	// Fails too if the pass stops repairing summaries before its walks: "idle"
	// keeps the mark of a writer that is gone and is opened.
	t.Run("maintenance pass", func(t *testing.T) {
		f := newWalkFixture(t)
		dead := treestore.OpenForLayout(ctx, f.data, "per_tree")
		require.NotNil(t, dead)
		_, err := dead.Open(ctx, "idle")
		require.NoError(t, err)
		require.NoError(t, dead.Release("idle"))
		require.NoError(t, dead.Close())

		owner := &Owner{}
		params := BatchCLIParams{
			DataDir:  func() string { return f.data },
			DB:       func() *sql.DB { return f.shared },
			DBConns:  func() []*sql.DB { return nil },
			Sessions: func() coresession.Service { return f.sessions },
			Owner:    func() *Owner { return owner },
			MaintenanceBounds: func() MaintenanceBounds {
				return MaintenanceBounds{Interval: time.Hour, PassBudget: time.Minute}
			},
		}
		StartBatchMaintenance(params)
		StopBatchMaintenance(params)
		require.Equal(t, []string{"adopted", "checkin", "driver", "live", "question"}, f.walked())
	})

	t.Run("retention", func(t *testing.T) {
		f := newWalkFixture(t)
		store := routed.NewBatchStore(f.shared, nil).Routed(f.sessions)
		// Fails if ReadTreesInTurn ignores createdBefore.
		_, err := routed.Retention(store, f.sessions).BatchPurgeExpiredWithin(ctx, time.Now().Add(-time.Hour).Unix(), 0)
		require.NoError(t, err)
		require.Empty(t, f.walked())
		n, err := routed.Retention(store, f.sessions).BatchPurgeExpiredWithin(ctx, time.Now().Unix(), 0)
		require.NoError(t, err)
		require.Positive(t, n)
		require.Equal(t, batches, f.walked())
	})

	t.Run("live roots", func(t *testing.T) {
		f := newWalkFixture(t)
		roots, err := routed.NewBatchStore(f.shared, nil).Routed(f.sessions).LiveRootsForHost(ctx, "host")
		require.NoError(t, err)
		require.Len(t, roots, 2)
		require.Equal(t, live, f.walked())
	})

	t.Run("batch lookups", func(t *testing.T) {
		f := newWalkFixture(t)
		store := routed.NewBatchStore(f.shared, nil).Routed(f.sessions)
		identities, err := store.BatchCLIIdentities(ctx)
		require.NoError(t, err)
		require.Len(t, identities, 5)
		require.Equal(t, batches, f.walked())

		g := newWalkFixture(t)
		_, node, err := routed.NewBatchStore(g.shared, nil).Routed(g.sessions).BatchCLIFind(ctx, "old-root")
		require.NoError(t, err)
		require.Equal(t, "old-root", node)
		require.Equal(t, batches, g.walked())
	})

	t.Run("driver rows", func(t *testing.T) {
		f := newWalkFixture(t)
		rows, _, err := routed.SessionDriverRows(ctx, f.sessions, db.New(f.shared))
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.Equal(t, []string{"driver"}, f.walked())
	})

	t.Run("has trees", func(t *testing.T) {
		f := newWalkFixture(t)
		found, err := f.tree.HasTrees(ctx)
		require.NoError(t, err)
		require.True(t, found)
		require.Empty(t, f.walked())
	})
}
