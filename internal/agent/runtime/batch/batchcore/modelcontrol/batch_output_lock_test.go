package modelcontrol

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchmeta"
	"github.com/PHPCraftdream/rush/internal/session/batch/sessionbatch"
	"github.com/PHPCraftdream/rush/internal/session/batch/sessionbatchread"
	"github.com/PHPCraftdream/rush/internal/session/jobbatch"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/stretchr/testify/require"
)

// notStartedRunner answers like a shell leaf that has no handle yet.
type notStartedRunner struct{ runningOutputBlockRunner }

func (notStartedRunner) Output(context.Context, jobbatch.ID, uint64) (jobbatch.OutputChunk, error) {
	return jobbatch.OutputChunk{}, jobbatch.ErrNotStarted
}

func TestAccessOutputShowsMachineLockWait(t *testing.T) {
	old := batchOutputReadWait
	batchOutputReadWait = 40 * time.Millisecond
	t.Cleanup(func() { batchOutputReadWait = old })
	batchmeta.NoteJobLockWait("waiting", "go-build")
	t.Cleanup(func() { batchmeta.ForgetJobProgress("waiting") })

	root := db.BatchNode{RootID: "root", Kind: "batch", OwnerSessionID: "caller", HostID: "host"}
	store := modelOutputStore{snapshot: sessionbatch.BatchSnapshot{
		Root: root,
		Nodes: []db.BatchNode{
			root,
			{NodeID: "waiting", RootID: "root", Kind: "task", ParentID: sql.NullString{String: "root", Valid: true}},
		},
	}}
	live := runningOutputLiveReader{result: sessionbatchread.BatchLevelResult{
		Complete: true,
		Node:     sessionbatchread.BatchLiveNode{NodeID: "root", Kind: "batch"},
		Subtree: []sessionbatchread.BatchLiveNode{
			{NodeID: "waiting", Kind: "task", TaskKind: "bash", State: "running", StartedAt: time.Now()},
		},
	}}
	access := NewAccess(store, live, modelOutputSessions{}, notStartedRunner{}, nil, "host", "runner")

	got, err := access.Output(context.Background(), "caller", "root", "waiting", 0)
	require.NoError(t, err)
	out, ok := got.(map[string]any)
	require.True(t, ok)
	require.Equal(t, "running", out["output_status"])
	require.Equal(t, "go-build", out["waiting_for_lock"])
	require.Contains(t, out["message"], `waits for machine lock "go-build"`)
	jobs, ok := out["running_jobs"].([]map[string]any)
	require.True(t, ok)
	require.Len(t, jobs, 1)
	require.Equal(t, "go-build", jobs[0]["waiting_for_lock"])
}
