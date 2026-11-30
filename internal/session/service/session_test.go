package session

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"

	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/PHPCraftdream/rush/internal/store/db/dbtest"
)

func TestDeleteTreeGuardRollbackBeforeDelete(t *testing.T) {
	dbConn, q := newTestDB(t)
	svc := NewService(q, dbConn)
	ctx := context.Background()
	_, err := dbConn.ExecContext(ctx, "INSERT INTO sessions(id,title,updated_at,created_at) VALUES('guard-root','root',1,1)")
	require.NoError(t, err)
	guarded, ok := svc.(interface {
		DeleteTreeGuarded(context.Context, []string, func(context.Context, *sql.Tx) error) error
	})
	require.True(t, ok)
	called := false
	sentinel := errors.New("reject guarded deletion")
	err = guarded.DeleteTreeGuarded(ctx, []string{"guard-root"}, func(_ context.Context, tx *sql.Tx) error {
		called = true
		var count int
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM sessions WHERE id='guard-root'").Scan(&count); err != nil {
			return err
		}
		return sentinel
	})
	require.ErrorIs(t, err, sentinel)
	require.True(t, called)
	var count int
	require.NoError(t, dbConn.QueryRowContext(ctx, "SELECT COUNT(*) FROM sessions WHERE id='guard-root'").Scan(&count))
	require.Equal(t, 1, count)
}

func TestDeleteTreeRollbackOnFailure(t *testing.T) {
	dbConn, q := newTestDB(t)
	svc := NewService(q, dbConn)
	ctx := context.Background()
	_, err := dbConn.ExecContext(ctx, "INSERT INTO sessions(id,title,updated_at,created_at) VALUES('tree-root','root',1,1),('tree-child','child',1,1)")
	require.NoError(t, err)
	_, err = dbConn.ExecContext(ctx, "CREATE TRIGGER reject_child_delete BEFORE DELETE ON sessions WHEN OLD.id='tree-child' BEGIN SELECT RAISE(ABORT,'injected failure'); END")
	require.NoError(t, err)
	treeDeleter, ok := svc.(interface {
		DeleteTree(context.Context, []string) error
	})
	require.True(t, ok)
	deleteErr := treeDeleter.DeleteTree(ctx, []string{"tree-root", "tree-child"})
	var count int
	require.NoError(t, dbConn.QueryRowContext(ctx, "SELECT COUNT(*) FROM sessions WHERE id IN ('tree-root','tree-child')").Scan(&count))
	require.Equal(t, 2, count)
	require.Error(t, deleteErr, "injected child-delete failure must roll back the complete tree")
}

