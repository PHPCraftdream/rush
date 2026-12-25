package permission

import (
	"context"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/kit/sync/pubsub"
	"github.com/stretchr/testify/require"
)

// requireAsked proves opts waits for a question owned by owner, then denies it.
func requireAsked(t *testing.T, svc *permissionService, opts CreatePermissionRequest, owner string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	requests := svc.Subscribe(ctx)
	type outcome struct {
		granted bool
		err     error
	}
	result := make(chan outcome, 1)
	go func() {
		granted, err := svc.Request(ctx, opts)
		result <- outcome{granted, err}
	}()
	var event pubsub.Event[PermissionRequest]
	select {
	case event = <-requests:
	case got := <-result:
		t.Fatalf("decided without a question: %+v", got)
	case <-ctx.Done():
		t.Fatal("no question was published")
	}
	require.Equal(t, opts.SessionID, event.Payload.SessionID)
	require.Equal(t, owner, event.Payload.PolicyOwner)
	svc.Deny(event.Payload)
	got := <-result
	require.NoError(t, got.err)
	require.False(t, got.granted)
}

func requireGranted(t *testing.T, svc *permissionService, ctx context.Context, opts CreatePermissionRequest) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	granted, err := svc.Request(ctx, opts)
	require.NoError(t, err)
	require.True(t, granted)
}

func TestSessionAskPolicyOutranksAutoApprove(t *testing.T) {
	svc := newSessionDenyTestService(t)
	svc.AutoApproveSession("sid")
	svc.SetSessionAsk("sid", "run")
	svc.InheritSessionAutoApprove("sid", "child")

	for _, id := range []string{"sid", "child"} {
		requireAsked(t, svc, CreatePermissionRequest{SessionID: id, ToolCallID: id, ToolName: "bash", Action: "execute"}, "run")
	}

	svc.ReleaseSessionPolicy("sid", "run")
	for _, id := range []string{"sid", "child"} {
		requireGranted(t, svc, t.Context(), CreatePermissionRequest{SessionID: id, ToolCallID: id, ToolName: "bash", Action: "execute"})
	}
}

func TestSessionAskPolicyIgnoresSkipButKeepsAllowListAndHook(t *testing.T) {
	svc := newSessionDenyTestService(t)
	svc.SetSkipRequests(true)
	svc.allowedTools = []string{"listed"}
	svc.SetSessionAsk("sid", "run")

	requireAsked(t, svc, CreatePermissionRequest{SessionID: "sid", ToolCallID: "skip", ToolName: "bash", Action: "execute"}, "run")
	requireGranted(t, svc, t.Context(), CreatePermissionRequest{SessionID: "sid", ToolCallID: "listed", ToolName: "listed"})
	requireGranted(t, svc, WithHookApproval(t.Context(), "hook"), CreatePermissionRequest{SessionID: "sid", ToolCallID: "hook", ToolName: "bash", Action: "execute"})
}

func TestSessionPolicyStrictestLiveModeApplies(t *testing.T) {
	svc := newSessionDenyTestService(t)
	svc.SetSessionReadonly("sid", "old")
	svc.SetSessionAuto("sid", "new")
	svc.InheritSessionPolicy("sid", "child")

	for _, id := range []string{"sid", "child"} {
		active, allowed := svc.SessionPolicyDecision(id, "bash", "execute")
		require.True(t, active)
		require.False(t, allowed)
		require.True(t, svc.RunRestricted(id))
	}

	// ask sits between readonly and auto.
	svc.SetSessionAsk("sid", "asking")
	_, allowed := svc.SessionPolicyDecision("sid", "bash", "execute")
	require.False(t, allowed)
	svc.ReleaseSessionPolicy("sid", "old")
	active, _ := svc.SessionPolicyDecision("sid", "bash", "execute")
	require.False(t, active, "ask outranks the newer auto")
	requireAsked(t, svc, CreatePermissionRequest{SessionID: "sid", ToolCallID: "call", ToolName: "bash", Action: "execute"}, "asking")
	active, allowed = svc.SessionPolicyDecision("child", "bash", "execute")
	require.True(t, active)
	require.True(t, allowed, "the released readonly entry leaves the child too")
}

func TestSessionPolicyReleaseRestoresPreviousAsk(t *testing.T) {
	svc := newSessionDenyTestService(t)
	svc.AutoApproveSession("sid")
	svc.SetSessionAsk("sid", "first")
	svc.SetSessionAsk("sid", "second")
	svc.ReleaseSessionPolicy("sid", "second")
	requireAsked(t, svc, CreatePermissionRequest{SessionID: "sid", ToolCallID: "call", ToolName: "bash", Action: "execute"}, "first")
}
