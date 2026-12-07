package queuecmd

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy/providers/openaicompat"
	"github.com/PHPCraftdream/rush/internal/app"
	"github.com/PHPCraftdream/rush/internal/app/appbatch"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/kit/text/ktavcodec"
	"github.com/PHPCraftdream/rush/internal/session"
	"github.com/PHPCraftdream/rush/internal/session/jobbatch"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

// newSentinelGateLeaf returns the path of a release sentinel file plus a
// run_command leaf spec that stays running until the test creates that file
// (the repo's recoveryJobCommand pattern, cf.
// internal/app/async_phase4_recovery_scenarios_test.go). The batch executor
// runs run_command leaves directly, so gating needs no model provider. The
// sentinel poll makes state deterministic in both directions: running until
// released, finished within one poll iteration after release, so no orphan
// process outlives the test on Windows. The cmd loop is bounded (1..999999,
// nonzero step) so the interpreter can never wedge on a zero-step FOR, and
// checks the release sentinel every iteration. ping is the poll delay on
// Windows because the interpreter's Go coreutils middleware provides no sleep
// there; 127.0.0.1 avoids any machine-specific hostname dependency.
func newSentinelGateLeaf(t *testing.T) (release string, spec jobbatch.Spec) {
	t.Helper()
	release = filepath.ToSlash(filepath.Join(t.TempDir(), "batch-add-release"))
	var program string
	var args []string
	if runtime.GOOS == "windows" {
		// The command policy rejects a '%' payload (a cmd FOR loop) before spawn,
		// so Windows keeps the leaf live with one bounded ping (about 24 s) that
		// the release sentinel does not shorten; the cleanup waits for it.
		program = "cmd"
		args = []string{"/c", "ping -n 25 127.0.0.1 >nul"}
	} else {
		program = "sh"
		args = []string{"-c", `while [ ! -f "` + release + `" ]; do sleep 0.1; done`}
	}
	payload, err := json.Marshal(map[string]any{
		"tool":  "run_command",
		"input": map[string]any{"program": program, "args": args},
	})
	require.NoError(t, err)
	return release, jobbatch.Spec{Task: &jobbatch.TaskSpec{Payload: payload}}
}

