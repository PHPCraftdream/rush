package toolwrap

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"charm.land/fantasy"
	stopctl "github.com/PHPCraftdream/rush/internal/kit/fs/stopcontrol"
	"github.com/stretchr/testify/require"
)

type blockingContextTool struct {
	started chan context.Context
	release chan struct{}
}

func (t *blockingContextTool) Info() fantasy.ToolInfo                     { return fantasy.ToolInfo{Name: "blocking"} }
func (t *blockingContextTool) ProviderOptions() fantasy.ProviderOptions   { return nil }
func (t *blockingContextTool) SetProviderOptions(fantasy.ProviderOptions) {}
func (t *blockingContextTool) Run(ctx context.Context, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
	t.started <- ctx
	select {
	case <-ctx.Done():
		return fantasy.ToolResponse{}, ctx.Err()
	case <-t.release:
		return fantasy.NewTextResponse("finished"), nil
	}
}

func activeStop(t *testing.T, dir, scope string) stopctl.Stop {
	t.Helper()
	// Never let stopctl tests observe or mutate a user's real global stop.
	t.Setenv("RUSH_GLOBAL_DIR", t.TempDir())
	t.Setenv("RUSH_GLOBAL_DATA", "")
	t.Setenv("XDG_DATA_HOME", "")
	s := stopctl.Stop{End: time.Now().Add(time.Hour).UTC(), CreatedAt: time.Now().UTC(), Reason: "maintenance", Scope: scope}
	require.NoError(t, stopctl.Write(dir, s))
	return s
}

func TestStopGateWaitsSelectedGraceThenCancelsToolContext(t *testing.T) {
	dir := t.TempDir()
	checker := &StopChecker{DataDirectory: dir}
	const grace = 350 * time.Millisecond
	inner := &blockingContextTool{started: make(chan context.Context, 1), release: make(chan struct{})}
	tool := WithStopGate([]fantasy.AgentTool{inner}, checker, grace)[0]
	result := make(chan error, 1)
	go func() { _, err := tool.Run(context.Background(), fantasy.ToolCall{Name: "blocking"}); result <- err }()
	toolCtx := <-inner.started
	stop := activeStop(t, dir, "local")
	before := time.Now()
	select {
	case <-toolCtx.Done():
		t.Fatal("tool context canceled before selected grace")
	case <-time.After(grace / 2):
	}
	err := <-result
	require.Error(t, err)
	var stopped *ErrStopped
	require.True(t, errors.As(err, &stopped))
	require.Equal(t, stop.Scope, stopped.Stop.Scope)
	require.GreaterOrEqual(t, time.Since(before), grace)
	require.ErrorIs(t, toolCtx.Err(), context.Canceled)
}

func TestStopGateLetsToolUnwindDuringGraceAndReturnsTypedStop(t *testing.T) {
	t.Setenv("RUSH_GLOBAL_DIR", t.TempDir())
	t.Setenv("RUSH_GLOBAL_DATA", "")
	t.Setenv("XDG_DATA_HOME", "")
	dir := t.TempDir()
	checker := &StopChecker{DataDirectory: dir}
	inner := &blockingContextTool{started: make(chan context.Context, 1), release: make(chan struct{})}
	tool := WithStopGate([]fantasy.AgentTool{inner}, checker, time.Second)[0]
	var wg sync.WaitGroup
	wg.Add(1)
	result := make(chan error, 1)
	go func() { defer wg.Done(); _, err := tool.Run(context.Background(), fantasy.ToolCall{}); result <- err }()
	<-inner.started
	activeStop(t, dir, "local")
	// The poll interval is 100ms; releasing later guarantees the stop has
	// been observed while proving Run itself is joined before returning.
	time.Sleep(150 * time.Millisecond)
	close(inner.release)
	err := <-result
	wg.Wait()
	var stopped *ErrStopped
	require.True(t, errors.As(err, &stopped), "tool completion during grace remains a typed stop")
}

func TestStopGateRefusesGlobalStopBeforeStartingTool(t *testing.T) {
	global := t.TempDir()
	t.Setenv("RUSH_GLOBAL_DIR", global)
	t.Setenv("RUSH_GLOBAL_DATA", "")
	t.Setenv("XDG_DATA_HOME", "")
	stop := stopctl.Stop{End: time.Now().Add(time.Hour).UTC(), CreatedAt: time.Now().UTC(), Reason: "maintenance", Scope: "global"}
	require.NoError(t, stopctl.Write(filepath.Join(global, "data"), stop))
	inner := &blockingContextTool{started: make(chan context.Context, 1), release: make(chan struct{})}
	tool := WithStopGate([]fantasy.AgentTool{inner}, &StopChecker{}, time.Second)[0]
	_, err := tool.Run(context.Background(), fantasy.ToolCall{})
	var stopped *ErrStopped
	require.True(t, errors.As(err, &stopped))
	require.Equal(t, "global", stopped.Stop.Scope)
	select {
	case <-inner.started:
		t.Fatal("tool started after global stop")
	default:
	}
}
