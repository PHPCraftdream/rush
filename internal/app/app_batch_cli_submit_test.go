package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/agent"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchmeta"
	"github.com/PHPCraftdream/rush/internal/app/appbatch"
	"github.com/PHPCraftdream/rush/internal/session/jobbatch"
	"github.com/PHPCraftdream/rush/internal/session/jobbatch/logic"
	sessionlock "github.com/PHPCraftdream/rush/internal/session/proc/sessionlock"
	runq "github.com/PHPCraftdream/rush/internal/session/run/sessionrun"
	coresession "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/stretchr/testify/require"
)

func TestBatchCLISessionValidatesExistingIDs(t *testing.T) {
	ctx := context.Background()
	a := newFullNewApp(t)

	foreignRoot := wsGitRepo(t)
	foreignSvc := coresession.NewServiceWithWorkspace(db.New(a.DB()), a.DB(), nil, nil, foreignRoot, foreignRoot, false)
	foreign, err := foreignSvc.Create(ctx, "foreign")
	require.NoError(t, err)
	_, err = a.BatchCLISession(ctx, foreign.ID)
	require.ErrorIs(t, err, runq.ErrForeignWorkspace)

	parent, err := a.Sessions.Create(ctx, "parent")
	require.NoError(t, err)
	child, err := a.Sessions.CreateTaskSession(ctx, "tool-call", parent.ID, "child")
	require.NoError(t, err)
	_, err = a.BatchCLISession(ctx, child.ID)
	require.ErrorContains(t, err, "cannot continue a child session")

	_, err = a.BatchCLISession(ctx, "unknown-batch-session-id")
	require.Error(t, err)
	_, err = a.Sessions.Get(ctx, "unknown-batch-session-id")
	require.Error(t, err, "batch lookup must not create an unknown ID")
}

func TestBatchCLISessionFreshAndBusy(t *testing.T) {
	ctx := context.Background()
	a := newFullNewApp(t)
	fresh, err := a.BatchCLISession(ctx, "")
	require.NoError(t, err)
	require.Equal(t, "rush batch", fresh.Title)

	busy, err := a.Sessions.Create(ctx, "busy")
	require.NoError(t, err)
	_, epoch, cancel, ok := a.AgentCoordinator.ReserveExclusive(ctx, busy.ID)
	require.True(t, ok)
	defer a.AgentCoordinator.ReleaseExclusive(busy.ID, epoch, cancel)
	_, err = a.BatchCLISession(ctx, busy.ID)
	require.ErrorIs(t, err, agent.ErrSessionBusy)
}

func TestBatchCLISessionRespectsOSSessionLock(t *testing.T) {
	ctx := context.Background()
	a := newFullNewApp(t)
	sess, err := a.Sessions.Create(ctx, "locked")
	require.NoError(t, err)

	lock, err := sessionlock.TryAcquireSessionLock(a.dataDir, sess.ID)
	require.NoError(t, err)
	_, err = a.BatchCLISession(ctx, sess.ID)
	require.ErrorIs(t, err, agent.ErrSessionBusy)
	require.ErrorContains(t, err, fmt.Sprintf("PID %d", lock.HolderPID))
	require.NoError(t, lock.Release())

	_, err = a.BatchCLISession(ctx, sess.ID)
	require.NoError(t, err)
	// Successful validation probes and immediately releases its own lock.
	reacquired, err := sessionlock.TryAcquireSessionLock(a.dataDir, sess.ID)
	require.NoError(t, err)
	require.NoError(t, reacquired.Release())
}

