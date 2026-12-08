package agent

// ROUND4 FINAL task #1462 — timeout-regression net for the call-credential
// stamping launch path (batch_credentials_marker.go stampBatchCallCredentials).
//
// Production entry points exercised:
//   - stampBatchCallCredentials directly (unit tests): the Round 3 fix copies
//     the WHOLE TaskSpec (task := *spec.Task) and replaces only Payload, so
//     Timeout — and any future TaskSpec field — must survive stamping.
//   - installedBatchModelControl.Run (batch_model_control.go) over the REAL
//     install (InstallBatchRuntime, real jobbatch engine, real
//     batchRunnerAdapter.submitBatch stamping + escrow registration) for the
//     end-to-end batch_run "agent"-item path: the model-visible timeout
//     (batch_model_tools.go modelBatchSpecAt → TaskSpec.Timeout) must reach
//     the executor's launch untouched, with the marker set and the secret
//     escrowed (never serialized into the payload).
//
// The single mutation each test catches is stated at the test site. The
// headline regression this file pins: a stamping implementation that rebuilt
// the TaskSpec from scratch (dropping Timeout) is caught by the reflect-based
// field loop (unit) and by the executor-observed launch Timeout (e2e).

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/toolwrap"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchadapter"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchcore/modelcontrol"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchexec/batchdispatch"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchinst/installwire"
	"github.com/PHPCraftdream/rush/internal/agent/safety/permission"
	"github.com/PHPCraftdream/rush/internal/session/jobbatch"
	"github.com/stretchr/testify/require"
)

// markerCaptureSpec is the batch_run raw spec under test: ONE agent
// item with an explicit timeout.
func markerCaptureSpec() modelcontrol.Spec {
	return modelcontrol.Spec{
		Mode: "parallel",
		Items: []modelcontrol.Item{{
			Tool:    "agent",
			Input:   json.RawMessage(`{"prompt":"work"}`),
			Timeout: "90s",
		}},
	}
}

func markerCaptureInvocation(env *markerModelControlEnv) BatchInvocation {
	return BatchInvocation{
		SessionID: env.sessionID, MessageID: "message", RegistryID: env.registryID,
		Origin: "coordinator", CallID: "call-mc",
		WaiterRank: batchGroupRankOf(batchGroupAgentDriver),
		Delivery:   batchDeliveryChoice{Mode: batchDeliveryDetached},
		Policy: batchLeafPolicyContext{
			RegistryID: env.registryID, RestrictedToolset: env.fingerprint,
			MessageID: "message",
		},
	}
}

// markerCaptureWaitRelease waits for the real runner to dispose of the root
// and for the adapter to remove the single agent leaf's escrow entry. A
// duplicate registration is rejected even after Consume; successful reuse
// proves removal without consuming a credential. Roll back the probe at once.
func markerCaptureWaitRelease(t *testing.T, runner *batchRunnerAdapter, root jobbatch.ID, key batchCredentialKey) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.Eventually(t, func() bool {
		_, err := runner.View(ctx, root)
		return errors.Is(err, jobbatch.ErrReleased)
	}, 5*time.Second, 2*time.Millisecond, "runner never released root %q", root)
	require.Eventually(t, func() bool {
		rollback, err := runner.credentials.RegisterBatch([]batchadapter.CredentialRegistration{{Key: key.adapterKey(), Root: string(root)}})
		if err != nil {
			return false
		}
		rollback()
		return true
	}, 5*time.Second, 2*time.Millisecond, "escrow entry for root %q was never released", root)
}

// markerCaptureExecutor is the executor seam of the e2e fixture: the REAL
// engine, admission, commit hook and runner-adapter stamping/escrow all run;
// only the agent driver is replaced by a capture-and-park stand-in so the
// launch (Task.Timeout, payload marker) and the escrow entry are observed
// deterministically, before any consumer can race the escrow.
type markerCaptureExecutor struct {
	release  chan struct{}
	captured chan struct{}
	wg       sync.WaitGroup

	mu       sync.Mutex
	launches []jobbatch.Launch
}

func newMarkerCaptureExecutor() *markerCaptureExecutor {
	return &markerCaptureExecutor{release: make(chan struct{}), captured: make(chan struct{}, 1)}
}