func newTestDB(t *testing.T) (*sql.DB, *db.Queries) {
	t.Helper()
	// Use file-based database in temp dir to avoid connection pool issues with :memory:
	// Each connection to :memory: creates a separate database; when sql.Open recycles
	// a connection (e.g., after ErrBadConn from context cancellation), data is lost.
	dbPath := filepath.Join(t.TempDir(), "test.DB")
	sqlDB, err := dbtest.Open(dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { sqlDB.Close() })

	// Run migrations
	_, err = sqlDB.ExecContext(context.Background(), `
		CREATE TABLE sessions (
			id TEXT PRIMARY KEY,
			parent_session_id TEXT,
			title TEXT NOT NULL,
			message_count INTEGER NOT NULL DEFAULT 0,
			prompt_tokens INTEGER NOT NULL DEFAULT 0,
			completion_tokens INTEGER NOT NULL DEFAULT 0,
			cost REAL NOT NULL DEFAULT 0.0,
			updated_at INTEGER NOT NULL,
			created_at INTEGER NOT NULL,
			summary_message_id TEXT,
			todos TEXT,
			smart_model_provider TEXT,
			smart_model_id TEXT,
			smart_model_reasoning_effort TEXT DEFAULT 'medium',
			fast_model_provider TEXT,
			fast_model_id TEXT,
			fast_model_reasoning_effort TEXT DEFAULT 'medium',
			worker_model_provider TEXT,
			worker_model_id TEXT,
			worker_model_reasoning_effort TEXT,
			reviewer_model_provider TEXT,
			reviewer_model_id TEXT,
			reviewer_model_reasoning_effort TEXT,
			system_prompt TEXT DEFAULT '',
			yolo_enabled INTEGER NOT NULL DEFAULT 0,
			deleted_todos TEXT NOT NULL DEFAULT '[]',
			cancel_requested INTEGER NOT NULL DEFAULT 0,
			ended_reason TEXT NOT NULL DEFAULT '',
			budget_max_cost REAL NOT NULL DEFAULT 0,
			budget_max_tokens INTEGER NOT NULL DEFAULT 0,
			budget_timeout_sec INTEGER NOT NULL DEFAULT 0,
			parent_cost_accounted REAL NOT NULL DEFAULT 0,
			origin TEXT DEFAULT '' NOT NULL,
			cost_self REAL NOT NULL DEFAULT 0,
			cost_base REAL NOT NULL DEFAULT 0,
			cost_parent_id TEXT NOT NULL DEFAULT '',
			workspace_root TEXT NOT NULL DEFAULT '',
			git_branch TEXT NOT NULL DEFAULT ''
		);

		CREATE TABLE session_agent_depth (
			session_id TEXT PRIMARY KEY NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
			remaining_depth INTEGER NOT NULL CHECK (remaining_depth BETWEEN 0 AND 32)
		);

		CREATE TABLE session_agent_model_role (
			session_id TEXT PRIMARY KEY NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
			requested_role TEXT NOT NULL CHECK (requested_role IN ('', 'smart', 'fast', 'worker', 'reviewer'))
		);

		CREATE TABLE session_role_contracts (
			session_id TEXT PRIMARY KEY NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
			contract_json TEXT NOT NULL
		);

		CREATE TABLE session_root_role_contracts (
			session_id TEXT PRIMARY KEY NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
			logical_call_id TEXT NOT NULL,
			contract_json TEXT
		);

		CREATE TABLE session_permissions (
			id TEXT PRIMARY KEY,
			session_id TEXT NOT NULL,
			tool_name TEXT NOT NULL,
			action TEXT NOT NULL,
			path TEXT NOT NULL,
			enabled INTEGER NOT NULL DEFAULT 1,
			created_at INTEGER NOT NULL
		);

		CREATE TABLE queue_tasks (
			id TEXT PRIMARY KEY,
			session_id TEXT,
			status TEXT NOT NULL
		);

		CREATE TABLE messages (
			id TEXT PRIMARY KEY,
			session_id TEXT NOT NULL,
			role TEXT NOT NULL,
			parts TEXT NOT NULL DEFAULT '[]',
			model TEXT,
			provider TEXT,
			reasoning_effort TEXT DEFAULT 'medium',
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL,
			finished_at INTEGER,
			is_summary_message INTEGER NOT NULL DEFAULT 0,
			pinned INTEGER NOT NULL DEFAULT 0,
			hidden INTEGER NOT NULL DEFAULT 0,
			auto_resumed INTEGER NOT NULL DEFAULT 0,
			background_job_notice INTEGER NOT NULL DEFAULT 0,
			input_tokens INTEGER,
			output_tokens INTEGER,
			reasoning_tokens INTEGER,
			cache_creation_tokens INTEGER,
			cache_read_tokens INTEGER,
			total_tokens INTEGER,
			cost_usd REAL,
			usage_provider TEXT,
			usage_model TEXT,
			cache_support TEXT,
			usage_estimated INTEGER,
			origin TEXT DEFAULT '' NOT NULL,
			checkpoint_generation INTEGER NOT NULL DEFAULT 0,
			notice_kind TEXT NOT NULL DEFAULT ''
		);

		CREATE TABLE files (
			id TEXT PRIMARY KEY,
			session_id TEXT NOT NULL,
			path TEXT NOT NULL,
			content TEXT NOT NULL,
			version INTEGER NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL,
			UNIQUE(path, session_id, version)
		);

		CREATE TABLE read_files (
			session_id TEXT NOT NULL,
			path TEXT NOT NULL,
			read_at INTEGER NOT NULL,
			PRIMARY KEY (session_id, path)
		);

		CREATE TABLE pending_injects (
			id TEXT PRIMARY KEY,
			session_id TEXT NOT NULL,
			message_id TEXT NOT NULL,
			content TEXT NOT NULL,
			interrupt INTEGER NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL
		);

		CREATE TABLE session_run_queue (
			id TEXT PRIMARY KEY,
			session_id TEXT NOT NULL,
			call_data TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT 'pending',
			leased_by TEXT,
			leased_at INTEGER,
			lease_expires_at INTEGER,
			attempts INTEGER NOT NULL DEFAULT 0,
			last_error TEXT,
			terminal_failure INTEGER NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL
		);

		CREATE TABLE orphan_call_outbox (
			id TEXT PRIMARY KEY,
			session_id TEXT NOT NULL REFERENCES sessions (id) ON DELETE CASCADE,
			call_data TEXT NOT NULL,
			status TEXT NOT NULL CHECK(status IN ('pending', 'processing', 'done', 'failed')),
			attempts INTEGER NOT NULL DEFAULT 0,
			max_attempts INTEGER NOT NULL DEFAULT 5,
			last_error TEXT,
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL
		);

		CREATE INDEX idx_files_session_id ON files(session_id);
		CREATE INDEX idx_files_path ON files(path);
		CREATE INDEX idx_messages_session_id ON messages(session_id);
		CREATE INDEX idx_pending_injects_session_id ON pending_injects(session_id);
		CREATE INDEX idx_session_run_queue_session_status ON session_run_queue(session_id, status);
		CREATE INDEX idx_session_run_queue_created_at ON session_run_queue(created_at);
		CREATE INDEX idx_orphan_call_outbox_status ON orphan_call_outbox(status, created_at);
		CREATE INDEX idx_orphan_call_outbox_session_id ON orphan_call_outbox(session_id);
	`)
	require.NoError(t, err)
	require.NoError(t, dbtest.ApplyFinalizationFencingSchema(context.Background(), sqlDB))

	return sqlDB, db.New(sqlDB)
}
