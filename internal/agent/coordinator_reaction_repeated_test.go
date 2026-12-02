package agent

import (
	"context"
	"encoding/json"
	"testing"

	"charm.land/fantasy"
	"github.com/stretchr/testify/require"
)

func TestReactionChain_RepeatedAsyncCommandAcceptance(t *testing.T) {
	ctx := context.Background()
	f := newAttemptFixture(t, "reaction-chain-repeat-accept", attemptFixtureOpts{noIdle: true, noDriver: true})
	ts := &turnStream{a: &sessionAgent{coord: f.coord}, call: SessionAgentCall{SessionID: f.sessID}}
	const command = `cd /x && git log --oneline -1 >/dev/null; echo q`
	launch := func(id, cmd string) *drainAttempt {
		f.seedDebt(ctx, id, true)
		// A batch started result names its launched root and carries no
		// ClientMetadata: the call id IS the chain identity.
		result := batchStartedToolResult(id)
		call := fantasy.ToolCallContent{ToolCallID: id, ToolName: "bash", Input: `{"command":` + reactionJSON(cmd) + `}`}
		ts.att = &drainAttempt{SessionID: f.sessID, Outcome: drainAttempted}
		ts.recordChainEvidence(fantasy.StepResult{Response: fantasy.Response{Content: fantasy.ResponseContent{call, result}}})
		return ts.att
	}
	first := launch("accept1", command)
	require.True(t, first.ChainProgress)
	require.Empty(t, first.ChainIdleClaims)
	require.Empty(t, first.ChainBatchRoots)
	f.coord.arb.ChainLink(f.sessID, first.ChainProgress, first.ChainIdleClaims, first.ChainBatchRoots, first.BatchDebtCallIDs, first.BatchSnapshot)
	require.Zero(t, f.chainCount())
	previous := "accept1"
	for _, id := range []string{"accept2", "accept3", "accept4"} {
		att := launch(id, command)
		require.False(t, att.ChainProgress)
		current := id
		require.Equal(t, []string{id}, att.ChainBatchRoots)
		// The leg acted on the PREVIOUS launch's completion: the batch
		// twin of the legacy claim snapshot.
		att.BatchDebtCallIDs = []string{previous}
		f.coord.arb.ChainLink(f.sessID, att.ChainProgress, att.ChainIdleClaims, att.ChainBatchRoots, att.BatchDebtCallIDs, att.BatchSnapshot)
		a3MarkRowsReacted(t, ctx, f.env.conn, f.sessID, previous)
		previous = current
	}
	require.Equal(t, drainDeferred, f.coord.drainPermitted(ctx, f.sessID, false).Kind)
	require.Equal(t, reactionChainReason, f.coord.drainPermitted(ctx, f.sessID, false).Reason)
}

func TestReactionChain_CommandIdentityAndProgressReset(t *testing.T) {
	f := newAttemptFixture(t, "reaction-chain-command-identity", attemptFixtureOpts{noIdle: true, noDriver: true})
	ts := &turnStream{a: &sessionAgent{coord: f.coord}, call: SessionAgentCall{SessionID: f.sessID}}
	step := func(id, name, input string) {
		call := fantasy.ToolCallContent{ToolCallID: id, ToolName: name, Input: input}
		result := fantasy.ToolResultContent{ToolCallID: id, ClientMetadata: `{"async":true,"claim_id":"claim-` + id + `"}`}
		ts.att = &drainAttempt{}
		ts.recordChainEvidence(fantasy.StepResult{Response: fantasy.Response{Content: fantasy.ResponseContent{call, result}}})
	}
	step("go-build", "run_command", `{"program":"go","args":["build"]}`)
	require.True(t, ts.att.ChainProgress)
	require.Empty(t, ts.att.ChainIdleClaims)
	step("go-test", "run_command", `{"program":"go","args":["test"]}`)
	require.True(t, ts.att.ChainProgress)
	require.Empty(t, ts.att.ChainIdleClaims)
	command := `{"command":"cd /x && git log --oneline -1 >/dev/null; echo q"}`
	step("repeat1", "bash", command)
	require.True(t, ts.att.ChainProgress)
	require.Empty(t, ts.att.ChainIdleClaims)
	step("repeat2", "bash", command)
	require.False(t, ts.att.ChainProgress)
	require.Len(t, ts.att.ChainIdleClaims, 1)
	for _, tool := range []string{"edit", "write", "view"} {
		step("real-"+tool, tool, `{}`)
		require.True(t, ts.att.ChainProgress)
	}
	step("after-real", "bash", command)
	require.True(t, ts.att.ChainProgress, "real action clears launch identity")
	f.coord.arb.ResetChain(f.sessID)
	step("after-human-reset", "bash", command)
	require.True(t, ts.att.ChainProgress, "explicit reset clears launch identity")
}

func reactionJSON(value string) string {
	b, _ := json.Marshal(value)
	return string(b)
}
