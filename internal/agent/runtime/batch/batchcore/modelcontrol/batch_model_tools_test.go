package modelcontrol

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"charm.land/fantasy"
	toolwrap "github.com/PHPCraftdream/rush/internal/agent/runtime/policy/toolwrap"
	"github.com/PHPCraftdream/rush/internal/agent/tools"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/session/batch/sessionbatch"
	"github.com/PHPCraftdream/rush/internal/session/jobbatch"
	coresession "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/db"
)

func TestBuildSpecCarriesPathAndInheritedDepth(t *testing.T) {
	rootCap, nestedCap := 3, 1
	raw := Spec{Mode: "parallel", MaxAgentDepth: &rootCap, Items: []Item{
		{Tool: "one"},
		{Batch: &Spec{Mode: "sequential", MaxAgentDepth: &nestedCap, Items: []Item{{Tool: "two"}}}},
	}}
	type leaf struct {
		tool, path string
		depth      int
	}
	var leaves []leaf
	spec, err := BuildSpec(raw, 4, SpecDeps{
		HasRegistry: true, MaxDepth: 8, MaxNodes: 16,
		Measure: func([]jobbatch.Spec) (int, int, error) { return 1, 1, nil },
		BuildLeaf: func(item Item, path string, depth int) (*jobbatch.TaskSpec, error) {
			leaves = append(leaves, leaf{item.Tool, path, depth})
			return &jobbatch.TaskSpec{}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := []leaf{{"one", "0", 3}, {"two", "1.0", 1}}; !reflect.DeepEqual(leaves, want) {
		t.Fatalf("leaf ports received %v, want %v", leaves, want)
	}
	if spec.Batch.Notify != jobbatch.NotifyAll || spec.Batch.Items[1].Batch.OnFail != jobbatch.OnFailStop {
		t.Fatalf("batch defaults not applied: %+v", spec.Batch)
	}
}

type modelOutputControl struct {
	output                      any
	gotCaller, gotRoot, gotNode string
	gotCursor                   uint64
	status                      any
}

func (*modelOutputControl) Run(context.Context, struct{}, *toolwrap.PolicyLeafRegistry, Spec) (jobbatch.ID, error) {
	return "", nil
}

func (*modelOutputControl) Add(context.Context, string, string, string, struct{}, *toolwrap.PolicyLeafRegistry, []Item) ([]jobbatch.ID, error) {
	return nil, nil
}

func (c *modelOutputControl) StatusNode(context.Context, string, string, string) (any, error) {
	return c.status, nil
}

func (c *modelOutputControl) Output(_ context.Context, caller, root, node string, cursor uint64) (any, error) {
	c.gotCaller, c.gotRoot, c.gotNode, c.gotCursor = caller, root, node, cursor
	return c.output, nil
}

func (*modelOutputControl) Stop(context.Context, string, string, string) (any, error) {
	return nil, nil
}

func TestRegisteredBatchOutputAndStatusResponses(t *testing.T) {
	// RC-G4 /shape revert-check: the FIRST assertion to fail under a
	// response-shape mutation (renamed/added/removed field, changed flag or
	// cursor type) is the exact-literal comparison below — every whole
	// batch_output/batch_status JSON body is pinned verbatim, not just
	// spot-checked fields.
	control := &modelOutputControl{}
	var outputTool, statusTool fantasy.AgentTool
	for _, tool := range NewTools[struct{}](control, nil, nil, false) {
		switch tool.Info().Name {
		case "batch_output":
			outputTool = tool
		case "batch_status":
			statusTool = tool
		}
	}
	if outputTool == nil || statusTool == nil {
		t.Fatal("registered batch output/status tools missing")
	}
	ctx := context.WithValue(context.Background(), tools.SessionIDContextKey, "caller-session")

	tests := []struct {
		name, input, want string
		value             any
		cursor            uint64
	}{
		{
			name: "live", input: `{"root_id":"root","node_id":"task","cursor":4}`,
			// A raw OutputChunk exercises NewTools' compatibility branch. The real
			// Access.Output/LiveOutput cursor path is covered below.
			value: jobbatch.OutputChunk{Data: []byte("live"), Next: 8, Oldest: 4, EOF: true}, cursor: 4,
			want: `{"data":"live","eof":true,"next_cursor":8,"oldest_cursor":4,"output_status":"available","retained_bytes":8,"total_bytes":8,"truncated":false}`,
		},
		{
			name: "truncated", input: `{"root_id":"root","node_id":"task","cursor":4}`,
			value: cachedBatchOutput(jobbatch.OutputChunk{Data: []byte("tail"), Next: 12, Oldest: 8}, 12, 4, true), cursor: 4,
			want: `{"data":"tail","eof":false,"next_cursor":12,"oldest_cursor":8,"output_status":"output_truncated","retained_bytes":4,"total_bytes":12,"truncated":true}`,
		},
		{
			name: "expired", input: `{"root_id":"root","node_id":"task","cursor":9}`,
			value: expiredBatchOutput(9), cursor: 9,
			want: `{"data":"","eof":true,"next_cursor":9,"oldest_cursor":0,"output_status":"output_expired","reason":"expired_or_evicted","retained_bytes":0,"total_bytes":0,"truncated":false}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			control.output = tt.value
			resp, err := outputTool.Run(ctx, fantasy.ToolCall{Name: "batch_output", Input: tt.input})
			if err != nil {
				t.Fatal(err)
			}
			if resp.IsError || string(resp.Content) != tt.want {
				t.Fatalf("output response = %#v, want literal %s", resp, tt.want)
			}
			if control.gotCaller != "caller-session" || control.gotRoot != "root" || control.gotNode != "task" || control.gotCursor != tt.cursor {
				t.Fatalf("Output arguments = (%q, %q, %q, %d)", control.gotCaller, control.gotRoot, control.gotNode, control.gotCursor)
			}
		})
	}
	control.status = map[string]any{"root_id": "root", "state": "running", "terminal": false, "complete": true}
	resp, err := statusTool.Run(ctx, fantasy.ToolCall{Name: "batch_status", Input: `{"root_id":"root"}`})
	if err != nil {
		t.Fatal(err)
	}
	const wantStatus = `{"complete":true,"root_id":"root","state":"running","terminal":false}`
	if resp.IsError || string(resp.Content) != wantStatus {
		t.Fatalf("status response = %#v, want literal %s", resp, wantStatus)
	}
}

func TestRegisteredBatchOutputUsesAccessLiveOutputCursors(t *testing.T) {
	const caller, root, node = "caller-session", "root", "task"
	store := modelOutputStore{snapshot: sessionbatch.BatchSnapshot{
		Root: db.BatchNode{RootID: root, HostID: "host", Kind: "batch", OwnerSessionID: caller},
		Nodes: []db.BatchNode{
			{NodeID: root, RootID: root, Kind: "batch"},
			{NodeID: node, RootID: root, Kind: "task", ParentID: sql.NullString{String: root, Valid: true}},
		},
	}}
	runner := &modelOutputRunner{}
	access := NewAccess(store, nil, modelOutputSessions{}, runner, nil, "host", "runner")
	control := &accessOutputControl{access: &access}
	var outputTool fantasy.AgentTool
	for _, tool := range NewTools[struct{}](control, nil, nil, false) {
		if tool.Info().Name == "batch_output" {
			outputTool = tool
			break
		}
	}
	if outputTool == nil {
		t.Fatal("registered batch output tool missing")
	}
	ctx := context.WithValue(context.Background(), tools.SessionIDContextKey, caller)

	for _, tc := range []struct {
		name, input, want string
		cursor            uint64
	}{
		{"first", `{"root_id":"root","node_id":"task","cursor":0}`, `{"data":"abcd","eof":false,"next_cursor":4,"oldest_cursor":0,"output_status":"available","retained_bytes":4,"total_bytes":4,"truncated":false}`, 0},
		{"second", `{"root_id":"root","node_id":"task","cursor":4}`, `{"data":"efgh","eof":true,"next_cursor":8,"oldest_cursor":0,"output_status":"available","retained_bytes":8,"total_bytes":8,"truncated":false}`, 4},
		{"old-cursor-truncated", `{"root_id":"root","node_id":"task","cursor":2}`, `{"data":"efgh","eof":true,"next_cursor":8,"oldest_cursor":4,"output_status":"output_truncated","retained_bytes":4,"total_bytes":8,"truncated":true}`, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := outputTool.Run(ctx, fantasy.ToolCall{Name: "batch_output", Input: tc.input})
			if err != nil {
				t.Fatal(err)
			}
			if resp.IsError || string(resp.Content) != tc.want {
				t.Fatalf("output response = %#v, want literal %s", resp, tc.want)
			}
			if got := runner.cursors[len(runner.cursors)-1]; got != tc.cursor {
				t.Fatalf("runner cursor = %d, want %d", got, tc.cursor)
			}
		})
	}
	if want := []uint64{0, 4, 2}; !reflect.DeepEqual(runner.cursors, want) {
		t.Fatalf("runner cursors = %v, want %v", runner.cursors, want)
	}
}

type modelOutputStore struct{ snapshot sessionbatch.BatchSnapshot }

func (s modelOutputStore) Read(context.Context, string, string) (sessionbatch.BatchSnapshot, error) {
	return s.snapshot, nil
}

func (modelOutputStore) LiveRootsForHost(context.Context, string) ([]db.BatchNode, error) {
	return nil, nil
}

func (modelOutputStore) CreateControl(context.Context, string, string, string, string) (db.BatchControlRequest, error) {
	return db.BatchControlRequest{}, nil
}

func (modelOutputStore) AnswerControl(context.Context, db.AnswerBatchControlRequestParams) error {
	return nil
}

type modelOutputSessions struct{}

func (modelOutputSessions) Get(context.Context, string) (coresession.Session, error) {
	return coresession.Session{}, nil
}

type modelOutputRunner struct{ cursors []uint64 }

func (*modelOutputRunner) Snapshot(context.Context, jobbatch.ID) (jobbatch.BatchView, error) {
	return jobbatch.BatchView{}, nil
}

func (r *modelOutputRunner) Output(_ context.Context, _ jobbatch.ID, cursor uint64) (jobbatch.OutputChunk, error) {
	r.cursors = append(r.cursors, cursor)
	switch cursor {
	case 0:
		return jobbatch.OutputChunk{Data: []byte("abcd"), Next: 4, Oldest: 0}, nil
	case 4:
		return jobbatch.OutputChunk{Data: []byte("efgh"), Next: 8, Oldest: 0, EOF: true}, nil
	case 2:
		return jobbatch.OutputChunk{Data: []byte("efgh"), Next: 8, Oldest: 4, EOF: true, Truncated: true}, nil
	default:
		return jobbatch.OutputChunk{}, nil
	}
}
func (*modelOutputRunner) Stop(context.Context, jobbatch.ID) error { return nil }

type accessOutputControl struct{ access *Access }

func (*accessOutputControl) Run(context.Context, struct{}, *toolwrap.PolicyLeafRegistry, Spec) (jobbatch.ID, error) {
	return "", nil
}

func (*accessOutputControl) Add(context.Context, string, string, string, struct{}, *toolwrap.PolicyLeafRegistry, []Item) ([]jobbatch.ID, error) {
	return nil, nil
}

func (*accessOutputControl) StatusNode(context.Context, string, string, string) (any, error) {
	return nil, nil
}

func (c *accessOutputControl) Output(ctx context.Context, caller, root, node string, cursor uint64) (any, error) {
	return c.access.Output(ctx, caller, root, node, cursor)
}

func (*accessOutputControl) Stop(context.Context, string, string, string) (any, error) {
	return nil, nil
}

// ---- Real-runner live output pagination (G4 live/cursor/truncation, lane
// basegaps). The production truncation contract is OutputResponse
// (batch_model_control.go:211–235): a chunk larger than OutputLimit (16 KiB,
// batch_model_tools.go:14) is sliced to the limit, eof forced false, the next
// cursor set to start+limit, and the status labeled output_truncated until a
// continuation at that cursor reaches the end. The fixture below drives that
// path with a REAL jobbatch.Runner (NewRunner, real engine loop) whose leaf
// execution is still running while every read happens — the executor effect
// boundary is a deterministic paging buffer, never a fake store. The test
// boundedly waits (retrying jobbatch.ErrNotStarted, runner_requests.go:273-276)
// until the LEAF is live and asserts the leaf's snapshot state directly.

const livePagingLeafOutputSize = 40000 // > OutputLimit (16384), needs three reads

func livePagingLeafOutput() []byte {
	data := make([]byte, 0, livePagingLeafOutputSize)
	for i := 0; len(data) < livePagingLeafOutputSize; i++ {
		data = append(data, fmt.Sprintf("%06d", i%900000)...)
	}
	return data[:livePagingLeafOutputSize]
}

type livePagingExecutor struct{ data []byte }

func (e *livePagingExecutor) Start(_ context.Context, _ jobbatch.Launch, report func(jobbatch.Result)) (jobbatch.Execution, error) {
	return &livePagingExecution{data: e.data, report: report}, nil
}

// livePagingExecution stays running (never reports) until Stop: the reads
// below all hit the live runner path, not a settled or released one.
type livePagingExecution struct {
	data   []byte
	report func(jobbatch.Result)
}

func (x *livePagingExecution) ReadOutput(_ context.Context, cursor uint64) (jobbatch.OutputChunk, error) {
	total := uint64(len(x.data))
	if cursor > total {
		cursor = total
	}
	return jobbatch.OutputChunk{Data: x.data[cursor:], Next: total, Oldest: 0, EOF: cursor+uint64(len(x.data[cursor:])) >= total}, nil
}

func (x *livePagingExecution) Stop(context.Context) error {
	x.report(jobbatch.Result{State: jobbatch.StateCompleted})
	return nil
}

func decodeBatchOutputResponse(t *testing.T, content string) map[string]any {
	t.Helper()
	var decoded map[string]any
	if err := json.Unmarshal([]byte(content), &decoded); err != nil {
		t.Fatalf("output response is not JSON: %v\n%s", err, content)
	}
	return decoded
}

func TestRealRunnerLiveOutputCursorContinuationPastPageLimit(t *testing.T) {
	const caller, root = "caller-session", "root"
	// The engine derives child node IDs as "<root>.<ordinal>" with ordinals
	// starting at 1 (engine.go: fmt.Sprintf("%s.%d", id, ordinal)); asserted
	// against the snapshot below rather than trusted blindly.
	leaf := root + ".1"
	data := livePagingLeafOutput()
	store := modelOutputStore{snapshot: sessionbatch.BatchSnapshot{
		Root: db.BatchNode{RootID: root, HostID: "host", Kind: "batch", OwnerSessionID: caller},
		Nodes: []db.BatchNode{
			{NodeID: root, RootID: root, Kind: "batch"},
			{NodeID: leaf, RootID: root, Kind: "task", ParentID: sql.NullString{String: root, Valid: true}},
		},
	}}
	runner, err := jobbatch.NewRunner(context.Background(), jobbatch.RunnerConfig{
		Executor:       &livePagingExecutor{data: data},
		Limits:         jobbatch.Limits{MaxConcurrent: 2, MaxDepth: 8, MaxNodes: 16},
		ControlTimeout: time.Second, RecordRetention: 16,
	})
	if err != nil {
		t.Fatal(err)
	}
	closeRunner := func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = runner.Close(closeCtx)
	}
	payload, _ := json.Marshal(map[string]any{"tool": "probe"})
	spec := jobbatch.Spec{Batch: &jobbatch.BatchSpec{Mode: jobbatch.ModeParallel, Notify: jobbatch.NotifyAll, Items: []jobbatch.Spec{
		{Task: &jobbatch.TaskSpec{Kind: "test", Payload: payload}},
	}}}
	batch, err := runner.Submit(context.Background(), jobbatch.SubmitRequest{Root: jobbatch.ID(root), Spec: spec, Ref: "live-paging"})
	if err != nil {
		closeRunner()
		t.Fatal(err)
	}
	t.Cleanup(closeRunner)

	access := NewAccess(store, nil, modelOutputSessions{}, runner, nil, "host", "runner")
	control := &accessOutputControl{access: &access}
	var outputTool fantasy.AgentTool
	for _, tool := range NewTools[struct{}](control, nil, nil, false) {
		if tool.Info().Name == "batch_output" {
			outputTool = tool
			break
		}
	}
	if outputTool == nil {
		t.Fatal("registered batch output tool missing")
	}
	ctx := context.WithValue(context.Background(), tools.SessionIDContextKey, caller)

	// Boundedly wait until the LEAF is live AND its output is readable.
	// runner.Output returns jobbatch.ErrNotStarted (runner_requests.go:273-276)
	// until the engine has admitted the leaf and created its execution handle,
	// so a direct probe retries on that sentinel under a deadline — no
	// unbounded spin — before the tool-driven reads below.
	probeDeadline := time.Now().Add(5 * time.Second)
	for {
		_, probeErr := runner.Output(context.Background(), jobbatch.ID(leaf), 0)
		if probeErr == nil || !errors.Is(probeErr, jobbatch.ErrNotStarted) {
			if probeErr != nil {
				t.Fatalf("leaf output probe failed: %v", probeErr)
			}
			break
		}
		if time.Now().After(probeDeadline) {
			t.Fatal("leaf execution never became live within 5s (ErrNotStarted persisted)")
		}
		time.Sleep(5 * time.Millisecond)
	}
	// Assert the LEAF node — a snapshot descendant — not view.Node (the root
	// batch): the leaf is genuinely running while every read happens.
	view, err := runner.Snapshot(context.Background(), jobbatch.ID(root))
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Descendants) != 1 || view.Descendants[0].ID != jobbatch.ID(leaf) ||
		view.Descendants[0].Kind != jobbatch.KindTask || view.Descendants[0].State != jobbatch.StateRunning {
		t.Fatalf("leaf descendant = %+v (root state %s), want %s as a running task", view.Descendants, view.Node.State, leaf)
	}

	// Each subsequent read uses the ACTUAL next_cursor returned by the prior
	// page, never a hardcoded cursor. Derivation against current production:
	// ReadOutput returns Data=data[cursor:], Next=total(40000), EOF=cursor>=total
	// (so the final page at cursor 32768 carries 7228 bytes with EOF=true);
	// OutputResponse (batch_model_control.go:211-235) slices every chunk to
	// OutputLimit (16384), forcing eof=false and next=start+16384 while bytes
	// remain. Reads run sequentially in one goroutine — no shared maps written
	// from subtests.
	total := uint64(len(data))
	var pages []string
	cursor := uint64(0)
	for page := 0; ; page++ {
		resp, readErr := outputTool.Run(ctx, fantasy.ToolCall{
			Name:  "batch_output",
			Input: fmt.Sprintf(`{"root_id":"root","node_id":%q,"cursor":%d}`, leaf, cursor),
		})
		if readErr != nil {
			t.Fatal(readErr)
		}
		if resp.IsError {
			t.Fatalf("page %d read failed: %s", page, resp.Content)
		}
		got := decodeBatchOutputResponse(t, string(resp.Content))
		start, end, eof, truncated, status := int(cursor), int(cursor)+16384, false, true, "output_truncated"
		if end > int(total) {
			end, eof, truncated, status = int(total), true, false, "available"
		}
		if got["output_status"] != status || got["eof"] != eof || got["truncated"] != truncated {
			t.Fatalf("page %d status/flags = %v/%v/%v, want %s/%v/%v", page, got["output_status"], got["eof"], got["truncated"], status, eof, truncated)
		}
		if got["total_bytes"] != float64(total) || got["oldest_cursor"] != float64(0) {
			t.Fatalf("page %d totals = %v/%v, want total_bytes %d oldest_cursor 0", page, got["total_bytes"], got["oldest_cursor"], total)
		}
		pageBytes, _ := got["data"].(string)
		if pageBytes != string(data[start:end]) {
			t.Fatalf("page %d bytes = %d chars, want data[%d:%d]", page, len(pageBytes), start, end)
		}
		next := uint64(got["next_cursor"].(float64))
		if next != cursor+uint64(len(pageBytes)) {
			t.Fatalf("page %d next_cursor = %d, want cursor %d + page length %d (advance exactly once)", page, next, cursor, len(pageBytes))
		}
		pages = append(pages, pageBytes)
		if eof {
			break
		}
		if page >= 8 {
			t.Fatal("pagination did not terminate within 8 pages")
		}
		cursor = next
	}

	// RC-G4 /bytes revert-check: the assertions below are the first to fail
	// under a pagination mutation that repeats the same slice on every page or
	// stalls/rewinds next_cursor: pages must be pairwise non-repeating, each
	// next_cursor must equal the page's start cursor plus its own byte length,
	// and the pages must join to the exact live leaf output byte-for-byte.
	// UNVERIFIED for the named "named-export vs cursor" variant of /bytes:
	// nothing here distinguishes an export-shaped response from a cursor
	// continuation; only the repeat/stall/rewind mutations are actually caught.
	if strings.Join(pages, "") != string(data) {
		t.Fatalf("joined %d pages = %d bytes, want the exact %d-byte live output", len(pages), len(strings.Join(pages, "")), len(data))
	}
	for i := 1; i < len(pages); i++ {
		if pages[i] == pages[i-1] {
			t.Fatalf("page %d repeats page %d byte-for-byte: next_cursor did not advance", i, i-1)
		}
	}

	// Release the running leaf only after the live reads settled the contract.
	stopCtx, stopCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer stopCancel()
	if err := runner.Stop(stopCtx, jobbatch.ID(leaf)); err != nil {
		t.Fatal(err)
	}
	waitCtx, waitCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer waitCancel()
	if _, err := batch.Wait(waitCtx); err != nil {
		t.Fatal(err)
	}
}

// ---- RC-G1 /stamp revert-check. Production mutation targeted: hoisting the
// live probe (or the InputHash computation) above StampCredentials.
// mutations.go:124-131 stamps credentials, THEN hashes the stamped spec
// (:131) and probes with that hash (:145-148); the comment there states that
// probing the unstamped form misses live retries. The test below drives the
// real Mutations.Run path with a raw generic agent spec and a deterministic
// StampCredentials closure. The FIRST assertion to fail under the mutation is
// the captured-hash comparison: with the probe moved before stamping the
// captured InputHash equals Hash(unstamped generic spec) and the
// `!= unstampedHash` assertion below fails.
// VERIFIED-BY-READING: mutations.go:127 (stamp), :131 (hash), :145 (probe).

func marshalSpecHash(spec jobbatch.Spec) string {
	raw, err := json.Marshal(spec)
	if err != nil {
		panic(err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// cloneSpecDeep returns a JSON round-trip copy of spec. A plain value copy of
// jobbatch.Spec shares the Batch *BatchSpec (and its Items slice / Task
// pointers), so a later in-place stamp would retroactively mutate every
// "snapshot" taken before it. All captured specs in the stamp test go through
// this to stay independent.
func cloneSpecDeep(spec jobbatch.Spec) jobbatch.Spec {
	raw, err := json.Marshal(spec)
	if err != nil {
		panic(err)
	}
	var out jobbatch.Spec
	if err := json.Unmarshal(raw, &out); err != nil {
		panic(err)
	}
	return out
}

type stampProbeRunner struct{ submitted []jobbatch.SubmitRequest }

func (r *stampProbeRunner) Submit(_ context.Context, req jobbatch.SubmitRequest) (jobbatch.ID, error) {
	r.submitted = append(r.submitted, req)
	return req.Root, nil
}

func (*stampProbeRunner) Add(context.Context, jobbatch.AddRequest) ([]jobbatch.ID, error) {
	return nil, nil
}

func TestModelRunProbesHashOfStampedSpecNotUnstampedGeneric(t *testing.T) {
	const callID = "call-7"
	var (
		capturedProbe       sessionbatch.BatchLiveProbe
		leaseMatches        bool
		leaseRoot           string
		leaseDisk, leaseReg string
		delivered           bool
		deliveredRoot       jobbatch.ID
		stampedSeen         []jobbatch.Spec
		unstampedSeen       jobbatch.Spec
		rewriteCallIDs      []string
	)
	build := func(raw Spec, _ struct{}, _ *toolwrap.PolicyLeafRegistry, _ int) (jobbatch.Spec, error) {
		items := make([]jobbatch.Spec, 0, len(raw.Items))
		for _, it := range raw.Items {
			items = append(items, jobbatch.Spec{Task: &jobbatch.TaskSpec{Kind: it.Tool, Payload: append(json.RawMessage(nil), it.Input...)}})
		}
		return jobbatch.Spec{Batch: &jobbatch.BatchSpec{Mode: jobbatch.ModeParallel, Notify: jobbatch.NotifyAll, Items: items}}, nil
	}
	// Deterministic stamp: adds the CallCredentials marker to every agent
	// payload, so the stamped JSON — and therefore its hash — provably differs
	// from the unstamped generic baseline. The captured snapshot is taken AFTER
	// the in-place payload mutation and deep-copied: storing `spec` before the
	// loop would alias the caller's Batch pointer and record the stamped
	// payload anyway, making the snapshot worthless.
	stamp := func(_ context.Context, spec jobbatch.Spec) (jobbatch.Spec, error) {
		for i := range spec.Batch.Items {
			var payload map[string]any
			if err := json.Unmarshal(spec.Batch.Items[i].Task.Payload, &payload); err != nil {
				return jobbatch.Spec{}, err
			}
			payload["call_credentials"] = true
			raw, err := json.Marshal(payload)
			if err != nil {
				return jobbatch.Spec{}, err
			}
			spec.Batch.Items[i].Task.Payload = raw
		}
		stampedSeen = append(stampedSeen, cloneSpecDeep(spec))
		return spec, nil
	}
	reg := toolwrap.NewPolicyToolBuild([]fantasy.AgentTool{
		fantasy.NewAgentTool("agent", "generic agent leaf", func(context.Context, Params, fantasy.ToolCall) (fantasy.ToolResponse, error) {
			return fantasy.NewTextResponse(""), nil
		}),
	}).Leaves
	mutations := Mutations[struct{}]{
		Access: NewAccess(modelOutputStore{}, nil, modelOutputSessions{}, &modelOutputRunner{}, nil, "probe-host", "probe-runner"),
		Runner: &stampProbeRunner{},
		// The Probe seam is a plain function field: Mutations.Run (mutations.go:145)
		// calls whatever closure is configured, and only the production wiring
		// (batch_runtime.go:198 deps.Probe = c.store.BatchProbeLive) reaches the
		// durable store. No real *sql.DB fixture is constructed here — the
		// BatchStore test DB helpers live unexported inside package sessionbatch —
		// so the fake below only proves Run forwards the STAMPED hash and full
		// identity to the seam. It is NOT evidence of a live-store lookup or
		// attach; the store-side BatchProbeLive behavior is pinned by
		// sessionbatch's own tests.
		Probe: func(_ context.Context, p sessionbatch.BatchLiveProbe) (string, bool, error) {
			capturedProbe = p
			return "live-root-42", true, nil
		},
		Deliver: func(_ context.Context, root jobbatch.ID, _ struct{}) (fantasy.ToolResponse, error) {
			delivered, deliveredRoot = true, root
			return fantasy.NewTextResponse("ok"), nil
		},
		Leases: RootLeases{Matches: func(root jobbatch.ID, disk, registry string) bool {
			leaseRoot, leaseDisk, leaseReg, leaseMatches = string(root), disk, registry, true
			return true
		}},
		Invocation: func(struct{}) MutationInvocation {
			return MutationInvocation{
				SessionID: "caller-session", CallID: callID,
				RegistryID: "agent", PolicyRegistryID: "agent", RestrictedToolset: "agent",
				DiskBindingID: "disk-1", AgentDepthSet: true,
			}
		},
		Configure:        func(_ *struct{}, _ int, _ *config.Config) {},
		Validate:         func(*struct{}) error { return nil },
		ParentRoleConfig: func(context.Context) (*config.Config, bool) { return nil, false },
		Build:            build,
		AdmitRoles: func(_ *config.Config, _ *coresession.RoleContract, spec jobbatch.Spec) (jobbatch.Spec, error) {
			return spec, nil
		},
		RewriteLeaf: func(_ *jobbatch.TaskSpec, call string, _ *int) error {
			rewriteCallIDs = append(rewriteCallIDs, call)
			return nil
		},
		ValidateSubmit: func(_ int, spec jobbatch.Spec) error {
			// Pre-stamp (unstamped generic baseline) spec. Deep-copied: Run
			// passes the same *BatchSpec that StampCredentials later mutates in
			// place, so a shallow copy here would alias it and the stored
			// "unstamped" spec would silently become the stamped one.
			unstampedSeen = cloneSpecDeep(spec)
			return nil
		},
		StampCredentials: stamp,
		Hash:             marshalSpecHash,
		RoleUnconfigured: errors.New("role unconfigured"),
		DiskUnavailable:  errors.New("disk unavailable"),
		MissingCallID:    errors.New("missing call id"),
	}
	raw := Spec{Mode: "parallel", Items: []Item{{Tool: "agent", Input: json.RawMessage(`{"prompt":"hi"}`)}}}

	root, err := mutations.Run(context.Background(), struct{}{}, reg, raw)
	if err != nil {
		t.Fatal(err)
	}
	if root != "live-root-42" || !delivered || deliveredRoot != "live-root-42" {
		t.Fatalf("attached root/delivery = %q/%v/%q, want live-root-42 twice", root, delivered, deliveredRoot)
	}
	if capturedProbe.ToolCallID != callID || capturedProbe.Owner != "caller-session" ||
		capturedProbe.Host != "probe-host" || capturedProbe.RunnerID != "probe-runner" {
		t.Fatalf("probe identity = %+v, want tool call %s on owner caller-session host probe-host runner probe-runner", capturedProbe, callID)
	}
	if len(stampedSeen) != 1 {
		t.Fatalf("StampCredentials invocations = %d, want 1", len(stampedSeen))
	}
	stampedHash := marshalSpecHash(stampedSeen[0])
	// FIRST assertion to fail under the probe-before-stamp mutation:
	if capturedProbe.InputHash != stampedHash {
		t.Fatalf("probe InputHash = %s, want Hash(stamped spec) = %s", capturedProbe.InputHash, stampedHash)
	}
	unstampedHash := marshalSpecHash(unstampedSeen)
	if capturedProbe.InputHash == unstampedHash {
		t.Fatalf("probe hash equals the UNSTAMPED generic baseline (%s): credentials were not stamped before hashing/probing", unstampedHash)
	}
	if stampedHash == unstampedHash {
		t.Fatalf("stamping did not change the submitted spec; the deterministic stamp closure is broken")
	}
	if !strings.Contains(string(stampedSeen[0].Batch.Items[0].Task.Payload), "call_credentials") {
		t.Fatalf("stamped payload missing credential marker: %s", stampedSeen[0].Batch.Items[0].Task.Payload)
	}
	if !leaseMatches || leaseRoot != "live-root-42" || leaseDisk != "disk-1" || leaseReg != "agent" {
		t.Fatalf("lease check = %v with (%q, %q, %q), want true for (live-root-42, disk-1, agent)", leaseMatches, leaseRoot, leaseDisk, leaseReg)
	}
	if len(rewriteCallIDs) != 1 || rewriteCallIDs[0] != "call-7-run-0" {
		// assignModelBatchCallIDs (spec.go:112-128) appends the zero-based item
		// index at each batch nesting: root batch, path "run", first item is a
		// leaf → "call-7" + "-run" + "-0".
		t.Fatalf("rewritten call IDs = %v, want exactly [call-7-run-0] (spec.go appends the zero-based item index: root leaf = <call>-run-0)", rewriteCallIDs)
	}
}

// ---- RC-G1 /logic revert-check: UNVERIFIED. The plan names the RC-G1 /logic
// mutation as "omit changed member from model hash" (docs/plans/
// 2026-12-07-batch-joint-plan.md G1 LegacyWireAndHash revert-checks; L:233):
// dropping a changed logic member (expression / edge / axis row / root input)
// from the model hash so a changed plan re-attaches instead of conflicting.
// The test below does NOT exercise that mutation path: it proves only that
// assignModelBatchCallIDs (spec.go:112-128) assigns the same trusted call IDs
// across identical submissions — a determinism regression guard for retry
// attach (mutations.go live-probe reservation), useful in its own right. A
// mutant omitting a changed member from the hash input passes every assertion
// here untouched, because the test never hashes a spec nor takes the
// probe-hit/probe-conflict decision. This is a documentation/labeling issue
// only: the test is kept, but it must not be cited as evidence for /logic.
// UNVERIFIED for the named /logic mutation — retained as a determinism guard.
// VERIFIED-BY-READING: spec.go:112-128 (index appended per batch nesting),
// mutations.go:118 (base = CallID, path = "run"), plan L:233.

func TestBatchModelCallIDRewriteIsDeterministicAcrossSubmissions(t *testing.T) {
	build := func() jobbatch.Spec {
		return jobbatch.Spec{Batch: &jobbatch.BatchSpec{Mode: jobbatch.ModeParallel, Notify: jobbatch.NotifyAll, Items: []jobbatch.Spec{
			{Task: &jobbatch.TaskSpec{Kind: "agent"}},
			{Batch: &jobbatch.BatchSpec{Mode: jobbatch.ModeParallel, Items: []jobbatch.Spec{
				{Task: &jobbatch.TaskSpec{Kind: "agent"}},
			}}},
		}}}
	}
	collect := func(ids *[]string) RewriteLeaf {
		return func(task *jobbatch.TaskSpec, callID string, _ *int) error {
			task.Kind = callID
			*ids = append(*ids, callID)
			return nil
		}
	}
	var first []string
	spec := build()
	if err := assignModelBatchCallIDs(&spec, "call-7", "run", collect(&first)); err != nil {
		t.Fatal(err)
	}
	// spec.go:112-128: the root spec is a batch, so recursion descends with
	// path "run-%d" per item; each TASK leaf gets "<base>-<path>". First leaf
	// (item 0) → call-7-run-0; item 1 is a nested batch whose first (only)
	// child leaf (its item 0) → call-7-run-1-0. There is no bare "call-7-run"
	// ID: the root itself is never a task.
	if want := []string{"call-7-run-0", "call-7-run-1-0"}; !reflect.DeepEqual(first, want) {
		t.Fatalf("call IDs = %v, want exactly %v (zero-based item index appended at each batch nesting)", first, want)
	}
	var second []string
	specAgain := build()
	if err := assignModelBatchCallIDs(&specAgain, "call-7", "run", collect(&second)); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(first, second) {
		t.Fatalf("call IDs differ across two identical submissions: %v vs %v — retries would not attach to the live root", first, second)
	}
}

// ---- RC-G4 /expired revert-check. Canned caveat: the "expired" case in
// TestRegisteredBatchOutputAndStatusResponses only checks the SHAPE of the
// expiredBatchOutput literal (batch_model_control.go:237-239); it never
// reaches the production expiry classification. The test below drives the
// REAL path — Access.Output (batch_model_control.go:181-192): the runner
// reports jobbatch.ErrReleased and readCachedOutput finds no retained bytes,
// so the read must classify as output_expired. The named mutation detected:
// reverting that classification (e.g. dropping the ErrReleased branch or the
// cache-miss fallback). The FIRST assertion to fail under it is the exact
// output_expired literal comparison below. A second read proves that when
// cached bytes DO exist the same released runner is classified as cached
// output, not expired; a third read proves a cache HIT with KNOWN-EMPTY data
// (found=true, len(Data)==0) is still classified as available-empty, which
// catches the neighboring mutation of tightening the cache check to
// `found && len(Data)>0` — that mutant would misclassify the known-empty hit
// as output_expired. UNPINNED: wall-clock TTL expiry itself is never driven
// here (no clock control); only the released-runner/cache classification
// boundary is pinned.
// VERIFIED-BY-READING: batch_model_control.go:181-192.

type releasedOutputRunner struct{}

func (*releasedOutputRunner) Snapshot(context.Context, jobbatch.ID) (jobbatch.BatchView, error) {
	return jobbatch.BatchView{}, nil
}

func (*releasedOutputRunner) Output(context.Context, jobbatch.ID, uint64) (jobbatch.OutputChunk, error) {
	return jobbatch.OutputChunk{}, jobbatch.ErrReleased
}

func (*releasedOutputRunner) Stop(context.Context, jobbatch.ID) error { return nil }

func TestReleasedRunnerOutputExpiryClassification(t *testing.T) {
	const caller, root, node = "caller-session", "root", "task"
	store := modelOutputStore{snapshot: sessionbatch.BatchSnapshot{
		Root: db.BatchNode{RootID: root, HostID: "host", Kind: "batch", OwnerSessionID: caller},
		Nodes: []db.BatchNode{
			{NodeID: root, RootID: root, Kind: "batch"},
			{NodeID: node, RootID: root, Kind: "task", ParentID: sql.NullString{String: root, Valid: true}},
		},
	}}
	runRead := func(t *testing.T, cache ReadCachedOutput) string {
		t.Helper()
		access := NewAccess(store, nil, modelOutputSessions{}, &releasedOutputRunner{}, cache, "host", "runner")
		control := &accessOutputControl{access: &access}
		var outputTool fantasy.AgentTool
		for _, tool := range NewTools[struct{}](control, nil, nil, false) {
			if tool.Info().Name == "batch_output" {
				outputTool = tool
				break
			}
		}
		if outputTool == nil {
			t.Fatal("registered batch output tool missing")
		}
		ctx := context.WithValue(context.Background(), tools.SessionIDContextKey, caller)
		resp, err := outputTool.Run(ctx, fantasy.ToolCall{Name: "batch_output", Input: `{"root_id":"root","node_id":"task","cursor":9}`})
		if err != nil {
			t.Fatal(err)
		}
		if resp.IsError {
			t.Fatalf("output read failed: %s", resp.Content)
		}
		return string(resp.Content)
	}

	t.Run("released-without-cached-bytes-is-output_expired", func(t *testing.T) {
		cacheMiss := func(jobbatch.ID, uint64) (jobbatch.OutputChunk, uint64, int, bool, bool) {
			return jobbatch.OutputChunk{}, 0, 0, false, false
		}
		const want = `{"data":"","eof":true,"next_cursor":9,"oldest_cursor":0,"output_status":"output_expired","reason":"expired_or_evicted","retained_bytes":0,"total_bytes":0,"truncated":false}`
		if got := runRead(t, cacheMiss); got != want {
			t.Fatalf("released runner with no cached bytes = %s, want exact expired classification %s", got, want)
		}
	})

	t.Run("released-with-cached-bytes-is-not-expired", func(t *testing.T) {
		cacheHit := func(jobbatch.ID, uint64) (jobbatch.OutputChunk, uint64, int, bool, bool) {
			return jobbatch.OutputChunk{Data: []byte("tail"), Next: 12, Oldest: 8}, 12, 4, true, true
		}
		const want = `{"data":"tail","eof":false,"next_cursor":12,"oldest_cursor":8,"output_status":"output_truncated","retained_bytes":4,"total_bytes":12,"truncated":true}`
		got := runRead(t, cacheHit)
		if strings.Contains(got, "output_expired") {
			t.Fatalf("released runner WITH cached bytes classified as expired: %s — cached presence must suppress the expired classification", got)
		}
		if got != want {
			t.Fatalf("released runner with cached bytes = %s, want cached classification %s", got, want)
		}
	})

	// Distinct from the nonempty control above: found=true with EMPTY data.
	// Production (batch_model_control.go:188-192) branches on `found` alone,
	// so this classifies as available-empty; a mutant requiring
	// `found && len(Data)>0` flips it to output_expired and fails the exact
	// literal below — that is the named /bytes-adjacent cache-check mutation.
	t.Run("released-cache-hit-with-known-empty-data-is-available-empty", func(t *testing.T) {
		cacheHitEmpty := func(jobbatch.ID, uint64) (jobbatch.OutputChunk, uint64, int, bool, bool) {
			return jobbatch.OutputChunk{}, 0, 0, false, true // found=true, len(Data)==0
		}
		const want = `{"data":"","eof":false,"next_cursor":0,"oldest_cursor":0,"output_status":"available","retained_bytes":0,"total_bytes":0,"truncated":false}`
		if got := runRead(t, cacheHitEmpty); got != want {
			t.Fatalf("released runner with known-empty cache hit = %s, want exact available-empty classification %s (a found && len(Data)>0 check misclassifies this as output_expired)", got, want)
		}
	})
}