func (e *markerCaptureExecutor) Start(_ context.Context, launch jobbatch.Launch, report func(jobbatch.Result)) (jobbatch.Execution, error) {
	captured := launch
	captured.Task.Payload = append(json.RawMessage(nil), launch.Task.Payload...)
	e.mu.Lock()
	e.launches = append(e.launches, captured)
	e.mu.Unlock()
	select {
	case e.captured <- struct{}{}:
	default:
	}
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		<-e.release
		report(jobbatch.Result{State: jobbatch.StateCompleted, Details: batchdispatch.Envelope(fantasy.NewTextResponse("done"))})
	}()
	return markerCaptureExecution{}, nil
}

func (e *markerCaptureExecutor) snapshotLaunches() []jobbatch.Launch {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]jobbatch.Launch(nil), e.launches...)
}

func (e *markerCaptureExecutor) letGo() {
	select {
	case <-e.release:
	default:
		close(e.release)
	}
}

func (e *markerCaptureExecutor) waitCaptured(t *testing.T) {
	t.Helper()
	select {
	case <-e.captured:
	case <-time.After(5 * time.Second):
		t.Fatal("the executor never captured the agent launch")
	}
}

type markerCaptureExecution struct{}

func (markerCaptureExecution) Stop(context.Context) error { return nil }

// markerModelControlEnv is one real install whose pinned "agent" leaf is the
// escrow-wrapped escrowTestTool, driven through the REAL
// installedBatchModelControl.Run. The executor parks each launch so the test
// observes the stamped spec and the escrow entry without racing settlement.
type markerModelControlEnv struct {
	t           *testing.T
	install     *BatchInstall
	control     BatchModelControl
	executor    *markerCaptureExecutor
	registries  *BatchLeafRegistryStore
	registryID  string
	fingerprint string
	sessionID   string
}

const markerModelRegistryID = "marker-model-reg"

func newMarkerModelControlEnv(t *testing.T) *markerModelControlEnv {
	t.Helper()
	store, conn, _ := newTestBatchStore(t)
	tool := &escrowTestTool{started: make(chan context.Context, 1), release: make(chan struct{})}
	tools := []fantasy.AgentTool{tool}
	fingerprint := installwire.ToolsetFingerprint(tools)
	executor := newMarkerCaptureExecutor()
	deps := installTestDeps(t, store, conn, "unused")
	deps.Executor = executor
	registries := deps.Registries
	require.NoError(t, registries.Register(markerModelRegistryID, toolwrap.NewPolicyToolBuild(tools).Leaves))
	pinTestConstruction(t, deps.DiskBindings, markerModelRegistryID)
	install, err := InstallBatchRuntime(context.Background(), deps)
	require.NoError(t, err)
	// LIFO teardown: (1) registered first → runs SECOND: runner close + join
	// of every executor goroutine; (2) registered last → runs FIRST: unblock
	// the parked execution so Close never waits behind a parked launch. Both
	// run BEFORE the DB release registered by newTestBatchStore.
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, install.Runner.Close(closeCtx))
		executor.wg.Wait()
	})
	t.Cleanup(executor.letGo)
	t.Cleanup(func() {
		select {
		case <-tool.release:
		default:
			close(tool.release)
		}
	})
	// The REAL installed control over the real runner/delivery/root-lease
	// seams. Sessions permits the test's Add authorization read; Run-only
	// marker cases do not otherwise need it.
	control := NewInstalledBatchModelControl(
		install.RunnerHandle, install.Delivery, store, nil, batchTestSessions("session"),
		install.Runtime.cfg.Host, install.Runtime.cfg.RunnerID,
		install.Runtime.cfg.Profile, nil, install.RootLeases,
	)
	return &markerModelControlEnv{
		t: t, install: install, control: control, executor: executor,
		registries: registries, registryID: markerModelRegistryID,
		fingerprint: fingerprint, sessionID: "session",
	}
}

