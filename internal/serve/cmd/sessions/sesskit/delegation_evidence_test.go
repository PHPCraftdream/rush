package sesskit

// Bounded delegation-evidence reader tests. Every fixture runs against a
// read-only observer handle (the lane-1 sessobs handle carries the *sql.DB);
// none of these tests constructs a writer or an app.

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/serve/cmd/sessions/sessobs"
	sessionlock "github.com/PHPCraftdream/rush/internal/session/proc/sessionlock"
	"github.com/stretchr/testify/require"
)

// evidenceDB builds the minimal Rush read shape the bounded reader touches.
// The batch indexes mirror the production set, including the historical
// owner_roots/owner_active indexes that an unhinted held-root query would
// choose, so the plan tests can detect a lost INDEXED BY. sessions is the
// primary-key existence target for linked worker children.
func evidenceDB(t *testing.T) *sql.DB {
	t.Helper()
	return evidenceDBWithDriver(t, "sqlite")
}

func evidenceDBWithDriver(t *testing.T, driverName string) *sql.DB {
	t.Helper()
	conn, err := sql.Open(driverName, ":memory:")
	require.NoError(t, err)
	conn.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = conn.Close() })
	_, err = conn.ExecContext(t.Context(), `
		CREATE TABLE sessions (id TEXT PRIMARY KEY);
		CREATE TABLE messages (
			id TEXT PRIMARY KEY,
			session_id TEXT NOT NULL,
			role TEXT NOT NULL,
			parts TEXT NOT NULL DEFAULT '[]',
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL,
			finished_at INTEGER,
			is_summary_message INTEGER NOT NULL DEFAULT 0,
			origin TEXT NOT NULL DEFAULT '',
			notice_kind TEXT NOT NULL DEFAULT ''
		);
		CREATE INDEX idx_messages_session_id_created_at ON messages (session_id, created_at);
		CREATE INDEX idx_messages_session_freshness ON messages (session_id, max(created_at, updated_at));
		CREATE INDEX idx_messages_session_assistant_created ON messages (session_id, created_at)
			WHERE role = 'assistant';
		CREATE TABLE batch_nodes (
			node_id TEXT PRIMARY KEY,
			root_id TEXT NOT NULL,
			owner_session_id TEXT NOT NULL,
			parent_id TEXT,
			ordinal INTEGER NOT NULL,
			kind TEXT NOT NULL,
			tool_call_id TEXT,
			state TEXT NOT NULL,
			child_session_id TEXT,
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL
		);
		CREATE UNIQUE INDEX idx_batch_nodes_live_key ON batch_nodes (owner_session_id, tool_call_id)
			WHERE node_id = root_id AND state IN ('pending', 'starting', 'running', 'cancelling');
		CREATE INDEX idx_batch_nodes_owner_roots ON batch_nodes (owner_session_id, created_at, root_id);
		CREATE INDEX idx_batch_nodes_owner_active ON batch_nodes (owner_session_id);
		CREATE INDEX idx_batch_nodes_parent ON batch_nodes (root_id, parent_id, ordinal);`)
	require.NoError(t, err)
	return conn
}

func evidenceObserver(conn *sql.DB) *sessobs.Observer {
	return &sessobs.Observer{DB: conn}
}

// txTraceDriverSeq keeps each instrumented driver registration unique to one
// test, because database/sql panics on a duplicate driver name.
var txTraceDriverSeq atomic.Int64

// txTraceDriver wraps the real SQLite driver and records whether each query
// ran on the connection that is inside the reader's snapshot transaction. It
// is the evidence for TestReadDelegationEvidence_SingleSnapshotTransaction:
// any read that bypasses w.tx lands on a connection with inTx false and is
// captured in outside instead of inside.
type txTraceDriver struct {
	base driver.Driver

	mu         sync.Mutex
	begins     int
	inside     int
	outside    []string
	faultQuery string
	faultAfter int
}

func (d *txTraceDriver) setFault(queryContains string, after int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.faultQuery = queryContains
	d.faultAfter = after
}

func (d *txTraceDriver) Open(name string) (driver.Conn, error) {
	conn, err := d.base.Open(name)
	if err != nil {
		return nil, err
	}
	return &txTraceConn{Conn: conn, trace: d}, nil
}

func (d *txTraceDriver) reset() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.begins, d.inside, d.outside = 0, 0, nil
}

func (d *txTraceDriver) counts() (begins, inside int, outside []string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.begins, d.inside, append([]string(nil), d.outside...)
}

type txTraceConn struct {
	driver.Conn
	trace *txTraceDriver
	inTx  bool
}