func TestBatchAddNestedParentCommandAppendsUnderResolvedTarget(t *testing.T) {
	// Keep both global locations private before config.Init or App.New can consult them.
	dataDir := filepath.Join(isolateConfigEnvForTests(t), "owner-data")
	require.NoError(t, os.MkdirAll(dataDir, 0o755))
	// Gate: the fixture's provider server is a non-gating stub (its existence
	// satisfies config validation, cf. newFullNewAppAt in internal/app);
	// liveness instead comes from external sentinel-file-waiting run_command
	// leaves (the repo's recoveryJobCommand pattern, cf.
	// internal/app/async_phase4_recovery_scenarios_test.go), which the batch
	// executor runs directly without any model provider round-trip.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	store, err := config.Init(dataDir, dataDir, false)
	require.NoError(t, err)
	store.Config().Providers.Set("openaicompat", config.ProviderConfig{ID: "openaicompat", Type: openaicompat.Name, BaseURL: srv.URL, APIKey: "probe", Models: []catwalk.Model{{ID: "probe", Name: "probe", ContextWindow: 200000, DefaultMaxTokens: 1000}}})
	store.SetSelectedModelRuntime(config.SelectedModelTypeSmart, config.SelectedModel{Provider: "openaicompat", Model: "probe"})
	store.SetSelectedModelRuntime(config.SelectedModelTypeFast, config.SelectedModel{Provider: "openaicompat", Model: "probe"})
	store.SetupAgents()
	conn, err := db.Connect(context.Background(), dataDir)
	require.NoError(t, err)
	owner, err := app.New(context.Background(), conn, store)
	if err != nil {
		_ = db.ReleaseConn(conn)
	}
	require.NoError(t, err)
	t.Cleanup(owner.Shutdown)
	ctx := context.Background()
	sess, err := owner.BatchCLISession(ctx, "")
	require.NoError(t, err)
	owner.Permissions.AutoApproveSession(sess.ID)
	release, gateLeaf := newSentinelGateLeaf(t)
	// Release the sentinel even on early assertion failure so no orphan
	// process can outlive the test and hold its working directory open on
	// Windows through the TempDir cleanup (recoveryJobCommand rationale).
	t.Cleanup(func() {
		if err := os.WriteFile(release, nil, 0o644); err != nil {
			t.Logf("release sentinel write failed: %v", err)
		}
	})
	leaf := jobbatch.Spec{Task: &jobbatch.TaskSpec{Payload: []byte(`{"tool":"view","input":{"path":"x"}}`)}}
	root, err := owner.BatchSubmit(ctx, sess.ID, jobbatch.Spec{Batch: &jobbatch.BatchSpec{Mode: jobbatch.ModeParallel, Items: []jobbatch.Spec{{Batch: &jobbatch.BatchSpec{Mode: jobbatch.ModeSequential, Items: []jobbatch.Spec{gateLeaf}}}, gateLeaf}}})
	require.NoError(t, err)
	fac, err := owner.BatchCLIStore()
	require.NoError(t, err)
	// Stored-tree reads only: Store.Read snapshots the persisted nodes without
	// reading any output, unlike BatchResult, whose per-task CLIOutput loop can
	// block until a gated leaf completes.
	snapshotNodes := func(t *testing.T, rootID string) []db.BatchNode {
		t.Helper()
		snap, err := fac.Store.Read(ctx, sess.ID, rootID)
		require.NoError(t, err)
		return snap.Nodes
	}
	nodeState := func(t *testing.T, rootID, nodeID string) db.BatchNode {
		t.Helper()
		for _, node := range snapshotNodes(t, rootID) {
			if node.NodeID == nodeID {
				return node
			}
		}
		t.Fatalf("node %s not found in stored tree", nodeID)
		return db.BatchNode{}
	}
	awaitState := func(t *testing.T, rootID, nodeID, want string) db.BatchNode {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for {
			node := nodeState(t, rootID, nodeID)
			if node.State == want {
				return node
			}
			if time.Now().After(deadline) {
				t.Fatalf("node %s never reached %s (state %s)", nodeID, want, node.State)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	runAdd := func(t *testing.T, target string) error {
		t.Helper()
		cmd := NewBatchCmd()
		cmd.SetArgs([]string{"add", target, "--spec", "-"})
		cmd.SetIn(strings.NewReader(`{"items":[{"tool":"view","input":{"path":"added"}}]}`))
		cmd.SetContext(context.WithValue(ctx, batchCLIAppContextKey{}, owner))
		return cmd.Execute()
	}
	// Live-leaf gate: hold root+".1.1" (nested) and root+".2" (direct) in
	// running on their sentinel-waiting run_command leaves so both parents
	// stay live before any Add is attempted.
	awaitState(t, root, root+".1.1", string(jobbatch.StateRunning))
	awaitState(t, root, root+".2", string(jobbatch.StateRunning))
	targets := []struct {
		name, id, parentID, childID string
		childOrdinal                int64
	}{
		{"nested parent", root + ".1", root + ".1", root + ".1.2", 2},
		{"root", root, root, root + ".3", 3},
	}
	for _, target := range targets {
		t.Run(target.name, func(t *testing.T) {
			before := snapshotNodes(t, root)
			require.NoError(t, runAdd(t, target.id))
			deadline := time.Now().Add(30 * time.Second)
			var added db.BatchNode
			for {
				nodes := snapshotNodes(t, root)
				if len(nodes) == len(before)+1 {
					for _, node := range nodes {
						if node.NodeID == target.childID {
							added = node
						}
					}
					if added.NodeID != "" {
						break
					}
				}
				if time.Now().After(deadline) {
					t.Fatalf("add under %s never materialized exactly one node %s", target.id, target.childID)
				}
				time.Sleep(20 * time.Millisecond)
			}
			// Inspect the persisted child: exact parent, kind, ordinal, and +1 node.
			require.True(t, added.ParentID.Valid)
			require.Equal(t, target.parentID, added.ParentID.String)
			require.Equal(t, "task", added.Kind)
			require.Equal(t, target.childOrdinal, added.Ordinal,
				"appended child %s must take the next ordinal under %s", target.childID, target.parentID)
			parent := nodeState(t, root, target.parentID)
			require.Contains(t, []string{string(jobbatch.StateRunning), string(jobbatch.StateStarting)}, parent.State,
				"parent %s must remain live", target.parentID)
			ids := map[string]bool{}
			for _, node := range before {
				ids[node.NodeID] = true
			}
			for _, id := range []string{root, root + ".1", root + ".1.1", root + ".2"} {
				require.Contains(t, ids, id, "preexisting nodes must be untouched")
			}
		})
	}
	// All gated refusals run while the gate still holds the tree still.
	afterBoth := snapshotNodes(t, root)
	// Leaf target: resolves but is refused as an append point; snapshot
	// immediately before and after via stored Store.Read (no output reads):
	// the node count and the child ID set must be byte-identical.
	beforeLeaf := snapshotNodes(t, root)
	leafErr := runAdd(t, root+".1.1")
	require.Error(t, leafErr)
	require.ErrorIs(t, leafErr, jobbatch.ErrUnsupported)
	require.NotErrorIs(t, leafErr, sql.ErrNoRows)
	afterLeaf := snapshotNodes(t, root)
	require.Len(t, afterLeaf, len(beforeLeaf), "refused leaf add must not change the node count")
	beforeLeafIDs := map[string]bool{}
	for _, node := range beforeLeaf {
		beforeLeafIDs[node.NodeID] = true
	}
	for _, node := range afterLeaf {
		require.Contains(t, beforeLeafIDs, node.NodeID, "refused leaf add must not introduce child IDs")
	}
	// Unknown target: typed lookup failure.
	require.ErrorIs(t, runAdd(t, "missing-batch-node"), sql.ErrNoRows)
	// Another process (no owner in context): point the command's --data-dir at
	// the fixture's owner data directory (ensureRootFlagStandIns, as the other
	// queuecmd tests do) so the identity lookup succeeds and the exact
	// owner-process-only refusal is asserted instead of a lookup error.
	cmd := NewBatchCmd()
	// The flag is read by the add subcommand: set it there (a local flag of the
	// parent is not inherited by a child).
	addCmd, _, findErr := cmd.Find([]string{"add"})
	require.NoError(t, findErr)
	ensureRootFlagStandIns(addCmd, dataDir)
	cmd.SetArgs([]string{"add", root, "--spec", "-"})
	cmd.SetIn(strings.NewReader(`{"items":[{"tool":"view","input":{"path":"added"}}]}`))
	cmd.SetContext(ctx)
	require.EqualError(t, cmd.Execute(), "batch add is owner-process-only; use 'rush batch stop' for cross-process control")
	require.Len(t, snapshotNodes(t, root), len(afterBoth), "failed adds must not change the tree")
	// A foreign-owner refusal through Cobra needs a second App runtime over the
	// same data directory; the process-wide MCP application owner is exclusive,
	// so a second App cannot be created in this process ("application owner is
	// already active"). That case stays covered only by the owner-process guards
	// of appbatch.BatchAdd (host and CLI-owner checks) and is an OPEN gap.
	// Release the gate and await settlement (idempotent; cleanup re-runs it
	// on failure paths before the settled-root case needs a free executor).
	var settleOnce sync.Once
	settle := func() {
		settleOnce.Do(func() {
			if err := os.WriteFile(release, nil, 0o644); err != nil {
				t.Logf("release sentinel write failed: %v", err)
			}
			waitCtx, waitCancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer waitCancel()
			if _, err := owner.BatchWait(waitCtx, sess.ID, root); err != nil {
				t.Logf("gated root %s did not settle after gate release: %v", root, err)
			}
		})
	}
	t.Cleanup(settle)
	settle()
	require.NoError(t, owner.BatchRelease(ctx, sess.ID, root))
	// Settled root: a separate root in the same app is submitted, awaited to a
	// terminal state, then targeted by add; the refusal is ErrTerminal and the
	// persisted tree is unchanged.
	settledRoot, err := owner.BatchSubmit(ctx, sess.ID, jobbatch.Spec{Batch: &jobbatch.BatchSpec{Mode: jobbatch.ModeParallel, Items: []jobbatch.Spec{leaf}}})
	require.NoError(t, err)
	waitCtx, waitCancel := context.WithTimeout(ctx, 30*time.Second)
	_, waitErr := owner.BatchWait(waitCtx, sess.ID, settledRoot)
	waitCancel()
	require.NoError(t, waitErr)
	beforeSettled := snapshotNodes(t, settledRoot)
	cmd = NewBatchCmd()
	cmd.SetArgs([]string{"add", settledRoot, "--spec", "-"})
	cmd.SetIn(strings.NewReader(`{"items":[{"tool":"view","input":{"path":"added"}}]}`))
	cmd.SetContext(context.WithValue(ctx, batchCLIAppContextKey{}, owner))
	settledErr := cmd.Execute()
	require.ErrorIs(t, settledErr, jobbatch.ErrTerminal)
	require.Len(t, snapshotNodes(t, settledRoot), len(beforeSettled), "terminal add must not mutate the tree")
	_ = owner.BatchRelease(ctx, sess.ID, settledRoot)
}

func TestBatchCLIShowIncompleteTreeRefusesTerminalShape(t *testing.T) {
	identity := session.BatchCLIIdentity{Owner: "owner", Host: "host", Root: "root", Runner: "runner"}
	terminal := session.BatchLiveNode{NodeID: "root", Kind: "batch", State: "completed"}
	cases := []struct {
		name  string
		level session.BatchLevelResult
	}{
		{name: "incomplete terminal-looking tree", level: session.BatchLevelResult{Node: terminal, Subtree: []session.BatchLiveNode{terminal}, Complete: false}},
		{name: "failed fetch", level: session.BatchLevelResult{Err: errors.New("source unavailable"), Node: terminal, Subtree: []session.BatchLiveNode{terminal}}},
		{name: "completed state without complete snapshot", level: session.BatchLevelResult{Node: terminal, Subtree: []session.BatchLiveNode{terminal}, Complete: false}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := renderBatchShow(identity, tc.level)
			require.EqualError(t, err, "batch tree is incomplete or host status unknown")
			require.Equal(t, batchShowTree{}, got)
		})
	}
}

func TestBatchSpecParsesJSONAndKtavFilesAndStdin(t *testing.T) {
	ktav := "mode: parallel\nitems: [\n    {\n        tool: view\n        input: {\n            path: x\n        }\n    }\n]\n"
	jsonInput := `{"mode":"parallel","items":[{"tool":"view","input":{"path":"x"}}]}`
	jsonTree, err := ktavcodec.ParseJSONLossless([]byte(jsonInput))
	require.NoError(t, err)
	ktavTree, err := ktavcodec.DecodeKtav([]byte(ktav))
	require.NoError(t, err)
	require.NoError(t, ktavcodec.Equivalent(jsonTree, ktavTree))
	write := func(dir, name, body string) string {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
		return path
	}
	dir := t.TempDir()
	for _, tc := range []struct {
		name, filename, body string
		stdin                bool
	}{
		{"json file", "spec.json", jsonInput, false},
		{"ktav file", "spec.ktav", ktav, false},
		{"json stdin", "-", jsonInput, true},
		{"ktav stdin", "-", ktav, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := tc.filename
			if !tc.stdin {
				name = write(dir, tc.filename, tc.body)
			}
			cmd := &cobra.Command{}
			cmd.Flags().String("spec", name, "")
			if tc.stdin {
				cmd.SetIn(strings.NewReader(tc.body))
			}
			spec, err := parseBatchSpec(cmd)
			require.NoError(t, err)
			require.NotNil(t, spec.Batch)
			require.Len(t, spec.Batch.Items, 1)
			require.NotNil(t, spec.Batch.Items[0].Task)
			require.JSONEq(t, `{"tool":"view","input":{"path":"x"}}`, string(spec.Batch.Items[0].Task.Payload))
		})
	}
}

// TestBatchSpecPreservesScalarLookingStringsAndExactPayloadBytes characterizes
// the legacy CLI wire format for JSON and Ktav external specs, including a
// nested batch. Expected payloads are literal wire bytes, not runtime output.
func TestBatchSpecPreservesScalarLookingStringsAndExactPayloadBytes(t *testing.T) {
	fixtures := filepath.Join("testdata", "legacy_batch")
	jsonInput, err := os.ReadFile(filepath.Join(fixtures, "external.json"))
	require.NoError(t, err)
	ktavInput, err := os.ReadFile(filepath.Join(fixtures, "external.ktav"))
	require.NoError(t, err)

	// JSON keeps the source key order; Ktav decoding sorts the input keys.
	const jsonTopPayload = `{"tool":"view","input":{"path":"x","count":"007","hex":"0x1f","flag":"true"}}`
	const jsonNestedPayload = `{"tool":"edit","input":{"path":"nested","count":"008"}}`
	const ktavTopPayload = `{"tool":"view","input":{"count":"007","flag":"true","hex":"0x1f","path":"x"}}`
	const ktavNestedPayload = `{"tool":"edit","input":{"count":"008","path":"nested"}}`

	for _, tc := range []struct {
		name, top, nested string
		body              []byte
	}{
		{"json", jsonTopPayload, jsonNestedPayload, jsonInput},
		{"ktav", ktavTopPayload, ktavNestedPayload, ktavInput},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, input := range []struct {
				name  string
				stdin bool
			}{
				{"file", false},
				{"stdin", true},
			} {
				t.Run(input.name, func(t *testing.T) {
					name := "-"
					if !input.stdin {
						name = filepath.Join(t.TempDir(), "external."+tc.name)
						require.NoError(t, os.WriteFile(name, tc.body, 0o600))
					}
					cmd := &cobra.Command{}
					cmd.Flags().String("spec", name, "")
					if input.stdin {
						cmd.SetIn(strings.NewReader(string(tc.body)))
					}
					spec, err := parseBatchSpec(cmd)
					require.NoError(t, err)
					require.NotNil(t, spec.Batch)
					require.Len(t, spec.Batch.Items, 2)
					require.NotNil(t, spec.Batch.Items[0].Task)
					require.Equal(t, tc.top, string(spec.Batch.Items[0].Task.Payload))
					nested := spec.Batch.Items[1].Batch
					require.NotNil(t, nested)
					require.Len(t, nested.Items, 1)
					require.NotNil(t, nested.Items[0].Task)
					require.Equal(t, tc.nested, string(nested.Items[0].Task.Payload))
				})
			}
		})
	}
}

