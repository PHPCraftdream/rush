package agent

// R5-3 (P0 security review) regression test: RebuildSessionAgentCall used
// to construct the rebuilt CallOptions with ONLY FolderScope set, silently
// dropping DisableSubAgents, ModelRole, TimeoutOptionsSet,
// TimeoutExtendsOnProgress and TimeoutHardCap on every durable restart.
// Most seriously, a call originally declared single-agent (--agents
// single) could silently regain its delegation tools (agent,
// agentic_fetch) after a restart. This file proves the fix reconstructs
// ALL of them together and that each one actually takes effect downstream
// — not just that the struct fields got copied.

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/PHPCraftdream/rush/internal/agent/runtime/modelkit"
	"github.com/PHPCraftdream/rush/internal/agent/safety/permission"
	"github.com/PHPCraftdream/rush/internal/config"
	session "github.com/PHPCraftdream/rush/internal/session/service"
)

// TestRebuildSessionAgentCall_RestoresFullCallOptions is the R5-3 required
// regression: round-trip a call combining a FolderScope, DisableSubAgents,
// an explicit all-zero timeout policy (TimeoutOptionsSet=true with zero
// durations — deliberately zero, not "unset", per CallOptions.
// TimeoutOptionsSet's doc comment) and a non-default ModelRole through
// ToSessionAgentCallData -> JSON -> RebuildSessionAgentCall, then prove
// each field survives AND takes effect downstream: the pinned toolset (for
// DisableSubAgents), workerSubAgentActiveForCall (for ModelRole), and the
// stream watchdog policy resolver (for the timeout fields).
func TestRebuildSessionAgentCall_RestoresFullCallOptions(t *testing.T) {
	env := testEnv(t)
	coord := newToolPinningCoordinator(t, env, true) // worker configured

	// t.TempDir() is not guaranteed to already be canonical on every CI
	// runner image (macOS's /var -> /private/var; a redirected Windows
	// temp drive). RebuildSessionAgentCall canonicalizes the durable spec
	// through the REAL disk (tools.CanonicalizeFolderScopeSpec) while the
	// assertion below checks a path built from workDir itself -- a raw
	// t.TempDir() would put the compiled scope root and the checked path
	// in different namespaces. Same class already fixed in 73878311 /
	// b253bb70.
	workDir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	scopeSpec := &permission.FolderScopeSpec{
		WorkingDir: workDir,
		Entries: []permission.FolderScopeEntry{
			{Dir: "scoped", Ops: []permission.FileOp{permission.FileOpRead}},
		},
	}

	originalCall := SessionAgentCall{
		SessionID:       newRebuildFixtureSession(t, coord, "r5-3-full-calloptions-probe"),
		Prompt:          "hello",
		FolderScopeSpec: scopeSpec,
		CallOptions: &CallOptions{
			MaxAgentDepth:    1,
			AgentDepthSet:    true,
			DisableSubAgents: true,
			ModelRole:        config.SelectedModelTypeFast,
			// Deliberate all-zero timeout policy: TimeoutOptionsSet=true
			// with both guarded fields at their zero value.
			TimeoutOptionsSet:        true,
			TimeoutExtendsOnProgress: false,
			TimeoutHardCap:           0,
		},
	}

	// Real JSON round trip through the durable-queue boundary, not just an
	// in-memory struct copy.
	callData := ToSessionAgentCallData(originalCall)
	raw, err := json.Marshal(callData)
	require.NoError(t, err)
	var decoded session.SessionAgentCallData
	require.NoError(t, json.Unmarshal(raw, &decoded))

	require.NotNil(t, decoded.CallOptionsSpec, "CallOptionsSpec must survive the JSON boundary")
	assert.Equal(t, 1, decoded.CallOptionsSpec.MaxAgentDepth)
	assert.True(t, decoded.CallOptionsSpec.AgentDepthSet)
	assert.True(t, decoded.CallOptionsSpec.DisableSubAgents)
	assert.Equal(t, "fast", decoded.CallOptionsSpec.ModelRole)
	assert.True(t, decoded.CallOptionsSpec.TimeoutOptionsSet)
	assert.False(t, decoded.CallOptionsSpec.TimeoutExtendsOnProgress)
	assert.Zero(t, decoded.CallOptionsSpec.TimeoutHardCap)

	rebuilt, err := coord.RebuildSessionAgentCall(t.Context(), "", decoded)
	require.NoError(t, err)
	require.NotNil(t, rebuilt.CallOptions,
		"a rebuilt call whose row carries CallOptionsSpec/FolderScopeSpec must carry CallOptions")

	// (1) DisableSubAgents survived on the struct.
	assert.True(t, rebuilt.CallOptions.DisableSubAgents)
	// (2) ModelRole survived on the struct.
	assert.Equal(t, config.SelectedModelTypeFast, rebuilt.CallOptions.ModelRole)
	// (3) TimeoutOptionsSet/TimeoutExtendsOnProgress/TimeoutHardCap
	// survived on the struct.
	assert.True(t, rebuilt.CallOptions.TimeoutOptionsSet)
	assert.False(t, rebuilt.CallOptions.TimeoutExtendsOnProgress)
	assert.Zero(t, rebuilt.CallOptions.TimeoutHardCap)
	// (4) The folder scope still compiled (T12 must not regress).
	assert.Equal(t, 1, rebuilt.CallOptions.MaxAgentDepth)
	assert.True(t, rebuilt.CallOptions.AgentDepthSet)
	require.NotNil(t, rebuilt.CallOptions.FolderScope)
	inside := filepath.Join(workDir, "scoped", "f.txt")
	require.NoError(t, rebuilt.CallOptions.FolderScope.Check(inside, permission.FileOpRead))

	// --- Downstream effect #1: the pinned TOOLSET must actually lose the
	// delegation tools, exactly like RunSessionAgentCall's tool-rebind
	// block does for a rebuilt call.
	ctx := WithCallOptions(t.Context(), rebuilt.CallOptions)
	cfg := coord.cfg.Config()
	pinnedTools, pinErr := coord.pinCallTools(ctx, cfg)
	require.NoError(t, pinErr, "pinCallTools must succeed for this rebuilt call")
	require.NotNil(t, pinnedTools, "pinCallTools must succeed for this rebuilt call")
	var names []string
	for _, tl := range pinnedTools {
		names = append(names, tl.Info().Name)
	}
	assert.NotContains(t, names, modelkit.AgentToolName,
		"DisableSubAgents must survive the rebuild and strip the agent tool from the pinned toolset")
	assert.NotContains(t, names, "agentic_fetch",
		"DisableSubAgents must survive the rebuild and strip agentic_fetch from the pinned toolset")

	// --- Downstream effect #2: ModelRole must survive and decide
	// sub-agent role selection (workerSubAgentActiveForCall): "fast" must
	// NOT trigger the smart-preferred-Worker-slot behavior, even with a
	// Worker model configured.
	assert.False(t, coord.workerSubAgentActiveForCall(ctx, cfg),
		"a rebuilt call's non-default ModelRole (fast) must survive and be read back, not silently reset to unset/smart")

	// --- Downstream effect #3: the watchdog must read the DELIBERATE
	// all-zero timeout policy. The shared timeout fields no longer exist,
	// so there is nothing to inherit: the resolver must return
	// exactly the rebuilt call's false/zero policy through the explicit
	// TimeoutOptionsSet gate.
	sa := testSessionAgent(env, nil, nil, "test prompt").(*sessionAgent)
	extends, hardCap := sa.watchdogTimeoutPolicyForCall(rebuilt.CallOptions)
	assert.False(t, extends,
		"the rebuilt call's deliberate all-zero timeout policy must survive the rebuild")
	assert.Zero(t, hardCap,
		"the rebuilt call's deliberate all-zero timeout policy must survive the rebuild")
}

