package agent

// R12-H2 chunk D, acceptance item 5 (design §3 row "Real Run/Add").
//
// Production entry points exercised: the installed model-facing batch_run
// and batch_add tools (batch_model_tools.go newBatchModelTools) backed by
// the REAL installedBatchModelControl.Run/Add (batch_model_control.go):
// admission (ValidateSubmit/ValidateAdd), the Root owner
// acquire-before-Submit/adopt-on-Done via the shared batchRootLeaseStore,
// Add's rootLeases.matches binding check, and nested/parallel scheduling in
// the real engine. Provider gates keep the root and its nested parent open
// while Add runs.
//
// Oracles: the initial Run leaf and every added leaf (sequential AND
// parallel nested items) execute through the SAME binding with DISTINCT
// keys; a second registered provider (binding B) cannot Add into A's tree;
// each executed leaf runs exactly once (hooks/restrictions run once per
// executed leaf, inside the pinned policy leaf); a denial (unknown tool)
// has no provider side effect. The Run template is DETACHED so batch_run
// returns the root id while the provider gate holds the leaf open — the
// open root is what every batch_add targets.
//
// Production mutation caught: an Add that re-resolves the provider instead
// of inheriting the template's pinned binding would let binding B join A's
// tree (cross-provider routing); a Run that released the Root owner before
// Submit (or skipped the adopt) would let the construction/binding die
// beneath a live tree.
//
// Housekeeping: the test releases the gate, waits for the real settlement,
// then releases its Construction owner and asserts the owner set empties.

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchcore/modelcontrol"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/toolwrap"
	"github.com/PHPCraftdream/rush/internal/session/jobbatch"
	"github.com/stretchr/testify/require"
)

// h2aTestProfile mirrors the installed capacity profile the fixtures use.
func h2aTestProfile(t *testing.T) *BatchProfile {
	t.Helper()
	profile, err := NewBatchProfile(BatchProfileCaps{IO: 4, CLIDriver: 4, AgentDriver: 4, Default: 4, Global: 16})
	require.NoError(t, err)
	return profile
}

// inventorySnapshot reads both counters for exact before/after comparison.
func inventorySnapshot(c *inventoryCounters) [2]int64 {
	return [2]int64{c.hooks.Load(), c.perms.Load()}
}

