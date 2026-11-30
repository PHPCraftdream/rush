// CreateTaskSession idempotency (task #1038, doc sec.3.8): the deterministic
// per-delegation session id can be claimed twice for the SAME parent (a
// retried tool call, or an ASYNC-01 dead-host recovery reusing the id) and
// must return the existing row, never a raw UNIQUE-constraint error; the
// same id under a DIFFERENT parent stays an error.
package session

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestCreateTaskSession_IdempotentForSameParent pins the happy repeat: the
// second call with the SAME (toolCallID, parentSessionID) pair returns the
// row the first call created, not a constraint error.
//
// Revert-check performed: reverted CreateTaskSession to the pre-#1038 body
// (plain CreateSession, no isSessionsIDUniqueConstraintError branch). This
// test FAILED with a raw "UNIQUE constraint failed: sessions.id" error.
// Restored the step-6 version; re-ran, passed. Diffed session_lifecycle.go
// against git HEAD after restoring: matches the committed step-6 code.
func TestCreateTaskSessionAfterParentDeletionLeavesNoOrphan(t *testing.T) {
	t.Parallel()
	conn, q := newTestDB(t)
	s := NewService(q, conn)
	ctx := context.Background()
	parent, err := s.Create(ctx, "parent")
	require.NoError(t, err)
	deleter, ok := s.(interface {
		DeleteTree(context.Context, []string) error
	})
	require.True(t, ok)
	require.NoError(t, deleter.DeleteTree(ctx, []string{parent.ID}))
	_, err = s.CreateTaskSession(ctx, "after-parent-delete", parent.ID, "task")
	require.ErrorContains(t, err, "parent session "+parent.ID+" does not exist")
	var count int
	require.NoError(t, conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM sessions WHERE id LIKE 'after-parent-delete%' OR parent_session_id=?", parent.ID).Scan(&count))
	require.Zero(t, count, "a task created after parent deletion must not leave an orphan")
}

func TestCreateChildSessionsRequireExistingParent(t *testing.T) {
	t.Parallel()
	conn, q := newTestDB(t)
	s := NewService(q, conn)
	ctx := context.Background()

	_, err := s.CreateTaskSession(ctx, "missing-task", "missing-parent", "task")
	require.ErrorContains(t, err, "parent session missing-parent does not exist")
	_, err = s.CreateTitleSession(ctx, "missing-parent")
	require.ErrorContains(t, err, "parent session missing-parent does not exist")
	depthCreator, ok := s.(interface {
		CreateTaskSessionWithAgentDepth(context.Context, string, string, string, int) (Session, error)
	})
	require.True(t, ok)
	_, err = depthCreator.CreateTaskSessionWithAgentDepth(ctx, "missing-depth", "missing-parent", "task", 1)
	require.ErrorContains(t, err, "parent session missing-parent does not exist")

	var count int
	require.NoError(t, conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM sessions WHERE id IN ('missing-task','title-missing-parent','missing-depth')").Scan(&count))
	require.Zero(t, count, "failed parent validation must not leave child rows")
}

func TestCreateTaskSession_IdempotentForSameParent(t *testing.T) {
	t.Parallel()
	conn, q := newTestDB(t)
	s := NewService(q, conn)
	ctx := context.Background()

	parent, err := s.Create(ctx, "parent")
	require.NoError(t, err)

	first, err := s.CreateTaskSession(ctx, "tool-call-1", parent.ID, "delegation")
	require.NoError(t, err)
	require.Equal(t, parent.ID, first.ParentSessionID)

	second, err := s.CreateTaskSession(ctx, "tool-call-1", parent.ID, "delegation retry")
	require.NoError(t, err, "a repeat claim for the SAME parent must return the existing row, not a constraint error")
	require.Equal(t, first.ID, second.ID)
	require.Equal(t, parent.ID, second.ParentSessionID)
	require.Equal(t, "delegation", second.Title, "the EXISTING row's own title survives -- the retry's title argument is not applied")
}

// TestCreateTaskSession_DifferentParentStaysAnError pins the negative half:
// the same toolCallID reused under a DIFFERENT parent is never silently
// accepted.
func TestCreateTaskSession_DifferentParentStaysAnError(t *testing.T) {
	t.Parallel()
	conn, q := newTestDB(t)
	s := NewService(q, conn)
	ctx := context.Background()

	parentA, err := s.Create(ctx, "parent-a")
	require.NoError(t, err)
	parentB, err := s.Create(ctx, "parent-b")
	require.NoError(t, err)

	_, err = s.CreateTaskSession(ctx, "tool-call-1", parentA.ID, "delegation")
	require.NoError(t, err)

	_, err = s.CreateTaskSession(ctx, "tool-call-1", parentB.ID, "delegation")
	require.Error(t, err)
	require.Contains(t, err.Error(), "different parent")
}
