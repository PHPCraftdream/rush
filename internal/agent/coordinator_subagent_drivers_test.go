package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchinst"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/toolwrap"
	"github.com/PHPCraftdream/rush/internal/agent/safety/permission"
	"github.com/PHPCraftdream/rush/internal/config"
	session "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/stretchr/testify/require"
)

// TestSubAgentWorkTerminal_DriverBusyIsNotTerminal (task #1049 fix item 3)
// was DELETED as an obsolete contract: its mechanism -- subAgentWorkTerminal
// and the ledger's childScopeDrained busy gate it consulted -- is gone. In
// the batch world a busy driver cannot be raced by a release: releases ride
// the recheck wake's own Run (a busy session's turn queues in the mailbox and
// the release lands only after the work drains), and the launch-side busy
// gate is drainPermitted/CLIScope, pinned by batch_scope_recovery_test.go.
// The registry/generation and allowlist contracts below are retained.
// TestSubAgentDriverRegistry_ReleaseIfCurrentIsGenerationGuarded pins §6.2's
// compare-and-delete: a stale generation observed before a resume_session_id
// re-registered the same child id must never delete the newer record.
//
// Revert-check performed: replaced releaseIfCurrent's compare-and-delete
// body with an unconditional `delete(r.byChild, childSessionID); return
// true`. This test FAILED (the stale g1 release removed the g2 record,
// current.ok became false). Restored the compare-and-delete; re-ran, passed.
func TestSubAgentDriverRegistry_ReleaseIfCurrentIsGenerationGuarded(t *testing.T) {
	t.Parallel()
	r := toolwrap.NewRegistry()
	g1 := r.Register("child-1", toolwrap.Driver{Agent: &mockSessionAgent{}})
	g2 := r.Register("child-1", toolwrap.Driver{Agent: &mockSessionAgent{}})
	require.NotEqual(t, g1, g2, "a re-registration must bump the generation")

	require.False(t, r.ReleaseIfCurrent("child-1", g1),
		"a stale (superseded) generation must not release the current record")
	current, ok := r.Get("child-1")
	require.True(t, ok, "the newer record must still be present")
	require.Equal(t, g2, current.Generation)

	require.True(t, r.ReleaseIfCurrent("child-1", g2),
		"the CURRENT generation must successfully release the record")
	_, ok = r.Get("child-1")
	require.False(t, ok)
}

// TestReleaseDriverIfScopeClosed_RemovesDriverAndAllowlist pins §6.2's whole
// path: releasing a child's scope removes both the driver record and its
// generation-bound allowlist entry.
//
// Revert-check performed: commented out the
// `l.coord.releaseDriverIfScopeClosed(childSessionID)` call in recheckChild's
// tail (work_ledger_delegation.go) and, for this direct-unit-call variant,
// temporarily made releaseDriverIfScopeClosed a no-op. This test FAILED (the
// driver remained registered and spy.clears stayed empty). Restored both;
// re-ran, passed.
func TestReleaseDriverIfScopeClosed_RemovesDriverAndAllowlist(t *testing.T) {
	t.Parallel()
	spy := newAllowlistSpy(t)
	coord := &coordinator{permissions: spy, subAgentDrivers: toolwrap.NewRegistry()}

	allowlist, err := permission.BuildRunAllowlist(permission.RunAllowlistSpec{Restrict: true, AllowTools: []string{"view"}})
	require.NoError(t, err)
	spy.SetSessionRunAllowlist("parent-1", allowlist)

	gen := coord.subAgentDrivers.Register("child-1", toolwrap.Driver{Agent: &mockSessionAgent{}, ParentSessionID: "parent-1"})
	spy.mgr.InheritSessionRunAllowlistForGeneration("parent-1", "child-1", gen)

	coord.releaseDriverIfScopeClosed("child-1")

	_, ok := coord.subAgentDrivers.Get("child-1")
	require.False(t, ok, "the driver record must be removed once the scope closes")

	spy.mu.Lock()
	defer spy.mu.Unlock()
	require.Len(t, spy.clears, 1, "the allowlist entry must be cleared exactly once")
	require.Equal(t, "child-1", spy.clears[0])
}

// TestRunSubAgent_ResumeAfterScopeClosedReArmsAllowlist pins §6.2's closing
// argument: releasing a child's scope does not strand a LATER resume without
// a policy -- resume_session_id's full runSubAgent path always re-registers
// the driver and re-inherits the allowlist before the child's next turn.
func TestRunSubAgent_ResumeAfterScopeClosedReArmsAllowlist(t *testing.T) {
	const providerID = "test-provider"
	env := testEnv(t)
	spy := newAllowlistSpy(t)
	coord := newTestCoordinator(t, env, providerID, config.ProviderConfig{ID: providerID})
	coord.permissions = spy
	coord.subAgentDrivers = toolwrap.NewRegistry()

	parent, err := env.sessions.Create(t.Context(), "parent")
	require.NoError(t, err)
	stubAgent := newMockAgent(providerID, 4096, func(_ context.Context, _ SessionAgentCall) (*fantasy.AgentResult, error) {
		return agentResultWithText("done"), nil
	})

	_, err = coord.runSubAgent(t.Context(), subAgentParams{
		Agent: stubAgent, SessionID: parent.ID, AgentMessageID: "msg-1", ToolCallID: "call-1",
		Prompt: "do something", SessionTitle: "child",
	})
	require.NoError(t, err)

	childID := env.sessions.CreateAgentToolSessionID("msg-1", "call-1")
	_, ok := coord.subAgentDrivers.Get(childID)
	require.True(t, ok, "the first delegation must register a driver")
	spy.mu.Lock()
	firstInheritCount := len(spy.inherits)
	spy.mu.Unlock()
	require.Positive(t, firstInheritCount, "the first delegation must inherit the allowlist")

	// Simulate the scope having fully closed (§6.2's release point,
	// ordinarily reached via recheckChild once the child's own work drains).
	coord.releaseDriverIfScopeClosed(childID)
	_, ok = coord.subAgentDrivers.Get(childID)
	require.False(t, ok, "the driver must be gone once the scope is released")

	// Resume the SAME child session through the FULL runSubAgent path.
	_, err = coord.runSubAgent(t.Context(), subAgentParams{
		Agent: stubAgent, SessionID: parent.ID, ResumeSessionID: childID,
		Prompt: "continue",
	})
	require.NoError(t, err)

	_, ok = coord.subAgentDrivers.Get(childID)
	require.True(t, ok, "resume must re-register a driver")
	spy.mu.Lock()
	defer spy.mu.Unlock()
	require.Greater(t, len(spy.inherits), firstInheritCount,
		"resume must re-inherit the allowlist BEFORE the child's turn can run again")
	last := spy.inherits[len(spy.inherits)-1]
	require.Equal(t, [2]string{parent.ID, childID}, last)
}