func TestStampBatchCallCredentialsDirectSpecGolden(t *testing.T) {
	depth := 0
	payload, err := json.Marshal(batchLeafPayload{
		Tool: "agent", ToolCallID: "call-1", SessionID: "sess-1", RegistryID: "reg-1",
		Input: json.RawMessage(`{"a":1}`),
		Policy: &batchLeafPolicyContext{
			RegistryID: "reg-1", MessageID: "msg-1",
			RunAllowlist: &permission.RunAllowlistSpec{Restrict: true}, RestrictedToolset: "toolset-1",
		},
		AgentDepth: &depth,
	})
	require.NoError(t, err)
	spec := jobbatch.Spec{Task: &jobbatch.TaskSpec{Kind: batchdispatch.KindAgent, Payload: payload}}
	stamped, err := stampBatchCallCredentials(
		withCallCredentials(context.Background(), escrowTestCreds("topsecret")), spec)
	require.NoError(t, err)
	raw, err := json.Marshal(stamped)
	require.NoError(t, err)
	const want = `{"task":{"kind":"agent","payload":{"tool":"agent","tool_call_id":"call-1","session_id":"sess-1","input":{"a":1},"registry_id":"reg-1","policy":{"registry_id":"reg-1","message_id":"msg-1","run_allowlist":{"Restrict":true,"AllowTools":null,"AllowBash":null},"restricted_toolset":"toolset-1"},"call_credentials":true,"agent_depth":0}}}`
	require.Equal(t, want, string(raw))
	// Operator: fill from this exact literal preimage with independent hashlib;
	// no generator and no test-side hash computation.
	require.Equal(t, "51e67348cdef4df9fa685fb2a1afd73cd45287082c3500bf3263c1aa87005d37", batchInvocationHash(stamped))
}

func TestStampBatchCallCredentialsRecursiveSpecGolden(t *testing.T) {
	policy := &batchLeafPolicyContext{
		RegistryID: "nested-registry", MessageID: "nested-message",
		RunAllowlist: &permission.RunAllowlistSpec{Restrict: true}, RestrictedToolset: "nested-toolset",
	}
	agentPayload, err := json.Marshal(batchLeafPayload{
		Tool: "agent", ToolCallID: "nested-agent-call", SessionID: "nested-session", RegistryID: "nested-registry",
		Input: json.RawMessage(`{"a":1}`), Policy: policy,
	})
	require.NoError(t, err)
	genericPayload, err := json.Marshal(batchLeafPayload{
		Tool: "view", ToolCallID: "nested-view-call", SessionID: "nested-session", RegistryID: "nested-registry",
		Input: json.RawMessage(`{"path":"x"}`), Policy: policy,
	})
	require.NoError(t, err)
	spec := jobbatch.Spec{Batch: &jobbatch.BatchSpec{
		Mode: jobbatch.ModeSequential, OnFail: jobbatch.OnFailContinue, Notify: jobbatch.NotifyEach,
		MaxParallel: 3,
		Items: []jobbatch.Spec{
			{Task: &jobbatch.TaskSpec{Kind: batchdispatch.KindAgent, Payload: agentPayload, Timeout: 90 * time.Second}},
			{Task: &jobbatch.TaskSpec{Kind: batchdispatch.KindGeneric, Payload: genericPayload, Timeout: 5 * time.Second}},
		},
	}}
	stamped, err := stampBatchCallCredentials(
		withCallCredentials(context.Background(), escrowTestCreds("topsecret")), spec)
	require.NoError(t, err)
	raw, err := json.Marshal(stamped)
	require.NoError(t, err)
	const want = `{"batch":{"mode":"sequential","on_fail":"continue","notify":"each","max_parallel":3,"items":[{"task":{"kind":"agent","payload":{"tool":"agent","tool_call_id":"nested-agent-call","session_id":"nested-session","input":{"a":1},"registry_id":"nested-registry","policy":{"registry_id":"nested-registry","message_id":"nested-message","run_allowlist":{"Restrict":true,"AllowTools":null,"AllowBash":null},"restricted_toolset":"nested-toolset"},"call_credentials":true},"timeout":90000000000}},{"task":{"kind":"generic","payload":{"tool":"view","tool_call_id":"nested-view-call","session_id":"nested-session","input":{"path":"x"},"registry_id":"nested-registry","policy":{"registry_id":"nested-registry","message_id":"nested-message","run_allowlist":{"Restrict":true,"AllowTools":null,"AllowBash":null},"restricted_toolset":"nested-toolset"}},"timeout":5000000000}}]}}`
	require.Equal(t, want, string(raw))
	// Operator: fill from this exact literal preimage with independent hashlib;
	// no generator and no test-side hash computation.
	require.Equal(t, "4689e0a7ca628f3b0e9b82bab3793d543818c84b5006cf03402ca85e4c83ea1b", batchInvocationHash(stamped))
}

