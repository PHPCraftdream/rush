package clibatchtest

// A durable batch nobody finished: what `batch show` says about it and how a
// person removes it, through the production binary.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/session"
	"github.com/PHPCraftdream/rush/internal/session/batch/portable"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/stretchr/testify/require"
)

const countNodesSQL = `SELECT count(*) FROM batch_nodes WHERE root_id = ?`

// ok runs a command that must exit 0 and returns its stdout.
func (c *durableCLI) ok(t *testing.T, args ...string) string {
	t.Helper()
	code, stdout, stderr := c.run(t, "", args...)
	require.Equal(t, 0, code, "rush %v\nstdout: %s\nstderr: %s", args, stdout, stderr)
	return stdout
}

// expireHandoff ages the handoff and runs the expiry step of maintenance.
func (c *durableCLI) expireHandoff(t *testing.T, root string) {
	t.Helper()
	ctx := context.Background()
	conn, err := db.Connect(ctx, c.data)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.ReleaseConn(conn)) }()
	_, err = conn.ExecContext(ctx, `UPDATE batch_adoptions SET updated_at = 1 WHERE root_id = ?`, root)
	require.NoError(t, err)
	_, err = portable.ExpireHandoffs(ctx, conn, time.Now().Unix(), session.AsyncDataRetentionAge, "", 10)
	require.NoError(t, err)
}

func oneAsker() map[string][]durableTurn {
	return map[string][]durableTurn{"STEP-ONE": {askTurn("Which port?"), sayTurn("step one done")}}
}

// Fails if `batch show` drops the handoff line, if `--remove` accepts a live
// root, or if retention's unused-answer debt still refuses the expired one.
func TestBatchDurableHandedOffRootIsShownExpiredAndRemoved(t *testing.T) {
	c := newDurableCLI(t, oneAsker())
	hint := c.paused(t, []string{"Which port?"}, c.submit(t, "parallel", "STEP-ONE")...)[0]
	root := hint.root
	owner := c.query(t, `SELECT owner_session_id FROM batch_nodes WHERE node_id = ?`, root)

	shown := c.ok(t, "batch", "show", root)
	require.Contains(t, shown, "handed off, not taken: since=")
	require.Contains(t, shown, "continue with: rush batch resume "+root)
	require.Contains(t, c.ok(t, "batch", "show", root, "--json"), `"handoff":{"since":`)

	code, stdout, stderr := c.run(t, "", "batch", "stop", root, "--remove")
	require.NotEqual(t, 0, code, "stdout: %s\nstderr: %s", stdout, stderr)
	require.Contains(t, strings.Join(strings.Fields(stdout+stderr), " "), "still live")
	require.Equal(t, "2", c.query(t, countNodesSQL, root))

	c.answer(t, hint, "8080")
	c.expireHandoff(t, root)
	require.NotContains(t, c.ok(t, "batch", "show", root), "handed off")

	out := c.ok(t, "batch", "stop", root, "--remove")
	require.Contains(t, out, "removed batch "+root+" (cancelled): 2 nodes, 1 questions, 1 unused answers")
	require.Contains(t, out, "removed unused answer: node="+hint.node)
	require.Equal(t, "0", c.query(t, countNodesSQL, root))
	require.Equal(t, "0", c.query(t, `SELECT count(*) FROM batch_answers WHERE root_id = ?`, root))
	require.Equal(t, "1", c.query(t, `SELECT count(*) FROM sessions WHERE id = ?`, owner))
}

// A finished resume leaves its adoption claimed. Fails if removal refuses the
// claim of a process that has exited.
func TestBatchDurableResumedRootWithUnusedAnswerIsRemoved(t *testing.T) {
	c := newDurableCLI(t, oneAsker())
	hint := c.paused(t, []string{"Which port?"}, c.submit(t, "parallel", "STEP-ONE")...)[0]
	c.answer(t, hint, "8080")
	c.move(t, closeWindowSQL, hint.node)
	c.endedFailed(t, hint.root)
	require.Equal(t, "claimed", c.query(t, `SELECT state FROM batch_adoptions WHERE root_id = ?`, hint.root))

	out := c.ok(t, "batch", "stop", hint.root, "--remove")

	require.Contains(t, out, "removed batch "+hint.root+" (failed)")
	require.Contains(t, out, "removed unused answer: node="+hint.node)
	require.Equal(t, "0", c.query(t, countNodesSQL, hint.root))
}