func TestRunSubAgentDepthChargesOneChildEdge(t *testing.T) {
	const providerID = "depth-provider"
	for _, tc := range []struct {
		depth int
		want  int
	}{{1, 0}, {2, 1}, {MaxAgentDepthForResume, MaxAgentDepthForResume - 1}} {
		t.Run(fmt.Sprintf("depth-%d", tc.depth), func(t *testing.T) {
			env := testEnv(t)
			coord := newTestCoordinator(t, env, providerID, config.ProviderConfig{ID: providerID})
			parent, err := env.sessions.Create(t.Context(), "depth parent")
			require.NoError(t, err)
			var childID string
			childAgent := newMockAgent(providerID, 128, func(_ context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
				childID = call.SessionID
				return agentResultWithText("done"), nil
			})
			spec, err := ParseBatchExternalSpecJSON([]byte(fmt.Sprintf(`{"max_agent_depth":%d,"items":[{"tool":"agent","input":{"prompt":"p"}}]}`, tc.depth)))
			require.NoError(t, err)
			var payload batchinst.ExternalDepthPayload
			require.NoError(t, json.Unmarshal(spec.Batch.Items[0].Task.Payload, &payload))
			ctx, err := WithAgentDepth(t.Context(), payload.AgentDepth)
			require.NoError(t, err)
			_, err = coord.runSubAgent(ctx, subAgentParams{Agent: childAgent, SessionID: parent.ID, AgentMessageID: "m", ToolCallID: "c", Prompt: "p", SessionTitle: "child"})
			require.NoError(t, err)
			store := env.sessions.(session.AgentDepthStore)
			got, err := store.ResolveAgentDepth(t.Context(), childID, 32)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
	t.Run("siblings keep independent budgets", func(t *testing.T) {
		env := testEnv(t)
		coord := newTestCoordinator(t, env, providerID, config.ProviderConfig{ID: providerID})
		parent, err := env.sessions.Create(t.Context(), "siblings parent")
		require.NoError(t, err)
		store := env.sessions.(session.AgentDepthStore)
		require.NoError(t, store.LowerAgentDepth(t.Context(), parent.ID, DefaultAgentDepth))
		for i, depth := range []int{1, 2} {
			beforeChildren, err := env.sessions.ListAll(t.Context())
			require.NoError(t, err)
			var childID string
			childAgent := newMockAgent(providerID, 128, func(_ context.Context, call SessionAgentCall) (*fantasy.AgentResult, error) {
				childID = call.SessionID
				return agentResultWithText("done"), nil
			})
			ctx, err := WithAgentDepth(t.Context(), depth)
			require.NoError(t, err)
			_, err = coord.runSubAgent(ctx, subAgentParams{Agent: childAgent, SessionID: parent.ID, AgentMessageID: "m", ToolCallID: fmt.Sprintf("c-%d", i), Prompt: "p", SessionTitle: "child"})
			require.NoError(t, err)
			remaining, err := store.ResolveAgentDepth(t.Context(), childID, 32)
			require.NoError(t, err)
			require.Equal(t, depth-1, remaining)
			parentRemaining, err := store.ResolveSavedAgentDepth(t.Context(), parent.ID)
			require.NoError(t, err)
			require.Equal(t, DefaultAgentDepth, parentRemaining, "a narrowed sibling cannot lower the parent's durable cap")
			afterChildren, err := env.sessions.ListAll(t.Context())
			require.NoError(t, err)
			require.Len(t, afterChildren, len(beforeChildren)+1, "each sibling delegation adds one child")
		}
	})
	t.Run("zero refuses before creating a child", func(t *testing.T) {
		env := testEnv(t)
		coord := newTestCoordinator(t, env, providerID, config.ProviderConfig{ID: providerID})
		parent, err := env.sessions.Create(t.Context(), "zero depth parent")
		require.NoError(t, err)
		childAgent := newMockAgent(providerID, 128, func(context.Context, SessionAgentCall) (*fantasy.AgentResult, error) {
			t.Fatal("agent ran despite exhausted depth")
			return nil, nil
		})
		ctx, err := WithAgentDepth(t.Context(), 0)
		require.NoError(t, err)
		before, err := env.sessions.ListAll(t.Context())
		require.NoError(t, err)
		response, err := coord.runSubAgent(ctx, subAgentParams{Agent: childAgent, SessionID: parent.ID, AgentMessageID: "m", ToolCallID: "c", Prompt: "p", SessionTitle: "child"})
		require.NoError(t, err)
		require.True(t, response.IsError)
		after, err := env.sessions.ListAll(t.Context())
		require.NoError(t, err)
		require.Len(t, after, len(before), "depth zero must not create a child session")
	})
}