// TestRebuildSessionAgentCall_NonzeroTimeoutPolicyRoundTrip pins the other
// side of the resolver gate: a call that carries an explicit NON-zero
// timeout policy (extends-on-progress + a real hard cap) must survive the
// JSON boundary and the rebuild, and the resolver must return those exact
// values — the nonzero path must not be collapsed into the all-zero case.
func TestRebuildSessionAgentCall_NonzeroTimeoutPolicyRoundTrip(t *testing.T) {
	env := testEnv(t)
	coord := newToolPinningCoordinator(t, env, false)

	originalCall := SessionAgentCall{
		SessionID: newRebuildFixtureSession(t, coord, "r5-3-nonzero-timeout-probe"),
		Prompt:    "hello",
		CallOptions: &CallOptions{
			TimeoutOptionsSet:        true,
			TimeoutExtendsOnProgress: true,
			TimeoutHardCap:           20 * time.Minute,
		},
	}

	callData := ToSessionAgentCallData(originalCall)
	raw, err := json.Marshal(callData)
	require.NoError(t, err)
	var decoded session.SessionAgentCallData
	require.NoError(t, json.Unmarshal(raw, &decoded))

	require.NotNil(t, decoded.CallOptionsSpec)
	assert.True(t, decoded.CallOptionsSpec.TimeoutOptionsSet)
	assert.True(t, decoded.CallOptionsSpec.TimeoutExtendsOnProgress)
	assert.Equal(t, 20*time.Minute, decoded.CallOptionsSpec.TimeoutHardCap)

	rebuilt, err := coord.RebuildSessionAgentCall(t.Context(), "", decoded)
	require.NoError(t, err)
	require.NotNil(t, rebuilt.CallOptions)
	assert.True(t, rebuilt.CallOptions.TimeoutOptionsSet)
	assert.True(t, rebuilt.CallOptions.TimeoutExtendsOnProgress)
	assert.Equal(t, 20*time.Minute, rebuilt.CallOptions.TimeoutHardCap)

	sa := testSessionAgent(env, nil, nil, "test prompt").(*sessionAgent)
	extends, hardCap := sa.watchdogTimeoutPolicyForCall(rebuilt.CallOptions)
	assert.True(t, extends, "the rebuilt call's explicit extends flag must drive the resolver")
	assert.Equal(t, 20*time.Minute, hardCap, "the rebuilt call's explicit hard cap must drive the resolver")
}