// fix at the unit level: stamping copies the WHOLE TaskSpec and replaces ONLY
// Payload. The reflect comparison of the whole jobbatch.TaskSpec makes any FUTURE
// field (not just Timeout) automatically covered.
//
// Mutation caught: a stamping path that rebuilds TaskSpec{Kind, Payload}
// from scratch — silently dropping Timeout (the Round 3 regression) or any
// other non-Payload field — fails the whole-struct comparison.
func TestStampBatchCallCredentialsPreservesEveryTaskSpecField(t *testing.T) {
	payload, err := json.Marshal(batchLeafPayload{
		Tool: "agent", ToolCallID: "call-stamp", SessionID: "session", RegistryID: "registry",
		Input: json.RawMessage(`{"prompt":"work"}`),
	})
	require.NoError(t, err)
	spec := jobbatch.Spec{Task: &jobbatch.TaskSpec{
		Kind: batchdispatch.KindAgent, Group: "some-group", Payload: payload, Timeout: 90 * time.Second,
	}}
	stamped, err := stampBatchCallCredentials(
		withCallCredentials(context.Background(), escrowTestCreds("topsecret")), spec)
	require.NoError(t, err)
	require.NotNil(t, stamped.Task)
	original := *spec.Task
	stampedTask := *stamped.Task
	// Whole-struct comparison covers exported and unexported fields alike
	// (reflect.Value.Interface panics on unexported ones).
	stampedTask.Payload = original.Payload
	require.True(t, reflect.DeepEqual(original, stampedTask),
		"every TaskSpec field except Payload must survive credential stamping: %+v vs %+v", original, stampedTask)
	var marked batchLeafPayload
	require.NoError(t, json.Unmarshal(stamped.Task.Payload, &marked))
	require.True(t, marked.CallCredentials, "the stamped payload carries the call-credentials marker")
	require.NotContains(t, string(stamped.Task.Payload), "topsecret", "no secret may be serialized into the payload")
}

// TestStampBatchCallCredentialsPreservesBatchSpec pins the nested-batch
// stamping path: batch-level Mode/OnFail/Notify/MaxParallel survive, the
// item slice is copied (the original batch is never aliased), item Timeouts
// survive, and markers are set ONLY on agent leaves.
//
// Mutation caught: a batch stamping path that rebuilt the BatchSpec header
// (dropping OnFail/Notify/MaxParallel) or that stamped generic (non-agent)
// leaves as credential-carrying.
func TestStampBatchCallCredentialsPreservesBatchSpec(t *testing.T) {
	agentPayload, err := json.Marshal(batchLeafPayload{
		Tool: "agent", ToolCallID: "call-nested-agent", SessionID: "session", RegistryID: "registry",
		Input: json.RawMessage(`{"prompt":"work"}`),
	})
	require.NoError(t, err)
	genericPayload, err := json.Marshal(batchLeafPayload{
		Tool: "view", ToolCallID: "call-nested-view", SessionID: "session", RegistryID: "registry",
		Input: json.RawMessage(`{"path":"x"}`),
	})
	require.NoError(t, err)
	spec := jobbatch.Spec{Batch: &jobbatch.BatchSpec{
		Mode: jobbatch.ModeSequential, OnFail: jobbatch.OnFailContinue, Notify: jobbatch.NotifyEach,
		MaxParallel: 3,
		Items: []jobbatch.Spec{
			{Task: &jobbatch.TaskSpec{Kind: batchdispatch.KindAgent, Payload: agentPayload, Timeout: 90 * time.Second}},
			{Task: &jobbatch.TaskSpec{Kind: batchdispatch.KindGeneric, Payload: genericPayload, Timeout: 5 * time.Second}},
		},
	}}
	stamped, err := stampBatchCallCredentials(
		withCallCredentials(context.Background(), escrowTestCreds("topsecret")), spec)
	require.NoError(t, err)
	require.NotNil(t, stamped.Batch)
	original := *spec.Batch
	stampedBatch := *stamped.Batch
	// Whole-struct comparison, Items excluded (exactly how the TaskSpec test
	// above excludes Payload): covers exported AND unexported fields alike,
	// so a future unexported BatchSpec field can never panic the reflect
	// field loop nor silently escape coverage.
	stampedBatch.Items = original.Items
	require.True(t, reflect.DeepEqual(original, stampedBatch),
		"every BatchSpec field except Items must survive credential stamping: %+v vs %+v", original, stampedBatch)
	require.Len(t, stamped.Batch.Items, 2)
	var agentLeaf batchLeafPayload
	require.NoError(t, json.Unmarshal(stamped.Batch.Items[0].Task.Payload, &agentLeaf))
	require.True(t, agentLeaf.CallCredentials, "the agent leaf is marked")
	require.Equal(t, 90*time.Second, stamped.Batch.Items[0].Task.Timeout, "agent item timeout survives")
	var genericLeaf batchLeafPayload
	require.NoError(t, json.Unmarshal(stamped.Batch.Items[1].Task.Payload, &genericLeaf))
	require.False(t, genericLeaf.CallCredentials, "the generic leaf stays unmarked")
	require.NotContains(t, string(stamped.Batch.Items[1].Task.Payload), "call_credentials")
	require.Equal(t, 5*time.Second, stamped.Batch.Items[1].Task.Timeout, "generic item timeout survives")
}