func TestAppBatchResultFailureAndSkippedLeaf(t *testing.T) {
	a := newFullNewApp(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	sess, err := a.BatchCLISession(ctx, "")
	require.NoError(t, err)
	a.Permissions.AutoApproveSession(sess.ID)
	badProgram := "rush-command-that-does-not-exist-92831"
	failed := jobbatch.Spec{Task: &jobbatch.TaskSpec{Payload: mustJSON(t, map[string]any{
		"tool": "run_command", "input": map[string]any{"program": badProgram},
	})}}
	second := jobbatch.Spec{Task: &jobbatch.TaskSpec{Payload: mustJSON(t, map[string]any{
		"tool": "run_command", "input": map[string]any{"program": "sh", "args": []string{"-c", "printf should-not-run"}},
	})}}
	if runtime.GOOS == "windows" {
		second = jobbatch.Spec{Task: &jobbatch.TaskSpec{Payload: mustJSON(t, map[string]any{
			"tool": "run_command", "input": map[string]any{"program": "cmd", "args": []string{"/c", "echo", "should-not-run"}},
		})}}
	}
	root, err := a.BatchSubmit(ctx, sess.ID, jobbatch.Spec{Batch: &jobbatch.BatchSpec{Mode: jobbatch.ModeSequential, OnFail: jobbatch.OnFailStop, Items: []jobbatch.Spec{failed, second}}})
	require.NoError(t, err)
	_, err = a.BatchWait(ctx, sess.ID, root)
	require.NoError(t, err)
	nodes, outputs, statuses, err := a.BatchResult(ctx, sess.ID, root)
	require.NoError(t, err)
	leaves := make(map[string]db.BatchNode, 2)
	for _, node := range nodes {
		if node.Kind == "task" {
			leaves[node.NodeID] = node
		}
	}
	require.Len(t, leaves, 2)
	first, secondNode := leaves[root+".1"], leaves[root+".2"]
	require.Equal(t, string(jobbatch.StateFailed), first.State)
	require.Equal(t, string(jobbatch.StateSkipped), secondNode.State)
	require.Equal(t, appbatch.BatchOutputAvailable, statuses[first.NodeID], "a failed leaf that ran still reports its output as available")
	require.Equal(t, appbatch.BatchOutputNotStarted, statuses[secondNode.NodeID], "a sequential stop skip is not_started, not available or expired")
	_, hasSkippedOutput := outputs[secondNode.NodeID]
	require.False(t, hasSkippedOutput, "a not_started leaf has no output-map entry")
	require.Len(t, statuses, len(leaves), "every task node has exactly one status entry")
	require.NoError(t, a.BatchRelease(ctx, sess.ID, root))
}

func TestAppBatchSubmitRunCommandParallelAndSequential(t *testing.T) {
	a := newFullNewApp(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	sess, err := a.BatchCLISession(ctx, "")
	require.NoError(t, err)
	a.Permissions.AutoApproveSession(sess.ID)
	var outputNumber atomic.Int64
	runCommand := func(label string) jobbatch.Spec {
		labelOutput := fmt.Sprintf("%s-%d", label, outputNumber.Add(1))
		command, program := []string{"/c", "echo", labelOutput}, "cmd"
		if runtime.GOOS != "windows" {
			program = "sh"
			command = []string{"-c", fmt.Sprintf("printf '%%s\\n' %q", labelOutput)}
		}
		return jobbatch.Spec{Task: &jobbatch.TaskSpec{Payload: mustJSON(t, map[string]any{
			"tool":  "run_command",
			"input": map[string]any{"program": program, "args": command},
		})}}
	}
	for _, mode := range []jobbatch.Mode{jobbatch.ModeParallel, jobbatch.ModeSequential} {
		t.Run(string(mode), func(t *testing.T) {
			before := outputNumber.Load()
			firstLabel, secondLabel := "alpha", "beta"
			first, second := runCommand(firstLabel), runCommand(secondLabel)
			expectedFirst, expectedSecond := fmt.Sprintf("%s-%d", firstLabel, before+1), fmt.Sprintf("%s-%d", secondLabel, before+2)
			items := []jobbatch.Spec{first, second}
			spec := jobbatch.Spec{Batch: &jobbatch.BatchSpec{Mode: mode, Items: items}}
			if mode == jobbatch.ModeSequential {
				spec.Batch.OnFail = jobbatch.OnFailStop
			}
			root, err := a.BatchSubmit(ctx, sess.ID, spec)
			require.NoError(t, err)
			snapshot, err := a.BatchWait(ctx, sess.ID, root)
			require.NoError(t, err)
			require.Equal(t, string(jobbatch.StateCompleted), snapshot.State)
			nodes, outputs, statuses, err := a.BatchResult(ctx, sess.ID, root)
			require.NoError(t, err)
			outcomes := batchCLINodeOutcomes(t, a, root)
			require.Len(t, outcomes, 3)
			require.Equal(t, string(jobbatch.StateCompleted), outcomes[1].state)
			require.Equal(t, string(jobbatch.StateCompleted), outcomes[2].state)
			leaves := make(map[string]db.BatchNode, 2)
			for _, node := range nodes {
				if node.Kind == "task" {
					leaves[node.NodeID] = node
				}
			}
			require.Len(t, leaves, 2)
			require.Contains(t, outputs, outcomes[1].id)
			require.Contains(t, outputs, outcomes[2].id)
			require.Equal(t, string(jobbatch.StateCompleted), leaves[outcomes[1].id].State)
			require.Equal(t, string(jobbatch.StateCompleted), leaves[outcomes[2].id].State)
			require.Contains(t, outputs[outcomes[1].id], expectedFirst)
			require.Contains(t, outputs[outcomes[2].id], expectedSecond)
			require.Len(t, statuses, len(leaves), "every task node has exactly one status entry before release")
			for id := range statuses {
				require.Equal(t, appbatch.BatchOutputAvailable, statuses[id], "node %s: a completed leaf's read is available while cached", id)
			}
			require.NoError(t, a.BatchRelease(ctx, sess.ID, root))
			// After release the outcomes still report; the Runner is gone but the
			// App cache deliberately keeps the bytes, so an ordinary release keeps
			// every completed leaf's status available with unchanged output. Only
			// an absent/evicted cache entry reports expired (see the retained-
			// sink test below).
			released, releasedOutputs, releasedStatuses, err := a.BatchResult(ctx, sess.ID, root)
			require.NoError(t, err)
			require.Len(t, released, len(nodes))
			require.Len(t, releasedStatuses, len(leaves), "every task node still has exactly one status entry after release")
			for id := range releasedStatuses {
				require.Equal(t, appbatch.BatchOutputAvailable, releasedStatuses[id], "node %s: ordinary release keeps a completed leaf's status available via the App cache", id)
				require.Equal(t, outputs[id], releasedOutputs[id], "node %s: released output bytes are unchanged", id)
			}
		})
	}
}

// TestAppBatchAddNestedParentAcceptsDistinctRootAndNode characterizes the
// two-ID App.BatchAdd contract: the root ID and append-node ID are distinct
// inputs. The queue command resolves its single target locally before calling
// this API.
func TestAppBatchAddNestedParentAcceptsDistinctRootAndNode(t *testing.T) {
	a := newFullNewApp(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	sess, err := a.BatchCLISession(ctx, "")
	require.NoError(t, err)
	a.Permissions.AutoApproveSession(sess.ID)
	echo := func(label string) jobbatch.Spec {
		command, program := []string{"/c", "echo", label}, "cmd"
		if runtime.GOOS != "windows" {
			program = "sh"
			command = []string{"-c", "echo " + label}
		}
		return jobbatch.Spec{Task: &jobbatch.TaskSpec{Payload: mustJSON(t, map[string]any{
			"tool": "run_command", "input": map[string]any{"program": program, "args": command},
		})}}
	}
	// The seed leaf is held open by a sentinel so the nested parent is live
	// when the add arrives; a leaf that finishes at once leaves the parent
	// terminal and the add is refused with "node is terminal". Windows cannot
	// run a FOR loop (the command policy refuses '%'), so one bounded ping
	// holds the leaf there.
	release := filepath.ToSlash(filepath.Join(t.TempDir(), "nested-add-release"))
	gateProgram, gateArgs := "sh", []string{"-c", `while [ ! -f "` + release + `" ]; do sleep 0.1; done`}
	if runtime.GOOS == "windows" {
		gateProgram, gateArgs = "cmd", []string{"/c", "ping -n 25 127.0.0.1 >nul"}
	}
	gate := jobbatch.Spec{Task: &jobbatch.TaskSpec{Payload: mustJSON(t, map[string]any{
		"tool": "run_command", "input": map[string]any{"program": gateProgram, "args": gateArgs},
	})}}
	nested := jobbatch.Spec{Batch: &jobbatch.BatchSpec{Mode: jobbatch.ModeSequential, Items: []jobbatch.Spec{gate}}}
	root, err := a.BatchSubmit(ctx, sess.ID, jobbatch.Spec{Batch: &jobbatch.BatchSpec{Mode: jobbatch.ModeParallel, Items: []jobbatch.Spec{nested}}})
	require.NoError(t, err)
	var releaseOnce sync.Once
	releaseGate := func() {
		releaseOnce.Do(func() {
			if writeErr := os.WriteFile(release, nil, 0o644); writeErr != nil {
				t.Logf("release sentinel write failed: %v", writeErr)
			}
			waitCtx, waitCancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer waitCancel()
			if _, waitErr := a.BatchWait(waitCtx, sess.ID, root); waitErr != nil {
				t.Logf("root %s did not settle after the gate release: %v", root, waitErr)
			}
		})
	}
	t.Cleanup(releaseGate)
	// Pass the root and nested batch parent separately, as the CLI resolver does.
	items := []jobbatch.Spec{{Batch: &jobbatch.BatchSpec{Mode: jobbatch.ModeSequential, Items: []jobbatch.Spec{echo("added")}}}}
	err = a.BatchAdd(ctx, root, root+".1", items)
	require.NoError(t, err)
	// BatchResult waits for every running leaf's output, so the gate is
	// released and the root settled before the tree is read.
	releaseGate()
	nodes, _, _, err := a.BatchResult(ctx, sess.ID, root)
	require.NoError(t, err)
	found := 0
	for _, node := range nodes {
		if node.NodeID == root+".1.2" {
			found++
			require.True(t, node.ParentID.Valid)
			require.Equal(t, root+".1", node.ParentID.String)
			require.Equal(t, "batch", node.Kind)
		}
	}
	require.Equal(t, 1, found, "exactly one appended child under the nested parent")
	_ = a.BatchRelease(ctx, sess.ID, root)
}

// TestAppBatchResultStatusesDistinguishEmptyFromMissing characterizes the
// G4/#277 F2 CLI output contract: every task node gets exactly one status.
// A successful zero-byte process read reports available with an output-map
// entry present but empty — distinct from not_started/expired, which have
// no entry. This is distinct from run_command's tool response, which
// normalizes empty output to BashNoOutput ("no output"). Leaf identity is
// deterministic: sequential mode fixes the silent leaf as root+.1 and the
// loud leaf as root+.2.
func TestAppBatchResultStatusesDistinguishEmptyFromMissing(t *testing.T) {
	a := newFullNewApp(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	sess, err := a.BatchCLISession(ctx, "")
	require.NoError(t, err)
	a.Permissions.AutoApproveSession(sess.ID)
	silent := jobbatch.Spec{Task: &jobbatch.TaskSpec{Payload: mustJSON(t, map[string]any{
		"tool": "run_command", "input": map[string]any{"program": "cmd", "args": []string{"/c", "exit", "0"}},
	})}}
	loud := jobbatch.Spec{Task: &jobbatch.TaskSpec{Payload: mustJSON(t, map[string]any{
		"tool": "run_command", "input": map[string]any{"program": "cmd", "args": []string{"/c", "echo", "loud"}},
	})}}
	if runtime.GOOS != "windows" {
		silent.Task.Payload = mustJSON(t, map[string]any{"tool": "run_command", "input": map[string]any{"program": "sh", "args": []string{"-c", "exit 0"}}})
		loud.Task.Payload = mustJSON(t, map[string]any{"tool": "run_command", "input": map[string]any{"program": "sh", "args": []string{"-c", "echo loud"}}})
	}
	// Sequential mode pins the leaf order: root+.1 is the silent leaf,
	// root+.2 the loud one.
	root, err := a.BatchSubmit(ctx, sess.ID, jobbatch.Spec{Batch: &jobbatch.BatchSpec{Mode: jobbatch.ModeSequential, Items: []jobbatch.Spec{silent, loud}}})
	require.NoError(t, err)
	_, err = a.BatchWait(ctx, sess.ID, root)
	require.NoError(t, err)
	nodes, outputs, statuses, err := a.BatchResult(ctx, sess.ID, root)
	require.NoError(t, err)
	states := map[string]string{}
	for _, node := range nodes {
		if node.Kind == "task" {
			states[node.NodeID] = node.State
		}
	}
	require.Len(t, states, 2)
	for _, id := range []string{root + ".1", root + ".2"} {
		require.Equal(t, string(jobbatch.StateCompleted), states[id], "both leaves completed")
	}
	// Exact bytes with platform-native line endings preserved.
	expectedLoud := "loud\n"
	if runtime.GOOS == "windows" {
		expectedLoud = "loud\r\n"
	}
	require.Equal(t, expectedLoud, outputs[root+".2"], "the loud leaf's output is retrieved with its exact line ending")
	require.Equal(t, appbatch.BatchOutputAvailable, statuses[root+".2"])
	require.Contains(t, outputs, root+".1", "a successful zero-byte output is present with an empty value, not absent")
	require.Empty(t, outputs[root+".1"])
	require.Equal(t, appbatch.BatchOutputAvailable, statuses[root+".1"], "a successful empty read is available, not not_started or expired")
	require.Len(t, statuses, 2, "every task node has exactly one status entry")
	require.NoError(t, a.BatchRelease(ctx, sess.ID, root))
}

// TestAppBatchResultExpiredWhenCacheEntryAbsent drives the expired status
// through an existing seam: replacing the install's output-cache sink with a
// no-op Retain before submission simulates an absent/evicted cache entry
// without a production hook. After BatchRelease the Runner is released, so
// CLIOutput falls through ErrReleased to a cache miss and BatchResult
// observes ErrBatchCLIOutputExpired, reporting expired with no cached entry.
func TestAppBatchResultExpiredWhenCacheEntryAbsent(t *testing.T) {
	a := newFullNewApp(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	require.NotNil(t, a.batchInstall, "a full App installs the batch runtime")
	require.NotNil(t, a.batchInstall.OutputCache)
	a.batchInstall.OutputCache.Retain = func(id, root jobbatch.ID, chunk jobbatch.OutputChunk, contract batchmeta.OutputCursorContract) {}
	defer func() { a.batchInstall.OutputCache.Retain = nil }()
	sess, err := a.BatchCLISession(ctx, "")
	require.NoError(t, err)
	a.Permissions.AutoApproveSession(sess.ID)
	program, args := "sh", []string{"-c", "echo gone-soon"}
	if runtime.GOOS == "windows" {
		program, args = "cmd", []string{"/c", "echo", "gone-soon"}
	}
	root, err := a.BatchSubmit(ctx, sess.ID, jobbatch.Spec{Batch: &jobbatch.BatchSpec{Mode: jobbatch.ModeParallel, Items: []jobbatch.Spec{{Task: &jobbatch.TaskSpec{Payload: mustJSON(t, map[string]any{
		"tool": "run_command", "input": map[string]any{"program": program, "args": args},
	})}}}}})
	require.NoError(t, err)
	_, err = a.BatchWait(ctx, sess.ID, root)
	require.NoError(t, err)
	nodes, outputs, statuses, err := a.BatchResult(ctx, sess.ID, root)
	require.NoError(t, err)
	require.Len(t, nodes, 2)
	// The sink discarded the bytes, but the Runner is still alive, so the
	// live read returns the command's actual output, not expired.
	for _, node := range nodes {
		if node.Kind != "task" {
			continue
		}
		require.Equal(t, appbatch.BatchOutputAvailable, statuses[node.NodeID], "node %s: a live read without cached bytes is available, not expired", node.NodeID)
		require.Contains(t, outputs[node.NodeID], "gone-soon", "node %s: a live read without cached bytes still reports the Runner's own output", node.NodeID)
	}
	require.NoError(t, a.BatchRelease(ctx, sess.ID, root))
	_, _, expiredStatuses, err := a.BatchResult(ctx, sess.ID, root)
	require.NoError(t, err)
	require.Len(t, expiredStatuses, 1, "the single task leaf still has exactly one status entry")
	for id, status := range expiredStatuses {
		require.Equal(t, appbatch.BatchOutputExpired, status, "leaf %s: released with no cache entry reports expired", id)
	}
}

type batchCLIOutcome struct {
	id, state, code, summary, envelope string
}

func batchCLINodeOutcomes(t *testing.T, a *App, root string) []batchCLIOutcome {
	t.Helper()
	rows, err := a.DB().QueryContext(context.Background(), `SELECT node_id, state, COALESCE(outcome_code, ''), COALESCE(outcome_summary, ''), COALESCE(response_envelope, '') FROM batch_nodes WHERE root_id = ? ORDER BY node_id`, root)
	require.NoError(t, err)
	defer rows.Close()
	var outcomes []batchCLIOutcome
	for rows.Next() {
		var outcome batchCLIOutcome
		require.NoError(t, rows.Scan(&outcome.id, &outcome.state, &outcome.code, &outcome.summary, &outcome.envelope))
		outcomes = append(outcomes, outcome)
	}
	require.NoError(t, rows.Err())
	return outcomes
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	require.NoError(t, err)
	return raw
}

// TestAppBatchCLILogicNeedsSkipAndFailureIf runs a real external JSON spec
// with P1 needs/if through the CLI intake (agent.ParseBatchExternalSpecJSONWithLogic
// -> BatchSubmitRefUnattended -> engine decisions): a failed producer skips
// its default-guard consumer, and an explicit failure() consumer runs.
func TestAppBatchCLILogicNeedsSkipAndFailureIf(t *testing.T) {
	a := newFullNewApp(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	sess, err := a.BatchCLISession(ctx, "")
	require.NoError(t, err)
	a.Permissions.AutoApproveSession(sess.ID)
	badProgram := "rush-command-that-does-not-exist-92831"
	okInput := map[string]any{"program": "sh", "args": []string{"-c", "printf ok"}}
	if runtime.GOOS == "windows" {
		okInput = map[string]any{"program": "cmd", "args": []string{"/c", "echo", "ok"}}
	}
	external := map[string]any{
		"mode": "parallel",
		"items": []map[string]any{
			{"id": "flaky", "tool": "run_command", "input": map[string]any{"program": badProgram}},
			{"id": "ok", "tool": "run_command", "input": okInput},
			{"id": "join", "needs": []string{"flaky", "ok"}, "tool": "run_command", "input": okInput},
			{"id": "diagnose", "needs": []string{"flaky", "ok"}, "if": "failure()", "tool": "run_command", "input": okInput},
		},
	}
	raw, err := json.Marshal(external)
	require.NoError(t, err)
	spec, err := agent.ParseBatchExternalSpecJSONWithLogic(raw)
	require.NoError(t, err)
	root, err := a.BatchSubmitRefUnattended(ctx, sess.ID, spec)
	require.NoError(t, err)
	_, err = a.BatchWait(ctx, sess.ID, root)
	require.NoError(t, err)
	nodes, _, _, err := a.BatchResult(ctx, sess.ID, root)
	require.NoError(t, err)
	leaves := make(map[string]db.BatchNode, 4)
	for _, node := range nodes {
		if node.Kind == "task" {
			leaves[node.NodeID] = node
		}
	}
	require.Len(t, leaves, 4)
	require.Equal(t, string(jobbatch.StateFailed), leaves[root+".1"].State, "flaky producer fails")
	require.Equal(t, string(jobbatch.StateCompleted), leaves[root+".2"].State, "independent sibling completes")
	require.Equal(t, string(jobbatch.StateSkipped), leaves[root+".3"].State, "implicit success guard skips the join over the failed producer")
	require.Equal(t, string(jobbatch.StateCompleted), leaves[root+".4"].State, "explicit failure() consumer runs")
}

// TestAppBatchCLILogicDuplicateNameRejectedOnline submits the same
// duplicate-name external spec the offline validate rejects: the engine
// binder (bindSiblings -> logic.Bind) must refuse admission with the same
// typed code, before any sequence advance or row.
func TestAppBatchCLILogicDuplicateNameRejectedOnline(t *testing.T) {
	a := newFullNewApp(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	sess, err := a.BatchCLISession(ctx, "")
	require.NoError(t, err)
	a.Permissions.AutoApproveSession(sess.ID)
	raw := []byte(`{"mode":"parallel","items":[{"id":"dup","tool":"view","input":{"path":"x"}},{"id":"dup","tool":"view","input":{"path":"y"}}]}`)
	spec, err := agent.ParseBatchExternalSpecJSONWithLogic(raw)
	require.NoError(t, err)
	_, err = a.BatchSubmitRefUnattended(ctx, sess.ID, spec)
	require.Error(t, err)
	require.ErrorContains(t, err, "duplicate_name")
	// Full-path parity with the offline validate table: the online App
	// error carries the same typed diagnostic with the same binder path.
	var d *logic.Diagnostic
	require.True(t, errors.As(err, &d), "expected typed diagnostic, got %v", err)
	require.Equal(t, "items[1].id", d.Path)
}