// TestRebuildSessionAgentCall_CallOptionsSpecAloneWithoutFolderScope pins
// the other half of the R5-3 fix: a call with DisableSubAgents/ModelRole/
// timeout policy but NO folder scope must still get rebuiltCallOptions
// populated (the old code only ever allocated rebuiltCallOptions when
// FolderScopeSpec was non-nil), and RunSessionAgentCall's tool-rebind gate
// must trigger for it too (proven here via the same condition
// RunSessionAgentCall checks, since exercising RunSessionAgentCall itself
// requires a live provider).
func TestRebuildSessionAgentCall_CallOptionsSpecAloneWithoutFolderScope(t *testing.T) {
	env := testEnv(t)
	coord := newToolPinningCoordinator(t, env, false)

	originalCall := SessionAgentCall{
		SessionID: newRebuildFixtureSession(t, coord, "r5-3-calloptions-only-probe"),
		Prompt:    "hello",
		CallOptions: &CallOptions{
			DisableSubAgents: true,
		},
	}

	callData := ToSessionAgentCallData(originalCall)
	raw, err := json.Marshal(callData)
	require.NoError(t, err)
	var decoded session.SessionAgentCallData
	require.NoError(t, json.Unmarshal(raw, &decoded))
	require.Nil(t, decoded.FolderScopeSpec, "this call must not carry a folder scope")
	require.NotNil(t, decoded.CallOptionsSpec)

	rebuilt, err := coord.RebuildSessionAgentCall(t.Context(), "", decoded)
	require.NoError(t, err)
	require.NotNil(t, rebuilt.CallOptions,
		"a rebuilt call whose row carries ONLY a CallOptionsSpec (no folder scope) must still carry CallOptions")
	assert.True(t, rebuilt.CallOptions.DisableSubAgents)
	assert.Nil(t, rebuilt.CallOptions.FolderScope, "no folder scope was declared, so none must be compiled")

	// The RunSessionAgentCall tool-rebind gate (coordinator_interrupt.go)
	// must trigger for this call even without a FolderScope: DisableSubAgents
	// alone must be enough to attach CallOptions to the turn's context and
	// rebuild the pinned toolset, or the fix regresses back to "silently
	// falls back to the shared unscoped toolset."
	triggersRebind := rebuilt.CallOptions.FolderScope != nil || rebuilt.CallOptions.DisableSubAgents || rebuilt.CallOptions.ModelRole != ""
	require.True(t, triggersRebind,
		"RunSessionAgentCall's tool-rebind gate must trigger for a DisableSubAgents-only rebuilt call")

	ctx := WithCallOptions(t.Context(), rebuilt.CallOptions)
	cfg := coord.cfg.Config()
	pinnedTools, pinErr := coord.pinCallTools(ctx, cfg)
	require.NoError(t, pinErr)
	require.NotNil(t, pinnedTools)
	var names []string
	for _, tl := range pinnedTools {
		names = append(names, tl.Info().Name)
	}
	assert.NotContains(t, names, modelkit.AgentToolName)
	assert.NotContains(t, names, "agentic_fetch")
}