func TestBatchSpecStdinDetectsKtavCommentsQuotedKeysAndRootObject(t *testing.T) {
	for _, raw := range []string{
		"## leading comment\nmode: parallel\nitems: [{tool: view, input: {path: x}}]\n",
		`"mode": parallel` + "\n" + `"items": [{"tool": view, "input": {"path": x}}]` + "\n",
		"{ mode: parallel, items: [{ tool: view, input: { path: x } }] }\n",
	} {
		cmd := &cobra.Command{}
		cmd.Flags().String("spec", "-", "")
		cmd.SetIn(strings.NewReader(raw))
		spec, err := parseBatchSpec(cmd)
		require.NoError(t, err, raw)
		require.NotNil(t, spec.Batch, raw)
		require.Len(t, spec.Batch.Items, 1, raw)
		require.NotNil(t, spec.Batch.Items[0].Task, raw)
	}
}

func TestBatchSpecRejectsMalformedKtavFileAndStdin(t *testing.T) {
	for _, tc := range []struct{ name, spec, body string }{
		{"file", "bad.ktav", "mode: [oops\n"},
		{"stdin", "-", "mode: [oops\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := tc.spec
			if name != "-" {
				name = filepath.Join(t.TempDir(), name)
				require.NoError(t, os.WriteFile(name, []byte(tc.body), 0o600))
			}
			cmd := &cobra.Command{}
			cmd.Flags().String("spec", name, "")
			if tc.spec == "-" {
				cmd.SetIn(strings.NewReader(tc.body))
			}
			_, err := parseBatchSpec(cmd)
			require.Error(t, err)
			require.Contains(t, strings.ToLower(err.Error()), "ktav decode")
		})
	}
}