// TestStampBatchCallCredentialsRequiresCredentialsForMarkedPayload pins the
// fail-closed half of the marker: a payload pre-marked call_credentials:true
// cannot be submitted WITHOUT launch credentials, and an unmarked payload
// stays byte-unmarked when no credentials are present.
//
// Mutation caught: a stamping path that marked payloads unconditionally (or
// dropped the require-credentials guard) would let an uncredentialed host
// context smuggle the marker into the durable payload.
func TestStampBatchCallCredentialsRequiresCredentialsForMarkedPayload(t *testing.T) {
	marked, err := json.Marshal(batchLeafPayload{
		Tool: "agent", ToolCallID: "call-marked", SessionID: "session", RegistryID: "registry",
		CallCredentials: true, Input: json.RawMessage(`{"prompt":"work"}`),
	})
	require.NoError(t, err)
	_, err = stampBatchCallCredentials(context.Background(), jobbatch.Spec{
		Task: &jobbatch.TaskSpec{Kind: batchdispatch.KindAgent, Payload: marked, Timeout: 90 * time.Second},
	})
	require.ErrorIs(t, err, batchadapter.ErrCallCredentialsRequired)
	unmarked, err := json.Marshal(batchLeafPayload{
		Tool: "agent", ToolCallID: "call-unmarked", SessionID: "session", RegistryID: "registry",
		Input: json.RawMessage(`{"prompt":"work"}`),
	})
	require.NoError(t, err)
	stamped, err := stampBatchCallCredentials(context.Background(), jobbatch.Spec{
		Task: &jobbatch.TaskSpec{Kind: batchdispatch.KindAgent, Payload: unmarked, Timeout: 90 * time.Second},
	})
	require.NoError(t, err)
	require.NotContains(t, string(stamped.Task.Payload), "call_credentials", "an unmarked payload stays unmarked without credentials")
	require.Equal(t, 90*time.Second, stamped.Task.Timeout)
}