func TestModelControlRunAddInheritance(t *testing.T) {
	// Review P1-7b: the PINNED leaves carry counting hook + permission
	// layers (the inventoryWrappedLeaf layering: counting hook outermost,
	// production restrictedTool with a counting authorizer inside, the
	// capture leaf innermost) so "hooks/restrictions run once per executed
	// leaf" is observable on the real pinned path — not inferred from the
	// leaf run count.
	counters := &inventoryCounters{}
	env := newH2aGatedInstallWithLeafWrap(t, func(inner fantasy.AgentTool) fantasy.AgentTool {
		restricted := toolwrap.WrapToolsWithRestrictedRun([]fantasy.AgentTool{inner}, inventoryPermAuthorizer{c: counters})[0]
		return inventoryHookLeaf{AgentTool: restricted, c: counters}
	})
	env.fake.arm()

	dir := env.targetPath[:len(env.targetPath)-len("out.txt")]
	path1 := dir + "run-1.txt"
	path2 := dir + "add-seq-a.txt"
	path3 := dir + "add-seq-b.txt"
	path4 := dir + "add-par.txt"

	// The installed control over the REAL runner/delivery/root-lease seams.
	// batchTestSessions makes readAuthorized resolve the calling session; the
	// host/runner id come from the install so Add's live-local fence matches.
	control := NewInstalledBatchModelControl(
		env.install.RunnerHandle, env.install.Delivery, env.store, nil,
		batchTestSessions(env.sessionID),
		env.install.Runtime.cfg.Host, env.install.Runtime.cfg.RunnerID,
		h2aTestProfile(t), nil, env.install.RootLeases,
	)
	reg, err := env.registries.Resolve(env.registryID)
	require.NoError(t, err)
	template := BatchInvocation{
		SessionID: env.sessionID, MessageID: "m-1", RegistryID: env.registryID,
		Origin: "coordinator",
		// Detached: batch_run returns the root id while the gated leaf keeps
		// the root open — exactly the live root every batch_add below targets.
		Delivery: batchDeliveryChoice{Mode: batchDeliveryDetached},
		Policy: batchLeafPolicyContext{
			RegistryID: env.registryID, RestrictedToolset: env.fingerprint,
			DiskProvider: true, DiskBindingID: env.bindingID,
		},
	}
	tools, err := control.InstallBatchModelControls(reg, template)
	require.NoError(t, err)
	var runTool, addTool fantasy.AgentTool
	for _, tool := range tools {
		switch tool.Info().Name {
		case "batch_run":
			runTool = tool
		case "batch_add":
			addTool = tool
		}
	}
	require.NotNil(t, runTool)
	require.NotNil(t, addTool)

	// batch_run (detached): the root id returns while the leaf parks in the
	// provider gate — the root stays open behind the gate.
	ctx := batchCallCtx(env.sessionID)
	runInput, err := json.Marshal(modelcontrol.Params{Spec: modelcontrol.Spec{
		Mode: "parallel", Notify: "each", MaxParallel: 2,
		Items: []modelcontrol.Item{{Tool: "fs_write", Input: json.RawMessage(h2aLeafInput(path1))}},
	}})
	require.NoError(t, err)
	runRoot := make(chan string, 1)
	runErr := make(chan error, 1)
	go func() {
		resp, err := runTool.Run(ctx, fantasy.ToolCall{ID: "call-run-1", Name: "batch_run", Input: string(runInput)})
		if err != nil {
			runErr <- err
			return
		}
		var root string
		if uerr := json.Unmarshal([]byte(resp.Content), &root); uerr != nil {
			runErr <- uerr
			return
		}
		runRoot <- root
	}()
	var rootID string
	select {
	case rootID = <-runRoot:
	case err := <-runErr:
		require.FailNow(t, "detached batch_run failed: %v", err)
	case <-time.After(5 * time.Second):
		require.FailNow(t, "detached batch_run never returned the root id")
	}
	require.NotEmpty(t, rootID, "batch_run returns the root id")

	// While the root is held open, batch_add appends a sequential nested
	// batch (two distinct keys) and a parallel leaf (a third key) — all
	// targeted at the live root.
	addDeadline := time.Now().Add(5 * time.Second)
waitInFlight:
	for {
		select {
		case <-env.leaf.inFlight:
			break waitInFlight
		default:
		}
		if time.Now().After(addDeadline) {
			require.FailNow(t, "the Run leaf never reached its provider gate")
		}
		time.Sleep(time.Millisecond)
	}
	addInput, err := json.Marshal(modelcontrol.Params{Root: rootID, Items: []modelcontrol.Item{
		{Batch: &modelcontrol.Spec{Mode: "sequential", Items: []modelcontrol.Item{
			{Tool: "fs_write", Input: json.RawMessage(h2aLeafInput(path2))},
			{Tool: "fs_write", Input: json.RawMessage(h2aLeafInput(path3))},
		}}},
		{Tool: "fs_write", Input: json.RawMessage(h2aLeafInput(path4))},
	}})
	require.NoError(t, err)
	addResp, err := addTool.Run(ctx, fantasy.ToolCall{ID: "call-add-1", Name: "batch_add", Input: string(addInput)})
	require.NoError(t, err)
	require.False(t, addResp.IsError, "add response: %s", addResp.Content)
	var added []jobbatch.ID
	require.NoError(t, json.Unmarshal([]byte(addResp.Content), &added))
	require.Len(t, added, 2, "the nested batch and the parallel leaf are added")

	// Provider B cannot Add into A's tree: the same live root, a template
	// pinned to a DIFFERENT registered binding is refused by the root
	// lease's binding identity match — with no side effect on either
	// provider.
	other := newH2aGatingDisk()
	otherBinding, err := env.install.DiskBindings.RegisterProvider(other)
	require.NoError(t, err)
	foreignTemplate := template
	foreignTemplate.Policy.DiskBindingID = otherBinding
	foreignTools, err := control.InstallBatchModelControls(reg, foreignTemplate)
	require.NoError(t, err)
	var foreignAdd fantasy.AgentTool
	for _, tool := range foreignTools {
		if tool.Info().Name == "batch_add" {
			foreignAdd = tool
		}
	}
	require.NotNil(t, foreignAdd)
	// The Add's added nodes (sequential nested batch + parallel leaf) start
	// ASYNCHRONOUSLY — their hook/permission layers fire after this point, so
	// the before/after counter snapshot is only valid once the root reaches
	// its steady gated state. Derive the expected in-flight count from the
	// Run spec: the root's MaxParallel=2 caps concurrency at 2, and 1 Run
	// leaf + 2 added nodes are runnable, so exactly 2 leaves enter the capture
	// leaf (behind the counting hook/permission layers) and park in the
	// provider gate.
	const maxParallel = 2 // the Run spec above
	require.Eventually(t, func() bool {
		return env.leaf.runCount() == maxParallel
	}, 5*time.Second, time.Millisecond, "the added leaves never reached the root's MaxParallel gate (got %d)", env.leaf.runCount())
	countersBeforeRefusals := inventorySnapshot(counters)
	foreignResp, err := foreignAdd.Run(ctx, fantasy.ToolCall{ID: "call-add-2", Name: "batch_add", Input: string(addInput)})
	require.NoError(t, err, "control tools report denials in the envelope, not as errors")
	require.True(t, foreignResp.IsError, "provider B must not be able to Add into A's tree")
	require.Zero(t, other.writeCount(), "the refused binding has no provider side effect")

	// Denial: an unknown tool in Add is refused before any submission or
	// provider side effect.
	badInput, err := json.Marshal(modelcontrol.Params{Root: rootID, Items: []modelcontrol.Item{
		{Tool: "definitely-not-pinned", Input: json.RawMessage(`{}`)},
	}})
	require.NoError(t, err)
	badResp, err := addTool.Run(ctx, fantasy.ToolCall{ID: "call-add-3", Name: "batch_add", Input: string(badInput)})
	require.NoError(t, err)
	require.True(t, badResp.IsError, "the unknown tool is denied")
	require.Zero(t, env.fake.writeCount(), "denials have no provider side effect")
	// The refused foreign Add and the unknown-tool denial added ZERO hook
	// firings and ZERO permission asks: neither ever reached a pinned leaf.
	require.Equal(t, countersBeforeRefusals, inventorySnapshot(counters),
		"refusals and denials must not fire hooks or permission asks")

	// Release the gate: every executed leaf writes its DISTINCT key through
	// the SAME provider; hooks/restrictions ran exactly once per executed
	// leaf (four executions, no wrapper double-run).
	env.leaf.letGo()
	env.fake.letGo()
	require.Eventually(t, func() bool { return env.leaf.runCount() == 4 },
		5*time.Second, time.Millisecond, "each executed leaf ran exactly once (got %d)", env.leaf.runCount())
	// Review P1-7b oracle: hooks == 4 and permission asks == 4 — exactly
	// once per EXECUTED leaf (four executions), not per submission and not
	// zero.
	require.Equal(t, int64(4), counters.hooks.Load(),
		"the counting hook layer fired exactly once per executed leaf")
	require.Equal(t, int64(4), counters.perms.Load(),
		"the permission gate was asked exactly once per executed leaf")
	for _, p := range []string{path1, path2, path3, path4} {
		// runCount()==4 only proves the leaves STARTED; each provider write
		// runs after the gate is released, so wait for it (a single read
		// raced the fourth write on slow runners).
		require.Eventually(t, func() bool { _, ok := env.fake.has(p); return ok },
			5*time.Second, time.Millisecond, "distinct key %s must be written through provider A", p)
		got, _ := env.fake.has(p)
		require.Equal(t, "lifecycle-data", got)
	}
	require.Zero(t, other.writeCount())

	// REAL release trigger for the lingering Execution owner (R12-H2 §1.2):
	// the batch_run root and its root-lease-adopted tree settled, but
	// jobbatch disposes a settled root's execution ONLY on root release —
	// Runner.Release → EventRelease → handle.giveUp → maybeDispose → the
	// physical-Dispose wrapper drops the Execution owner
	// (internal/jobbatch/runner_control.go). Releasing the root releases the
	// whole adopted tree with it.
	// Release is refused until the root is terminal (the fourth leaf start
	// above does not imply settlement, slow under -race): retry on
	// ErrNotTerminal. The adopted root lease also releases the root from its
	// Done watcher (batch_root_lease.go), so whichever side wins, an
	// already-released root (ErrReleased) is the same outcome.
	require.Eventually(t, func() bool {
		err := env.install.Runner.Release(context.Background(), jobbatch.ID(rootID))
		if err == nil || errors.Is(err, jobbatch.ErrReleased) {
			return true
		}
		if !errors.Is(err, jobbatch.ErrNotTerminal) {
			t.Errorf("release root: %v", err)
			return true
		}
		return false
	}, 10*time.Second, time.Millisecond, "the settled root must release")

	// Housekeeping: after settlement every engine owner is gone; release the
	// fixture's Construction owner and assert the owner set empties.
	env.releaseConstruction()
	require.Eventually(t, func() bool {
		_, err := env.install.DiskBindings.Lookup(env.bindingID)
		return err != nil
	}, 5*time.Second, time.Millisecond, "binding unavailable after all owners end")
	require.Equal(t, 0, env.install.DiskBindings.ownerCount())
}