func TestBatchSpecRejectsUnknownTrailingAndMixedFields(t *testing.T) {
	cases := []struct{ name, raw, contains string }{{"unknown", `{"mode":"parallel","unknown":1}`, "unknown field"}, {"trailing", `{"tool":"view","input":{}} {}`, "trailing JSON value"}, {"mixed", `{"tool":"view","mode":"parallel"}`, "task and batch fields cannot be mixed"}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := &cobra.Command{}
			cmd.Flags().String("spec", "-", "")
			cmd.SetIn(strings.NewReader(tc.raw))
			_, err := parseBatchSpec(cmd)
			require.ErrorContains(t, err, tc.contains)
		})
	}
}

func TestBatchSpecDefaultsAndNestedValidInput(t *testing.T) {
	cmd := &cobra.Command{}
	cmd.Flags().String("spec", "-", "")
	cmd.SetIn(strings.NewReader(`{"items":[{"tool":"view","input":{"path":"x"}},{"mode":"sequential","items":[{"tool":"edit","input":{}}]}]}`))
	spec, err := parseBatchSpec(cmd)
	require.NoError(t, err)
	require.NotNil(t, spec.Batch)
	require.Equal(t, jobbatch.ModeParallel, spec.Batch.Mode)
	require.Empty(t, spec.Batch.OnFail, "parallel on_fail must stay empty; the engine owns parallel policy")
	require.Equal(t, jobbatch.NotifyAll, spec.Batch.Notify)
	require.Len(t, spec.Batch.Items, 2)
	require.NotNil(t, spec.Batch.Items[1].Batch)
	require.Equal(t, jobbatch.ModeSequential, spec.Batch.Items[1].Batch.Mode)
	require.Equal(t, jobbatch.OnFailStop, spec.Batch.Items[1].Batch.OnFail, "sequential on_fail defaults to stop")
	for i := range spec.Batch.Items {
		if spec.Batch.Items[i].Task != nil {
			spec.Batch.Items[i].Task.Kind = "test"
		}
		if spec.Batch.Items[i].Batch != nil {
			for j := range spec.Batch.Items[i].Batch.Items {
				if spec.Batch.Items[i].Batch.Items[j].Task == nil {
					t.Fatal("test fixture expected a nested leaf task")
				}
				spec.Batch.Items[i].Batch.Items[j].Task.Kind = "test"
			}
		}
	}
	engine, err := jobbatch.NewEngine(jobbatch.Limits{MaxConcurrent: 2, MaxDepth: 8, MaxNodes: 16})
	require.NoError(t, err)
	transition, err := engine.Apply(jobbatch.Event{Type: jobbatch.EventSubmit, Root: "parsed-cli-root", Spec: spec})
	require.NoError(t, err)
	require.Len(t, transition.Changed, 4)
}