// ExecContext forwards fixture setup so multi-statement Exec keeps working.
func (c *txTraceConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	exec, ok := c.Conn.(driver.ExecerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	return exec.ExecContext(ctx, query, args)
}

func (c *txTraceConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	begin, ok := c.Conn.(driver.ConnBeginTx)
	if !ok {
		return nil, fmt.Errorf("tx trace driver: underlying driver has no BeginTx")
	}
	c.trace.mu.Lock()
	c.inTx = true
	c.trace.begins++
	c.trace.mu.Unlock()
	tx, err := begin.BeginTx(ctx, opts)
	if err != nil {
		c.trace.mu.Lock()
		c.inTx = false
		c.trace.mu.Unlock()
		return nil, err
	}
	return &txTraceTx{Tx: tx, conn: c}, nil
}

func (c *txTraceConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.trace.mu.Lock()
	if c.inTx {
		c.trace.inside++
	} else {
		c.trace.outside = append(c.trace.outside, query)
	}
	c.trace.mu.Unlock()
	queryer, ok := c.Conn.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	rows, err := queryer.QueryContext(ctx, query, args)
	if err != nil {
		return nil, err
	}
	c.trace.mu.Lock()
	faultQuery, faultAfter := c.trace.faultQuery, c.trace.faultAfter
	c.trace.mu.Unlock()
	if faultQuery != "" && strings.Contains(query, faultQuery) {
		return &faultRows{Rows: rows, remaining: faultAfter}, nil
	}
	return rows, nil
}

// faultRows delivers a fixed number of rows from the wrapped driver and then
// returns an iteration error, so partial-read accounting can be tested.
type faultRows struct {
	driver.Rows
	remaining int
}

func (r *faultRows) Next(dest []driver.Value) error {
	if r.remaining <= 0 {
		return errors.New("injected row read failure")
	}
	r.remaining--
	return r.Rows.Next(dest)
}

type txTraceTx struct {
	driver.Tx
	conn *txTraceConn
}

func (t *txTraceTx) Commit() error {
	err := t.Tx.Commit()
	t.conn.trace.mu.Lock()
	t.conn.inTx = false
	t.conn.trace.mu.Unlock()
	return err
}

func (t *txTraceTx) Rollback() error {
	err := t.Tx.Rollback()
	t.conn.trace.mu.Lock()
	t.conn.inTx = false
	t.conn.trace.mu.Unlock()
	return err
}

func newTxTraceDB(t *testing.T) (*sql.DB, *txTraceDriver) {
	t.Helper()
	probe, err := sql.Open("sqlite", ":memory:")
	require.NoError(t, err)
	base := probe.Driver()
	require.NoError(t, probe.Close())
	trace := &txTraceDriver{base: base}
	name := fmt.Sprintf("evidence-tx-trace-%d", txTraceDriverSeq.Add(1))
	sql.Register(name, trace)
	conn := evidenceDBWithDriver(t, name)
	// Allow a second connection so a query that wrongly bypasses the snapshot
	// is recorded (and fails on the empty second :memory: database) instead of
	// blocking forever behind the transaction's sole connection.
	conn.SetMaxOpenConns(2)
	return conn, trace
}

func newFaultDB(t *testing.T, queryContains string, after int) (*sql.DB, *txTraceDriver) {
	t.Helper()
	conn, trace := newTxTraceDB(t)
	trace.setFault(queryContains, after)
	return conn, trace
}

// evidenceWalkWithBudget builds a walk that shares one read-only snapshot
// transaction but exposes a deliberately small rollup for boundary tests.
func evidenceWalkWithBudget(t *testing.T, conn *sql.DB, rollup int) *evidenceWalk {
	t.Helper()
	return evidenceWalkWithLimits(t, conn, rollup, EvidencePartByteCap)
}

func evidenceWalkWithLimits(t *testing.T, conn *sql.DB, rollup, partBytes int) *evidenceWalk {
	t.Helper()
	tx, err := conn.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	budget := newEvidenceBudget()
	budget.rollup = rollup
	budget.partBytes = partBytes
	return &evidenceWalk{tx: tx, budget: budget, owners: map[string]bool{}, workers: map[string]*EvidenceWorker{}}
}

func insertRootRow(t *testing.T, conn *sql.DB, owner, rootID, callID, state string) {
	t.Helper()
	_, err := conn.ExecContext(t.Context(), `
		INSERT INTO batch_nodes
			(node_id, root_id, owner_session_id, parent_id, ordinal, kind, tool_call_id, state, child_session_id, created_at, updated_at)
		VALUES (?, ?, ?, NULL, 0, 'batch', ?, ?, NULL, 1, 1)`,
		rootID, rootID, owner, callID, state)
	require.NoError(t, err)
}

func insertNode(t *testing.T, conn *sql.DB, owner, rootID, nodeID, parentID, kind, state, childSession string, ordinal int) {
	t.Helper()
	insertNodeRow(t, conn, owner, rootID, nodeID, parentID, kind, state, childSession, ordinal)
	if childSession != "" {
		insertSession(t, conn, childSession)
	}
}

// insertNodeDangling is insertNode without the sessions row, for the linked
// child whose session has disappeared from the store.
func insertNodeDangling(t *testing.T, conn *sql.DB, owner, rootID, nodeID, parentID, kind, state, childSession string, ordinal int) {
	t.Helper()
	insertNodeRow(t, conn, owner, rootID, nodeID, parentID, kind, state, childSession, ordinal)
}

func insertNodeRow(t *testing.T, conn *sql.DB, owner, rootID, nodeID, parentID, kind, state, childSession string, ordinal int) {
	t.Helper()
	var child any
	if childSession != "" {
		child = childSession
	}
	var call any
	if kind == "batch" {
		// Nested batch nodes are structural: no tool call.
		call = nil
	}
	_, err := conn.ExecContext(t.Context(), `
		INSERT INTO batch_nodes
			(node_id, root_id, owner_session_id, parent_id, ordinal, kind, tool_call_id, state, child_session_id, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 1, 1)`,
		nodeID, rootID, owner, parentID, ordinal, kind, call, state, child)
	require.NoError(t, err)
}

func insertSession(t *testing.T, conn *sql.DB, id string) {
	t.Helper()
	_, err := conn.ExecContext(t.Context(), `INSERT OR IGNORE INTO sessions (id) VALUES (?)`, id)
	require.NoError(t, err)
}

func insertMessage(t *testing.T, conn *sql.DB, id, sessionID, role string, created, updated int64, parts string) {
	t.Helper()
	_, err := conn.ExecContext(t.Context(), `
		INSERT INTO messages (id, session_id, role, parts, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?)`, id, sessionID, role, parts, created, updated)
	require.NoError(t, err)
}

func insertManyMessages(t *testing.T, conn *sql.DB, workers, perWorker int) {
	t.Helper()
	tx, err := conn.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	stmt, err := tx.PrepareContext(t.Context(), `INSERT INTO messages (id, session_id, role, parts, created_at, updated_at) VALUES (?, ?, 'tool', '[]', ?, ?)`)
	require.NoError(t, err)
	defer func() { _ = stmt.Close() }()
	for w := 0; w < workers; w++ {
		for i := 0; i < perWorker; i++ {
			_, err := stmt.ExecContext(t.Context(), fmt.Sprintf("bulk-%d-%d", w, i), fmt.Sprintf("bulk-worker-%d", w), int64(i+1), int64(i+1))
			require.NoError(t, err)
		}
	}
	require.NoError(t, tx.Commit())
}

func workerBySession(t *testing.T, workers []EvidenceWorker, sessionID string) EvidenceWorker {
	t.Helper()
	for _, worker := range workers {
		if worker.SessionID == sessionID {
			return worker
		}
	}
	require.FailNow(t, "worker not found", sessionID)
	return EvidenceWorker{}
}

func nestedByOwner(t *testing.T, nested []DelegationEvidence, owner string) DelegationEvidence {
	t.Helper()
	for _, ev := range nested {
		if ev.Owner == owner {
			return ev
		}
	}
	require.FailNow(t, "nested evidence not found", owner)
	return DelegationEvidence{}
}

// TestReadDelegationEvidence_NestedWorkers exercises both nesting shapes:
// a task inside a nested batch group, and a settled task whose child session
// owns a held root with another worker. Reverting the batch-node enqueue in
// walkRoot, the task child-session registration in addWorker, or the
// worker-session recursion in walkOwner drops one of the asserted workers.
func TestReadDelegationEvidence_NestedWorkers(t *testing.T) {
	conn := evidenceDB(t)
	insertRootRow(t, conn, "parent", "root-a", "call-a", "running")
	insertNode(t, conn, "parent", "root-a", "node-a1", "root-a", "task", "running", "worker-a", 1)
	insertNode(t, conn, "parent", "root-a", "node-batch", "root-a", "batch", "running", "", 2)
	insertNode(t, conn, "parent", "root-a", "node-b1", "node-batch", "task", "completed", "worker-b", 0)

	insertRootRow(t, conn, "worker-b", "root-b", "call-b", "running")
	insertNode(t, conn, "worker-b", "root-b", "node-c", "root-b", "task", "running", "worker-c", 1)

	insertMessage(t, conn, "msg-a", "worker-a", "assistant", 10, 10, "[]")
	insertMessage(t, conn, "msg-b", "worker-b", "assistant", 20, 20, "[]")
	insertMessage(t, conn, "msg-c", "worker-c", "assistant", 30, 30, "[]")

	ev := ReadDelegationEvidence(context.Background(), evidenceObserver(conn), []string{"parent"})["parent"]
	require.True(t, ev.Complete, "a nested walk inside every cap is complete: %v", ev.Unknown)
	require.Len(t, ev.Roots, 1)
	require.True(t, ev.Roots[0].Complete)
	require.Len(t, ev.Roots[0].Workers, 2, "nested batch task and direct task are both workers")

	direct := workerBySession(t, ev.Roots[0].Workers, "worker-a")
	require.Equal(t, 1, direct.Depth)
	require.Equal(t, "running", direct.NodeState)
	require.Len(t, direct.Messages, 1)

	settled := workerBySession(t, ev.Roots[0].Workers, "worker-b")
	require.Equal(t, 2, settled.Depth, "a task inside a nested batch group is one level deeper")
	require.Equal(t, "completed", settled.NodeState, "settled links stay in the evidence")
	require.Len(t, settled.Messages, 1)

	require.Len(t, ev.Nested, 2, "both worker child sessions are followed as nested owners")
	nestedB := nestedByOwner(t, ev.Nested, "worker-b")
	require.True(t, nestedB.Complete)
	require.Len(t, nestedB.Roots, 1)
	require.Equal(t, "root-b", nestedB.Roots[0].RootID)
	require.Len(t, nestedB.Roots[0].Workers, 1)
	require.Equal(t, "worker-c", nestedB.Roots[0].Workers[0].SessionID)
	require.Equal(t, 1, nestedB.Roots[0].Workers[0].Depth)
	require.Len(t, nestedB.Roots[0].Workers[0].Messages, 1)
}

// TestReadDelegationEvidence_HierarchyCapMarksUnknown seeds one root with 65
// task children. Removing the extra LIMIT row (overflow sentinel), the
// hierarchy budget check in walkRoot, or the "unknown, not zero" marking
// returns 65 workers with a complete flag instead of 64 + hierarchy_rows.
func TestReadDelegationEvidence_HierarchyCapMarksUnknown(t *testing.T) {
	conn := evidenceDB(t)
	insertRootRow(t, conn, "parent", "root-a", "call-a", "running")
	for i := 1; i <= EvidenceHierarchyRowCap+1; i++ {
		insertNode(t, conn, "parent", "root-a", fmt.Sprintf("node-%d", i), "root-a",
			"task", "running", fmt.Sprintf("worker-%d", i), i)
	}

	ev := ReadDelegationEvidence(context.Background(), evidenceObserver(conn), []string{"parent"})["parent"]
	require.False(t, ev.Complete)
	require.Contains(t, ev.Roots[0].Unknown, EvidenceUnknownHierarchyRows)
	require.Len(t, ev.Roots[0].Workers, EvidenceHierarchyRowCap,
		"the SQL LIMIT must bound rows before worker aggregation")
	require.False(t, ev.Roots[0].Complete)
}

// TestReadDelegationEvidence_DepthCap stops a 17-level batch chain: removing
// the EvidenceDepthCap check in walkRoot discovers the depth-17 task and the
// fixture fails on the zero-worker/has-depth-unknown assertions.
func TestReadDelegationEvidence_DepthCap(t *testing.T) {
	conn := evidenceDB(t)
	insertRootRow(t, conn, "parent", "root-a", "call-a", "running")
	parent := "root-a"
	for depth := 1; depth <= EvidenceDepthCap; depth++ {
		node := fmt.Sprintf("batch-%d", depth)
		insertNode(t, conn, "parent", "root-a", node, parent, "batch", "running", "", depth)
		parent = node
	}
	insertNode(t, conn, "parent", "root-a", "too-deep", parent, "task", "running", "worker-deep", 1)

	ev := ReadDelegationEvidence(context.Background(), evidenceObserver(conn), []string{"parent"})["parent"]
	require.False(t, ev.Complete)
	require.Contains(t, ev.Roots[0].Unknown, EvidenceUnknownDepth)
	require.Empty(t, ev.Roots[0].Workers, "the worker below the depth cap must not be discovered")
}

// TestReadDelegationEvidence_PerWorkerMessageCap seeds 513 rows for one
// worker. Removing the per-worker 512 cap (or its +1 sentinel) returns all
// 513 rows with no message_rows unknown; the fixture asserts exactly 512.
func TestReadDelegationEvidence_PerWorkerMessageCap(t *testing.T) {
	conn := evidenceDB(t)
	insertRootRow(t, conn, "parent", "root-a", "call-a", "running")
	insertNode(t, conn, "parent", "root-a", "node-a", "root-a", "task", "running", "worker-a", 1)
	for i := 1; i <= EvidenceWorkerMessageRowCap+1; i++ {
		role := "tool"
		if i == EvidenceWorkerMessageRowCap+1 {
			role = "assistant"
		}
		insertMessage(t, conn, fmt.Sprintf("msg-%d", i), "worker-a", role, int64(i), int64(i), "[]")
	}

	ev := ReadDelegationEvidence(context.Background(), evidenceObserver(conn), []string{"parent"})["parent"]
	worker := workerBySession(t, ev.Roots[0].Workers, "worker-a")
	require.False(t, worker.Complete)
	require.Contains(t, worker.Unknown, EvidenceUnknownMessageRows)
	require.Len(t, worker.Messages, EvidenceWorkerMessageRowCap,
		"the per-worker SQL LIMIT must bound rows before aggregation")
	require.Equal(t, "msg-513", worker.Messages[0].ID, "newest-first order is preserved")
	require.Equal(t, "msg-2", worker.Messages[len(worker.Messages)-1].ID,
		"the 512-row cap drops exactly the oldest row")
}

// TestReadDelegationEvidence_OverallMessageCap is the shared-budget fixture:
// nine workers with 513 rows each produce 4096 returned rows total. Removing
// the shared 4096-row check (or charging only per worker) returns a 9th
// worker with rows and the total exceeds EvidenceMessageRowCap.
func TestReadDelegationEvidence_OverallMessageCap(t *testing.T) {
	conn := evidenceDB(t)
	insertRootRow(t, conn, "parent", "root-a", "call-a", "running")
	for w := 0; w < 9; w++ {
		insertNode(t, conn, "parent", "root-a", fmt.Sprintf("node-%d", w), "root-a",
			"task", "running", fmt.Sprintf("bulk-worker-%d", w), w+1)
	}
	insertManyMessages(t, conn, 9, EvidenceWorkerMessageRowCap+1)

	ev := ReadDelegationEvidence(context.Background(), evidenceObserver(conn), []string{"parent"})["parent"]
	require.False(t, ev.Complete)
	total := 0
	for _, worker := range ev.Roots[0].Workers {
		total += len(worker.Messages)
	}
	require.Equal(t, EvidenceMessageRowCap, total,
		"the overall message budget is shared across every worker")
	last := ev.Roots[0].Workers[len(ev.Roots[0].Workers)-1]
	require.Empty(t, last.Messages, "the worker after the shared budget is exhausted returns no rows")
	require.Contains(t, last.Unknown, EvidenceUnknownMessageRows)
}

// TestReadDelegationEvidence_LatestAssistantRespectsMessageCaps covers the
// extra full latest-assistant row fetched when it falls outside the page. It
// must consume both the per-worker and shared message budgets. Intended
// revert: removing the len(worker.Messages) >= EvidenceWorkerMessageRowCap and
// w.budget.messages <= 0 guards, and the w.budget.messages-- charge, appends a
// 513th per-worker row / a row past the shared budget; both length assertions
// then fail. The unknown marker also prevents a page row being read as the
// latest assistant.
func TestReadDelegationEvidence_LatestAssistantRespectsMessageCaps(t *testing.T) {
	t.Run("per worker cap", func(t *testing.T) {
		conn := evidenceDB(t)
		const sessionID = "worker-a"
		for i := 1; i <= EvidenceWorkerMessageRowCap; i++ {
			insertMessage(t, conn, fmt.Sprintf("tool-%d", i), sessionID, "tool",
				int64(1000+i), int64(1000+i), "[]")
		}
		insertMessage(t, conn, "assistant-old", sessionID, "assistant", 500, 500, "[]")

		walk := evidenceWalkWithLimits(t, conn, EvidenceRollupRowCap, EvidencePartByteCap)
		worker := &EvidenceWorker{SessionID: sessionID}
		walk.readWorkerMessages(context.Background(), worker)

		require.Len(t, worker.Messages, EvidenceWorkerMessageRowCap,
			"the outside-page latest assistant must not make a 513th row")
		require.Contains(t, worker.Unknown, EvidenceUnknownMessageRows)
		for _, msg := range worker.Messages {
			require.NotEqual(t, "assistant-old", msg.ID,
				"an omitted latest assistant must not be replaced by a page row")
		}
	})

	t.Run("shared cap", func(t *testing.T) {
		conn := evidenceDB(t)
		const sessionID = "worker-b"
		insertMessage(t, conn, "tool-new-1", sessionID, "tool", 30, 30, "[]")
		insertMessage(t, conn, "tool-new-2", sessionID, "tool", 20, 20, "[]")
		insertMessage(t, conn, "assistant-old", sessionID, "assistant", 10, 10, "[]")

		walk := evidenceWalkWithLimits(t, conn, EvidenceRollupRowCap, EvidencePartByteCap)
		walk.budget.messages = 2
		worker := &EvidenceWorker{SessionID: sessionID}
		walk.readWorkerMessages(context.Background(), worker)

		require.LessOrEqual(t, len(worker.Messages), 2,
			"the extra latest-assistant row must not exceed the shared message budget")
		require.Contains(t, worker.Unknown, EvidenceUnknownMessageRows)
		for _, msg := range worker.Messages {
			require.NotEqual(t, "assistant-old", msg.ID)
		}
	})
}

// TestReadDelegationEvidence_PartByteCap uses a single message whose stored
// parts exceed 4 MiB. Removing the projected-byte check (or decoding parts
// before charging them) exposes parts for the oversized row and loses the
// parts unknown.
func TestReadDelegationEvidence_PartByteCap(t *testing.T) {
	conn := evidenceDB(t)
	insertRootRow(t, conn, "parent", "root-a", "call-a", "running")
	insertNode(t, conn, "parent", "root-a", "node-a", "root-a", "task", "running", "worker-a", 1)
	oversized := `[{"type":"tool_result","data":{"tool_call_id":"call-1","name":"bash","content":"` +
		strings.Repeat("x", EvidencePartByteCap+1) + `"}}]`
	insertMessage(t, conn, "big", "worker-a", "assistant", 10, 10, oversized)

	ev := ReadDelegationEvidence(context.Background(), evidenceObserver(conn), []string{"parent"})["parent"]
	worker := workerBySession(t, ev.Roots[0].Workers, "worker-a")
	require.False(t, worker.Complete)
	require.Contains(t, worker.Unknown, EvidenceUnknownParts)
	require.Len(t, worker.Messages, 1, "row metadata stays readable inside the row budget")
	require.Empty(t, worker.Messages[0].Parts, "parts past the 4 MiB budget are never expanded")
}

// TestReadDelegationEvidence_PartByteAggregateBound proves the per-worker
// query itself NULLs raw parts once the cumulative byte budget is spent, so
// the Go scanner never receives the second row's raw parts. Intended revert:
// selecting parts directly (no CASE over the windowed cumulative length)
// makes the second row's parts non-NULL in the direct query and leaves no
// parts unknown in the reader; both assertions then fail.
func TestReadDelegationEvidence_PartByteAggregateBound(t *testing.T) {
	conn := evidenceDB(t)
	insertRootRow(t, conn, "parent", "root-a", "call-a", "running")
	insertNode(t, conn, "parent", "root-a", "node-a", "root-a", "task", "running", "worker-a", 1)
	first := `[{"type":"text","data":{"text":"` + strings.Repeat("x", 8) + `"}}]`
	second := `[{"type":"text","data":{"text":"` + strings.Repeat("y", 8) + `"}}]`
	insertMessage(t, conn, "msg-new", "worker-a", "assistant", 20, 20, first)
	insertMessage(t, conn, "msg-old", "worker-a", "assistant", 10, 10, second)
	budget := len(first) // exactly one row fits the aggregate part budget

	rows, err := conn.QueryContext(t.Context(), EvidenceMessagePageQuery, 10, budget, "worker-a", 10)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	loaded := map[string]bool{}
	for rows.Next() {
		var id, role, origin, noticeKind string
		var createdAt, updatedAt, fresh, rid int64
		var finished sql.NullInt64
		var summary, partsLen int
		var parts sql.NullString
		require.NoError(t, rows.Scan(&id, &role, &createdAt, &updatedAt, &finished,
			&summary, &origin, &noticeKind, &partsLen, &fresh, &rid, &parts))
		loaded[id] = parts.Valid
	}
	require.NoError(t, rows.Err())
	require.True(t, loaded["msg-new"], "the row inside the byte budget keeps its parts")
	require.False(t, loaded["msg-old"], "raw parts past the aggregate budget must be NULL before Go scans them")

	walk := evidenceWalkWithLimits(t, conn, 100, budget)
	worker := &EvidenceWorker{SessionID: "worker-a"}
	walk.readWorkerMessages(context.Background(), worker)
	require.Len(t, worker.Messages, 2)
	require.Equal(t, "msg-new", worker.Messages[0].ID)
	require.NotEmpty(t, worker.Messages[0].Parts)
	require.Empty(t, worker.Messages[1].Parts)
	require.Contains(t, worker.Unknown, EvidenceUnknownParts)
}

// TestReadDelegationEvidence_PartByteSentinelNull proves the LIMIT+1 overflow
// sentinel's parts are NULL even when the byte budget would otherwise fit
// them, and that only the data rows' bytes reach Go. Intended revert: dropping
// `rn <= ?` from the CASE in EvidenceMessagePageQuery makes the sentinel's
// parts non-NULL in the direct query and loads its bytes in readMessageRows;
// both the sentinel-NULL and total-byte assertions then fail.
func TestReadDelegationEvidence_PartByteSentinelNull(t *testing.T) {
	conn := evidenceDB(t)
	payload := func(ch string) string {
		return `[{"type":"text","data":{"text":"` + strings.Repeat(ch, 8) + `"}}]`
	}
	insertMessage(t, conn, "msg-1", "worker-s", "tool", 30, 30, payload("a"))
	insertMessage(t, conn, "msg-2", "worker-s", "tool", 20, 20, payload("b"))
	insertMessage(t, conn, "msg-3", "worker-s", "tool", 10, 10, payload("c"))
	budget := 1000 // comfortably fits all three rows; only the row-number guard nulls the sentinel

	rows, err := conn.QueryContext(t.Context(), EvidenceMessagePageQuery, 2, budget, "worker-s", 3)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	loaded := map[string]bool{}
	loadedBytes := 0
	for rows.Next() {
		row, err := scanMessageRow(rows.Scan)
		require.NoError(t, err)
		loaded[row.id] = row.partsLoaded
		if row.partsLoaded {
			loadedBytes += len(row.parts)
		}
	}
	require.NoError(t, rows.Err())
	require.True(t, loaded["msg-1"])
	require.True(t, loaded["msg-2"])
	require.False(t, loaded["msg-3"], "the overflow sentinel's parts must be NULL before the Go scan")
	require.LessOrEqual(t, loadedBytes, budget)

	walk := evidenceWalkWithLimits(t, conn, 100, budget)
	got, overflow, seen, err := walk.readMessageRows(context.Background(), "worker-s", 2)
	require.NoError(t, err)
	require.True(t, overflow)
	require.Equal(t, 3, seen, "the sentinel was returned by the query")
	require.Len(t, got, 2)
	total := 0
	for _, row := range got {
		total += len(row.parts)
	}
	require.Equal(t, 2*len(payload("a")), total,
		"the sentinel's bytes must not be loaded into Go even though they fit the byte budget")
	require.LessOrEqual(t, total, budget)
}

// TestReadDelegationEvidence_PartProjectionLeaksNoContent inserts argument,
// result and reasoning payloads. Adding any content field to EvidencePart or
// copying raw parts into the evidence makes one of these marker assertions
// fail, because the formatted evidence would contain it.
func TestReadDelegationEvidence_PartProjectionLeaksNoContent(t *testing.T) {
	conn := evidenceDB(t)
	insertRootRow(t, conn, "parent", "root-a", "call-a", "running")
	insertNode(t, conn, "parent", "root-a", "node-a", "root-a", "task", "running", "worker-a", 1)
	parts := `[{"type":"reasoning","data":{"thinking":"LEAK-THINKING","started_at":7,"finished_at":8}},` +
		`{"type":"text","data":{"text":"LEAK-TEXT"}},` +
		`{"type":"tool_call","data":{"id":"call-1","name":"bash","input":"LEAK-ARGS","finished":true}},` +
		`{"type":"tool_result","data":{"tool_call_id":"call-1","name":"bash","content":"LEAK-RESULT"}},` +
		`{"type":"finish","data":{"reason":"stop","partial":true}}]`
	insertMessage(t, conn, "msg", "worker-a", "assistant", 10, 10, parts)

	ev := ReadDelegationEvidence(context.Background(), evidenceObserver(conn), []string{"parent"})["parent"]
	worker := workerBySession(t, ev.Roots[0].Workers, "worker-a")
	require.True(t, worker.Complete)
	require.Len(t, worker.Messages, 1)
	got := worker.Messages[0].Parts
	require.Len(t, got, 5)
	require.Equal(t, "call-1", got[2].CallID)
	require.Equal(t, "bash", got[2].ToolName)
	require.Equal(t, int64(7), got[0].ReasoningStartedAt)
	require.True(t, got[4].Partial)

	rendered := fmt.Sprintf("%+v", ev)
	for _, secret := range []string{"LEAK-THINKING", "LEAK-TEXT", "LEAK-ARGS", "LEAK-RESULT"} {
		require.NotContains(t, rendered, secret, "evidence must never carry message content")
	}
}

// TestReadDelegationEvidence_PartStampsKeepsIssuedAndResultTimes pins the
// optional lane-2 event stamps on projected parts. Intended revert: removing
// IssuedAt/ResultAt from EvidencePart, or dropping the issued_at/result_at
// decode in partProjection, makes these two assertions read zero and this
// test fail -- exactly the regression where the reader silently discards the
// timing it needs to tell a call from a long tool runtime. Payload markers
// stay outside the evidence; only the stamps are kept.
func TestReadDelegationEvidence_PartStampsKeepsIssuedAndResultTimes(t *testing.T) {
	conn := evidenceDB(t)
	insertRootRow(t, conn, "parent", "root-a", "call-a", "running")
	insertNode(t, conn, "parent", "root-a", "node-a", "root-a", "task", "running", "worker-a", 1)
	parts := `[{"type":"tool_call","data":{"id":"call-1","name":"bash","input":"LEAK-ARGS","issued_at":111}},` +
		`{"type":"tool_result","data":{"tool_call_id":"call-1","name":"bash","content":"LEAK-RESULT","result_at":222}}]`
	insertMessage(t, conn, "msg", "worker-a", "assistant", 10, 10, parts)

	ev := ReadDelegationEvidence(context.Background(), evidenceObserver(conn), []string{"parent"})["parent"]
	worker := workerBySession(t, ev.Roots[0].Workers, "worker-a")
	require.True(t, worker.Complete)
	require.Len(t, worker.Messages, 1)
	got := worker.Messages[0].Parts
	require.Len(t, got, 2)
	require.Equal(t, int64(111), got[0].IssuedAt, "issued_at must survive the projection")
	require.Zero(t, got[0].ResultAt)
	require.Equal(t, int64(222), got[1].ResultAt, "result_at must survive the projection")
	require.Zero(t, got[1].IssuedAt)

	rendered := fmt.Sprintf("%+v", ev)
	for _, secret := range []string{"LEAK-ARGS", "LEAK-RESULT"} {
		require.NotContains(t, rendered, secret, "timing stamps must not reintroduce content")
	}
}

// TestReadDelegationEvidence_IncompleteReads proves a failed read returns
// named unknown evidence instead of an empty complete result. Removing either
// error path in heldRoots/walkOwner makes Complete true or drops read_error.
func TestReadDelegationEvidence_IncompleteReads(t *testing.T) {
	ctx := context.Background()

	nilHandle := ReadDelegationEvidence(ctx, nil, []string{"owner"})
	require.False(t, nilHandle["owner"].Complete)
	require.Contains(t, nilHandle["owner"].Unknown, EvidenceUnknownRead)

	conn := evidenceDB(t)
	require.NoError(t, conn.Close())
	failed := ReadDelegationEvidence(ctx, evidenceObserver(conn), []string{"owner"})
	require.False(t, failed["owner"].Complete)
	require.Contains(t, failed["owner"].Unknown, EvidenceUnknownRead)
	require.Empty(t, failed["owner"].Roots)
}

// TestReadDelegationEvidence_SingleSnapshotTransaction proves every reader
// query runs on the one read-only transaction begun from obs.DB. Intended
// revert: going back to obs.DB.QueryContext/QueryRowContext makes the trace
// see fewer begins or queries outside the transaction, so the outside list is
// non-empty (with MaxOpenConns(1) the bypassed read would also block until
// the snapshot ends). Removing the transaction entirely fails begins == 1.
func TestReadDelegationEvidence_SingleSnapshotTransaction(t *testing.T) {
	conn, trace := newTxTraceDB(t)
	insertRootRow(t, conn, "parent", "root-a", "call-a", "running")
	insertNode(t, conn, "parent", "root-a", "node-a", "root-a", "task", "running", "worker-a", 1)
	insertMessage(t, conn, "msg-a", "worker-a", "assistant", 10, 10, "[]")
	trace.reset()

	ev := ReadDelegationEvidence(context.Background(), evidenceObserver(conn), []string{"parent"})["parent"]
	require.True(t, ev.Complete, "a snapshot read inside every cap is complete: %v", ev.Unknown)
	require.Len(t, ev.Roots, 1)
	require.Len(t, ev.Roots[0].Workers, 1)

	begins, inside, outside := trace.counts()
	require.Equal(t, 1, begins, "the reader must begin exactly one snapshot transaction")
	require.Empty(t, outside, "no reader query may run outside that transaction")
	require.Greater(t, inside, 0, "the reader's queries must actually use the transaction")
}

// TestReadDelegationEvidence_WorkerAssignedAt proves the task node's existing
// created_at is projected as the assignment baseline.
func TestReadDelegationEvidence_WorkerAssignedAt(t *testing.T) {
	t.Parallel()
	conn := evidenceDB(t)
	insertRootRow(t, conn, "owner", "root", "call", "running")
	insertNode(t, conn, "owner", "root", "task", "root", "task", "running", "child", 1)
	_, err := conn.ExecContext(t.Context(), `UPDATE batch_nodes SET created_at = 12345 WHERE node_id = 'task'`)
	require.NoError(t, err)
	ev := ReadDelegationEvidence(t.Context(), evidenceObserver(conn), []string{"owner"})["owner"]
	require.Len(t, ev.Roots, 1)
	require.Len(t, ev.Roots[0].Workers, 1)
	require.EqualValues(t, 12345, ev.Roots[0].Workers[0].AssignedAt)
}

// TestReadDelegationEvidence_AssignedAtOnlyFromLiveLinks pins that a later
// terminal duplicate link cannot reset a live worker's assignment baseline.
func TestReadDelegationEvidence_AssignedAtOnlyFromLiveLinks(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		liveOrdinal    int
		settledOrdinal int
	}{
		{"live first, terminal second", 1, 2},
		{"terminal first, live second", 2, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			conn := evidenceDB(t)
			insertRootRow(t, conn, "owner", "root", "call", "running")
			insertNode(t, conn, "owner", "root", "live-task", "root", "task", "running", "child", tc.liveOrdinal)
			insertNode(t, conn, "owner", "root", "settled-task", "root", "task", "completed", "child", tc.settledOrdinal)
			_, err := conn.ExecContext(t.Context(), `
				UPDATE batch_nodes SET created_at = 100 WHERE node_id = 'live-task';
				UPDATE batch_nodes SET created_at = 200 WHERE node_id = 'settled-task'`)
			require.NoError(t, err)
			ev := ReadDelegationEvidence(t.Context(), evidenceObserver(conn), []string{"owner"})["owner"]
			require.Len(t, ev.Roots, 1)
			require.Len(t, ev.Roots[0].Workers, 1)
			require.Equal(t, "running", ev.Roots[0].Workers[0].NodeState)
			require.EqualValues(t, 100, ev.Roots[0].Workers[0].AssignedAt)
		})
	}
}

// TestDelegationWorkerPulses reads the nonblocking lock mtime pulse.
func TestDelegationWorkerPulses(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := sessionlock.SessionLockPath(dir, "worker-pulse")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte("1234\n"), 0o644))
	want := time.Unix(1_700_000_000, 0)
	require.NoError(t, os.Chtimes(path, want, want))
	got := DelegationWorkerPulses(dir, []string{"worker-pulse", "missing"})
	require.Equal(t, want.Unix(), got["worker-pulse"])
	require.NotContains(t, got, "missing")
}