// TestModelControlLogicFalseBranchAndAddBind drives the installed control
// directly with the marker fixture: executor launches are the side-effect
// oracle, while its parked agent keeps the root live for Add.
func TestModelControlLogicFalseBranchAndAddBind(t *testing.T) {
	env := newMarkerModelControlEnv(t)
	// release unblocks every parked execution even if an assertion fails.
	t.Cleanup(env.executor.letGo)
	reg, err := env.registries.Resolve(env.registryID)
	require.NoError(t, err)
	ctx := withCallCredentials(context.Background(), escrowTestCreds("retry-secret"))
	inv := markerCaptureInvocation(env)
	inv.CallID = "call-logic-run"

	// The admitted failure() consumer must be skipped after its producer
	// succeeds. The producer is parked at the executor so Add can target this
	// same live root; its captured launch proves it ran without disk I/O.
	root, err := env.control.Run(ctx, inv, reg, modelcontrol.Spec{
		Mode: "parallel",
		Items: []modelcontrol.Item{
			{ID: strPtrAgent("guide"), Tool: "agent", Input: json.RawMessage(`{"prompt":"producer"}`)},
			{ID: strPtrAgent("forbidden"), Needs: []string{"guide"}, If: strPtrAgent("failure()"), Tool: "agent", Input: json.RawMessage(`{"prompt":"must be skipped"}`)},
		},
	})
	require.NoError(t, err)
	require.NotEmpty(t, root)
	env.executor.waitCaptured(t)
	launches := env.executor.snapshotLaunches()
	require.Len(t, launches, 1, "only the successful producer should launch before Add")
	var payload batchLeafPayload
	require.NoError(t, json.Unmarshal(launches[0].Task.Payload, &payload))
	require.Equal(t, "agent", payload.Tool)

	// A forbidden tool is rejected at admission even under the statically
	// false condition; no additional executor launch is allowed.
	badInv := inv
	badInv.CallID = "call-logic-bad"
	_, err = env.control.Run(ctx, badInv, reg, modelcontrol.Spec{
		Mode: "parallel",
		Items: []modelcontrol.Item{
			{ID: strPtrAgent("bad"), If: strPtrAgent("failure()"), Tool: "definitely-not-pinned", Input: json.RawMessage(`{}`)},
		},
	})
	require.Error(t, err)
	require.Len(t, env.executor.snapshotLaunches(), 1, "denied false-branch tool cannot launch")

	// Add one append whose second sibling depends on both the existing
	// producer and the first newly appended sibling.
	addInv := inv
	addInv.CallID = "call-logic-add"
	added, err := env.control.Add(ctx, env.sessionID, string(root), "", addInv, reg, []modelcontrol.Item{
		{ID: strPtrAgent("next1"), Tool: "agent", Input: json.RawMessage(`{"prompt":"next one"}`)},
		{ID: strPtrAgent("next2"), Needs: []string{"guide", "next1"}, If: strPtrAgent("always()"), Tool: "agent", Input: json.RawMessage(`{"prompt":"next two"}`)},
	})
	require.NoError(t, err)
	require.Len(t, added, 2)

	read := func() (map[string]string, string, int, error) {
		view, readErr := env.install.RunnerHandle.Snapshot(ctx, root)
		if readErr != nil {
			return nil, "", 0, readErr
		}
		states := make(map[string]string, len(view.Descendants))
		for _, node := range view.Descendants {
			states[string(node.ID)] = string(node.State)
		}
		return states, string(view.Node.State), len(view.Descendants) + 1, nil
	}
	require.Eventually(t, func() bool {
		states, _, count, readErr := read()
		return readErr == nil && count == 5 && states[string(root)+".2"] != ""
	}, 5*time.Second, 5*time.Millisecond, "root and appended siblings never became durable")
	require.Eventually(t, func() bool { return len(env.executor.snapshotLaunches()) == 2 },
		5*time.Second, time.Millisecond, "the first appended sibling should launch while the producer is parked")
	states, _, before, err := read()
	require.NoError(t, err)
	require.Equal(t, "running", states[string(root)+".1"], "producer remains parked at executor")
	require.Equal(t, "pending", states[string(root)+".2"], "failure() consumer waits for successful producer")

	dupInv := inv
	dupInv.CallID = "call-logic-dup"
	_, err = env.control.Add(ctx, env.sessionID, string(root), "", dupInv, reg, []modelcontrol.Item{
		{ID: strPtrAgent("guide"), Tool: "agent", Input: json.RawMessage(`{"prompt":"duplicate"}`)},
	})
	require.Error(t, err, "duplicate sibling name must be refused")
	_, _, after, readErr := read()
	require.NoError(t, readErr)
	require.Equal(t, before, after, "refused Add leaves no node drift")
	require.Len(t, env.executor.snapshotLaunches(), 2, "the refused Add launched nothing: producer and next1 only")

	// The fixture cleanup also releases the gate on assertion failure.
	env.executor.letGo()
	// A settled root is released automatically, after which Snapshot reports
	// jobbatch.ErrReleased: settled means either the completed view or that.
	require.Eventually(t, func() bool {
		states, rootState, _, readErr := read()
		if errors.Is(readErr, jobbatch.ErrReleased) {
			return true
		}
		return readErr == nil && rootState == "completed" && states[string(root)+".1"] == "completed" && states[string(root)+".2"] == "skipped" && states[string(root)+".3"] == "completed" && states[string(root)+".4"] == "completed"
	}, 10*time.Second, 5*time.Millisecond, "producer, false-branch skip, and appended siblings did not settle")
	require.Eventually(t, func() bool { return len(env.executor.snapshotLaunches()) == 3 },
		5*time.Second, time.Millisecond, "the producer and both appended siblings should launch")
}

// strPtrAgent is a local pointer helper for model logic members.
func strPtrAgent(s string) *string { return &s }
