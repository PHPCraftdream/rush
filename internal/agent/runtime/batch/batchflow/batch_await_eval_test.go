package batchflow

import (
	"context"
	"errors"
	"testing"

	"github.com/PHPCraftdream/rush/internal/session"
	"github.com/stretchr/testify/require"
)

func TestRebuiltChildQuestionStatePassesSessionID(t *testing.T) {
	const sessionID = "durable-child-session"
	called := false
	isDurableChild := func(_ context.Context, gotSessionID string) (bool, error) {
		called = true
		require.Equal(t, sessionID, gotSessionID)
		return true, nil
	}

	delegated, err := RebuiltChildQuestionState(t.Context(), sessionID, isDurableChild)
	require.NoError(t, err)
	require.True(t, called)
	require.True(t, delegated)
}

func TestRebuiltChildQuestionStateReturnsFalseForNonChild(t *testing.T) {
	delegated, err := RebuiltChildQuestionState(t.Context(), "root-session", func(context.Context, string) (bool, error) {
		return false, nil
	})
	require.NoError(t, err)
	require.False(t, delegated)
}

func TestRebuiltChildQuestionStateWrapsLookupError(t *testing.T) {
	lookupErr := errors.New("lookup failed")
	delegated, err := RebuiltChildQuestionState(t.Context(), "unreadable-session", func(context.Context, string) (bool, error) {
		return false, lookupErr
	})
	require.False(t, delegated)
	require.ErrorIs(t, err, lookupErr)
	require.ErrorContains(t, err, "resolve rebuilt question policy")
}

// TestBatchAwaitNotifyEachChildFinished is the white-box half of the
// notify-each check moved from internal/agent/batch_await_test.go (the
// agent-glue half, stored root mode through batchAwaitNotifyModes, stayed in
// the agent package). The root test cannot name the unexported
// batchAwaitTarget fields, so the evaluation runs here, against the same
// production entry (BatchAwaitWorker's internal batchAwaitEvaluateFor path).
func TestBatchAwaitNotifyEachChildFinished(t *testing.T) {
	ref := session.BatchLiveRef{OwnerSessionID: "s1", RootID: "each-root"}
	live := session.BatchLevelResult{
		Ref: ref, Complete: true,
		Node:     session.BatchLiveNode{ToolCallID: "call-each-root"},
		Children: []session.BatchLiveNode{{State: "running"}},
	}
	levels := session.BatchCapturedLevels{Complete: true, Roots: []session.BatchLevelResult{live}}
	targets := []batchAwaitTarget{{ref: ref, notifyAll: false}}
	finished, remaining := batchAwaitEvaluateFor("any", targets, levels)
	require.Empty(t, finished)
	require.Len(t, remaining, 1)

	live.Children = []session.BatchLiveNode{{State: "completed"}}
	levels = session.BatchCapturedLevels{Complete: true, Roots: []session.BatchLevelResult{live}}
	finished, remaining = batchAwaitEvaluateFor("any", targets, levels)
	require.Len(t, finished, 1)
	require.Empty(t, remaining)
}