func TestBatchSpecRejectsParallelOnFailIncludingNested(t *testing.T) {
	for _, raw := range []string{
		`{"mode":"parallel","on_fail":"stop","items":[{"tool":"view","input":{}}]}`,
		`{"items":[{"mode":"parallel","on_fail":"continue","items":[{"tool":"view","input":{}}]}]}`,
	} {
		cmd := &cobra.Command{}
		cmd.Flags().String("spec", "-", "")
		cmd.SetIn(strings.NewReader(raw))
		_, err := parseBatchSpec(cmd)
		require.ErrorContains(t, err, "on_fail is only valid for sequential batches")
	}
}

func TestBatchSpecSequentialExplicitOnFailValues(t *testing.T) {
	for _, onFail := range []string{"stop", "continue"} {
		cmd := &cobra.Command{}
		cmd.Flags().String("spec", "-", "")
		cmd.SetIn(strings.NewReader(fmt.Sprintf(`{"mode":"sequential","on_fail":%q,"items":[{"tool":"view","input":{}}]}`, onFail)))
		spec, err := parseBatchSpec(cmd)
		require.NoError(t, err)
		require.Equal(t, jobbatch.OnFail(onFail), spec.Batch.OnFail)
	}
}

// TestBatchRunCommandExecuteReportsOutputStatusPerLeaf drives the real Cobra
// Execute path of `rush batch run --json` (#277 FIX-CLI-OUT) with a tiny real
// batch of two run_command leaves (a silent success and a loud one), the same
// non-gating provider stub fixture as
// TestBatchAddNestedParentCommandAppendsUnderResolvedTarget. It proves the
// emitted JSON marks both leaves output_status=available (including the
// successful zero-byte read), carries the loud leaf's captured bytes, and
// never renders output_status as a text suffix. The second Execute omits
// --json and proves the text path keeps the legacy leaf-line shape for
// available leaves.
func TestBatchRunCommandExecuteReportsOutputStatusPerLeaf(t *testing.T) {
	dataDir := filepath.Join(isolateConfigEnvForTests(t), "owner-data")
	require.NoError(t, os.MkdirAll(dataDir, 0o755))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	store, err := config.Init(dataDir, dataDir, false)
	require.NoError(t, err)
	store.Config().Providers.Set("openaicompat", config.ProviderConfig{ID: "openaicompat", Type: openaicompat.Name, BaseURL: srv.URL, APIKey: "probe", Models: []catwalk.Model{{ID: "probe", Name: "probe", ContextWindow: 200000, DefaultMaxTokens: 1000}}})
	store.SetSelectedModelRuntime(config.SelectedModelTypeSmart, config.SelectedModel{Provider: "openaicompat", Model: "probe"})
	store.SetSelectedModelRuntime(config.SelectedModelTypeFast, config.SelectedModel{Provider: "openaicompat", Model: "probe"})
	store.SetupAgents()
	conn, err := db.Connect(context.Background(), dataDir)
	require.NoError(t, err)
	owner, err := app.New(context.Background(), conn, store)
	if err != nil {
		_ = db.ReleaseConn(conn)
	}
	require.NoError(t, err)
	t.Cleanup(owner.Shutdown)

	echoProgram, echoArgs := "sh", []string{"-c", "echo cliready"}
	silentProgram, silentArgs := "sh", []string{"-c", "exit 0"}
	if runtime.GOOS == "windows" {
		echoProgram, echoArgs = "cmd", []string{"/c", "echo", "cliready"}
		silentProgram, silentArgs = "cmd", []string{"/c", "exit", "0"}
	}
	items := []map[string]any{
		{"tool": "run_command", "input": map[string]any{"program": silentProgram, "args": silentArgs}},
		{"tool": "run_command", "input": map[string]any{"program": echoProgram, "args": echoArgs}},
	}
	specBytes, err := json.Marshal(map[string]any{"mode": "parallel", "items": items})
	require.NoError(t, err)

	var jsonOut bytes.Buffer
	runCmd := queueChild(t, NewBatchCmd(), "run")
	ensureRootFlagStandIns(runCmd, dataDir)
	runCmd.SetOut(&jsonOut)
	runCmd.SetIn(bytes.NewBuffer(specBytes))
	require.NoError(t, runCmd.Execute())

	var result batchRunResult
	require.NoError(t, json.Unmarshal(jsonOut.Bytes(), &result))
	require.NotEmpty(t, result.RootID)
	require.Len(t, result.Leaves, 2)
	for _, leaf := range result.Leaves {
		require.Equal(t, "completed", leaf.State, "leaf %s must complete", leaf.NodeID)
		require.Equal(t, appbatch.BatchOutputAvailable, leaf.OutputStatus, "leaf %s: a completed leaf's read is available, including a zero-byte read", leaf.NodeID)
	}
	loudCount, silentCount := 0, 0
	var loudLeaf *batchRunLeafResult
	for i := range result.Leaves {
		leaf := result.Leaves[i]
		if strings.Contains(leaf.Output, "cliready") {
			loudCount++
			loudLeaf = &result.Leaves[i]
		} else {
			silentCount++
			require.Empty(t, leaf.Output, "leaf %s: the silent leaf's zero-byte read stays empty", leaf.NodeID)
		}
	}
	require.Equal(t, 1, loudCount, "exactly one loud leaf carries the captured bytes (found by output, not parallel order)")
	require.Equal(t, 1, silentCount, "exactly one silent leaf")
	require.NotNil(t, loudLeaf)
	require.NotContains(t, jsonOut.String(), " output_status=", "JSON emits output_status only as a field, never a text suffix")

	var textOut bytes.Buffer
	textCmd := queueChild(t, NewBatchCmd(), "run")
	ensureRootFlagStandIns(textCmd, dataDir)
	textCmd.SetOut(&textOut)
	textCmd.SetIn(bytes.NewBuffer(specBytes))
	require.NoError(t, textCmd.Execute())
	lines := strings.Split(strings.TrimRight(textOut.String(), "\r\n"), "\n")
	require.Len(t, lines, 3, "header line plus one line per leaf")
	require.Contains(t, lines[0], "batch ", "the header names the root and state")
	for _, line := range lines[1:] {
		require.Regexp(t, `^[^ ]+ completed code=\S* summary=\S* output=\S*$`, line, "available text lines keep the exact legacy shape without an output_status suffix: %q", line)
	}
}