// TestModelControlRunAgentLeafTimeoutReachesExecutor is the end-to-end
// timeout net: the REAL installedBatchModelControl.Run over the REAL install
// builds the batch_run spec (batch_model_tools.go modelBatchSpecAt: the
// model-visible timeout string becomes TaskSpec.Timeout), admission and the
// real engine accept it, and batchRunnerAdapter.submitBatch stamps the
// marker — the executor's launch must still carry the requested Timeout.
//
// First behavioral assertion: the captured launch's Task.Timeout.
//
// Mutation caught: a stamping path that rebuilt the TaskSpec and dropped
// Timeout would reach the executor with a zero Timeout even though the model
// requested 90s (the exact production defect the Round 3 fix removed).
func TestModelControlRunAgentLeafTimeoutReachesExecutor(t *testing.T) {
	env := newMarkerModelControlEnv(t)
	reg, err := env.registries.Resolve(env.registryID)
	require.NoError(t, err)
	ctx := withCallCredentials(context.Background(), escrowTestCreds("topsecret"))
	root, err := env.control.Run(ctx, markerCaptureInvocation(env), reg, markerCaptureSpec())
	require.NoError(t, err)
	require.NotEmpty(t, root)
	env.executor.waitCaptured(t)
	launches := env.executor.snapshotLaunches()
	require.Len(t, launches, 1)
	require.Equal(t, batchdispatch.KindAgent, launches[0].Task.Kind)
	require.Equal(t, 90*time.Second, launches[0].Task.Timeout, "the model-requested timeout must reach the executor untouched")
	var payload batchLeafPayload
	require.NoError(t, json.Unmarshal(launches[0].Task.Payload, &payload))
	require.True(t, payload.CallCredentials, "the stamped payload carries the marker")
	require.NotContains(t, string(launches[0].Task.Payload), "topsecret", "the secret never rides in the payload")
	// The escrow entry was registered by the adapter BEFORE the engine ran:
	// consume it like the agent driver would, but leave the consumed entry
	// in escrow so settlement must actually remove it.
	key := batchCredentialKey{
		registryID: env.registryID, sessionID: env.sessionID, messageID: "message",
		callID: "call-mc-run-0", tool: "agent",
	}
	creds, complete, err := env.install.RunnerHandle.credentials.consume(key, string(root))
	require.NoError(t, err, "the adapter registered the launch's escrow entry")
	require.Equal(t, "topsecret", creds.Credentials[0].APIKey)
	defer complete()
	// Settlement and full release: unblock the parked execution (cleanup runs
	// this first on failure too), wait for the real Done, then join the
	// adopt-installed release watcher on the escrow's observable state.
	env.executor.letGo()
	batch := env.install.RunnerHandle.batchFor(root)
	require.NotNil(t, batch)
	waitCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = batch.Wait(waitCtx)
	require.NoError(t, err)
	markerCaptureWaitRelease(t, env.install.RunnerHandle, root, key)
}

// TestModelControlRunAgentLeafEscrowAudit is the corrected launch-path audit
// for batch_run agent items: with call credentials in ctx, the SAME
// installedBatchModelControl.Run path (1) marks the payload the executor
// sees, (2) registers the escrow entry in the install's registry-store
// escrow (the very instance the adapter stamps through), (3) clones the
// credentials at registration time (later caller-side mutation cannot
// retrofit the entry), and (4) preserves the requested Timeout.
//
// Mutation caught: an audit claimed the batch_run agent path never marked
// payloads or registered escrow entries; this test fails if either regresses
// (marker dropped, escrow registration skipped, clone removed) or if the
// Timeout is dropped in the same breath.
func TestModelControlRunAgentLeafEscrowAudit(t *testing.T) {
	env := newMarkerModelControlEnv(t)
	// The adapter MUST escrow through the install's registry-store escrow
	// (one instance), not a private one the pinned leaves never see.
	require.Same(t, env.registries.credentialEscrow(), env.install.RunnerHandle.credentials)
	reg, err := env.registries.Resolve(env.registryID)
	require.NoError(t, err)
	creds := escrowTestCreds("audit-secret")
	root, err := env.control.Run(withCallCredentials(context.Background(), creds), markerCaptureInvocation(env), reg, markerCaptureSpec())
	require.NoError(t, err)
	env.executor.waitCaptured(t)
	launches := env.executor.snapshotLaunches()
	require.Len(t, launches, 1)
	require.Equal(t, 90*time.Second, launches[0].Task.Timeout, "timeout preserved on the audited path")
	var payload batchLeafPayload
	require.NoError(t, json.Unmarshal(launches[0].Task.Payload, &payload))
	require.True(t, payload.CallCredentials, "the executor sees the marked payload")
	require.NotContains(t, string(launches[0].Task.Payload), "audit-secret")
	// The registered entry is a CLONE taken at registration: mutating the
	// caller's CredentialSet after Submit cannot change what a leaf observes.
	creds.Credentials[0].APIKey = "mutated-after-submit"
	key := batchCredentialKeyFor(payload)
	entry, complete, err := env.install.RunnerHandle.credentials.consume(key, string(root))
	require.NoError(t, err, "the escrow key derives exactly from the stamped payload")
	require.Equal(t, "audit-secret", entry.Credentials[0].APIKey, "the entry holds the registration-time clone")
	defer complete()
	env.executor.letGo()
	waitCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	batch := env.install.RunnerHandle.batchFor(root)
	require.NotNil(t, batch)
	_, err = batch.Wait(waitCtx)
	require.NoError(t, err)
	markerCaptureWaitRelease(t, env.install.RunnerHandle, root, key)
}
