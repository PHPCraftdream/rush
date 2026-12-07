package modelcontrol

import (
	"context"
	"database/sql"
	"reflect"
	"testing"

	"charm.land/fantasy"
	toolwrap "github.com/PHPCraftdream/rush/internal/agent/runtime/policy/toolwrap"
	"github.com/PHPCraftdream/rush/internal/agent/tools"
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
