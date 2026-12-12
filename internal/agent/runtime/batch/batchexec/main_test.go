package batchexec

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"testing"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchexec/batchdispatch"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchmeta"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/toolwrap"
	"github.com/PHPCraftdream/rush/internal/agent/tools"
	"github.com/PHPCraftdream/rush/internal/kit/dev/testguard"
	"github.com/PHPCraftdream/rush/internal/kit/sys/shell/shellbg"
	"github.com/PHPCraftdream/rush/internal/session/jobbatch"
	_ "github.com/joho/godotenv/autoload"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	slog.SetLogLoggerLevel(slog.LevelError)
	testguard.Main(m)
}

// fakeOutputStore records port calls; stands in for the host
// *agent.batchOutputCache (batch_delivery.go adapters).
type fakeOutputStore struct {
	putForContract int
	captures       int
	lastContract   batchmeta.OutputCursorContract
}

func (f *fakeOutputStore) PutForContract(id, root jobbatch.ID, chunk jobbatch.OutputChunk, contract batchmeta.OutputCursorContract) {
	f.putForContract++
	f.lastContract = contract
}

func (f *fakeOutputStore) Capture(id, root jobbatch.ID, reader jobbatch.OutputReader, contract batchmeta.OutputCursorContract) error {
	f.captures++
	return nil
}

// TestExecutionOutputNilStore verifies the preserved nil-cache guard: a nil
// OutputStore builds an Output without a Store sink (the historical
// batchExecutionOutput `cache != nil` behavior).
func TestExecutionOutputNilStore(t *testing.T) {
	output := ExecutionOutput(nil, "id", "root", batchmeta.OutputCursorClamp)
	if output.Result == nil {
		t.Fatal("expected Result classifier to be set")
	}
	if output.Store != nil {
		t.Fatal("nil store must not install a Store sink")
	}
}

// TestExecutionOutputStoreSink verifies the OutputStore port receives the
// chunk through the installed sink with the requested cursor contract.
func TestExecutionOutputStoreSink(t *testing.T) {
	store := &fakeOutputStore{}
	output := ExecutionOutput(store, "id", "root", batchmeta.OutputCursorClamp)
	if output.Store == nil {
		t.Fatal("non-nil store must install a Store sink")
	}
	output.Store(jobbatch.OutputChunk{Data: []byte("x"), EOF: true})
	if store.putForContract != 1 || store.lastContract != batchmeta.OutputCursorClamp {
		t.Fatalf("store sink mismatch: put=%d contract=%v", store.putForContract, store.lastContract)
	}
}

// TestNewRetainedArgvCapturePort verifies NewRetainedArgv actually exercises
// the store's Capture port during a run (the historical batchOutputCapture
// wiring on the argv restart contract) and that a nil store installs no
// capture. Asserts the exact store.Capture call count and, for the nil-store
// execution, that no Store sink exists on the Output.
func TestNewRetainedArgvCapturePort(t *testing.T) {
	store := &fakeOutputStore{}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	e := NewRetainedArgv(cancel, store, "node-1", "root-1")
	p := &batchArgvControlled{done: make(chan struct{}), joined: make(chan struct{}), stop: func(context.Context) error { return nil }}
	entered, release := make(chan struct{}), make(chan struct{})
	leaf := fantasy.NewAgentTool(tools.RunCommandToolName, "", func(context.Context, struct{}, fantasy.ToolCall) (fantasy.ToolResponse, error) {
		close(entered)
		<-release
		return fantasy.NewTextResponse("done"), nil
	})
	e.Publish(p)
	reports := make(chan jobbatch.Result, 2)
	go e.Run(ctx, leaf, fantasy.ToolCall{Input: `{}`}, func(r jobbatch.Result) { reports <- r })
	t.Cleanup(func() {
		for _, ch := range []chan struct{}{release, p.done} {
			select {
			case <-ch:
			default:
				close(ch)
			}
		}
	})
	<-entered
	close(release)
	close(p.done)
	r := batchArgvReport(t, reports)
	require.Equal(t, jobbatch.StateCompleted, r.State)
	require.Equal(t, 1, store.captures, "retained argv must capture the published process exactly once")
	require.NoError(t, e.Dispose(t.Context()))
	require.ErrorIs(t, e.Dispose(t.Context()), tools.ErrArgvDisposed)
	// Nil store: no capture closure may be installed (the historical
	// `cache != nil` guard).
	nilStore := NewRetainedArgv(func() {}, nil, "node-2", "root-1")
	if nilStore.capture != nil {
		t.Fatal("nil store must install no capture closure")
	}
}

// TestNewRetainedShellCapturePort verifies NewRetainedShell actually
// exercises the store's Capture port during a run with the published shell
// output reader (the historical batchOutputCapture wiring under the clamp
// cursor contract) and that a nil store installs no capture.
func TestNewRetainedShellCapturePort(t *testing.T) {
	store := &fakeOutputStore{}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	e := NewRetainedShell(cancel, store, "node-1", "root-1")
	h := &batchShellHeld{done: make(chan struct{})}
	h.output = shellbg.ExecutionOutput{Data: []byte("out"), Next: 3, EOF: true}
	e.Publish(h)
	leaf := fantasy.NewAgentTool(tools.BashToolName, "", func(context.Context, tools.BashParams, fantasy.ToolCall) (fantasy.ToolResponse, error) {
		return fantasy.NewTextResponse("done"), nil
	})
	reports := make(chan jobbatch.Result, 2)
	go e.Run(ctx, leaf, fantasy.ToolCall{Input: "{}"}, func(r jobbatch.Result) { reports <- r })
	close(h.done)
	require.Equal(t, jobbatch.StateCompleted, batchShellResult(t, reports).State)
	require.Equal(t, 1, store.captures, "retained shell must capture the published output reader exactly once")
	require.NoError(t, e.Dispose(t.Context()))
	// Nil store: no capture closure may be installed (the historical
	// `cache != nil` guard).
	nilStore := NewRetainedShell(func() {}, nil, "node-2", "root-1")
	if nilStore.capture != nil {
		t.Fatal("nil store must install no capture closure")
	}
}

// fakeOutputReader is a single-page jobbatch.OutputReader for Capture tests.
type fakeOutputReader struct {
	chunk jobbatch.OutputChunk
}

func (r fakeOutputReader) ReadOutput(context.Context, uint64) (jobbatch.OutputChunk, error) {
	return r.chunk, nil
}

// TestOutputCachePutForReadWithMetadata verifies the moved batchOutputCache
// storage path: PutFor stores under the clamp contract, ReadWithMetadata
// returns the stored chunk, a nil cache has no storage and Capture on it is
// a no-op (the historical nil guards).
func TestOutputCachePutForReadWithMetadata(t *testing.T) {
	var _ OutputStore = (*OutputCache)(nil) // child cache satisfies the OutputStore port

	var nilCache *OutputCache
	if nilCache.Leaf() != nil {
		t.Fatal("nil cache must have no storage")
	}
	if err := nilCache.Capture("id", "root", fakeOutputReader{}, batchmeta.OutputCursorClamp); err != nil {
		t.Fatalf("nil cache Capture must be a no-op, got %v", err)
	}

	cache := NewOutputCache()
	if cache.Leaf() == nil {
		t.Fatal("NewOutputCache must install default storage")
	}
	cache.PutFor("task-1", "root-1", jobbatch.OutputChunk{Data: []byte("out"), Next: 3, EOF: true})
	chunk, _, _, _, ok := cache.ReadWithMetadata("task-1", 0)
	if !ok || string(chunk.Data) != "out" || !chunk.EOF || chunk.Next != 3 {
		t.Fatalf("ReadWithMetadata mismatch: ok=%v chunk=%+v", ok, chunk)
	}
	if _, _, _, _, ok := cache.ReadWithMetadata("missing", 0); ok {
		t.Fatal("unknown id must not read")
	}
}

// TestOutputCacheRetainOverridesStorage verifies the Retain sink replaces
// the default storage for PutForContract (the OutputStore port method)
// while Capture still routes through the retained sink.
func TestOutputCacheRetainOverridesStorage(t *testing.T) {
	retained := &fakeOutputStore{}
	cache := NewOutputCache()
	cache.Retain = retained.PutForContract

	cache.PutForContract("task-1", "root-1", jobbatch.OutputChunk{Data: []byte("x")}, batchmeta.OutputCursorArgvRestart)
	if retained.putForContract != 1 || retained.lastContract != batchmeta.OutputCursorArgvRestart {
		t.Fatalf("Retain sink mismatch: put=%d contract=%v", retained.putForContract, retained.lastContract)
	}
	if _, _, _, _, ok := cache.ReadWithMetadata("task-1", 0); ok {
		t.Fatal("retained sink must bypass default storage")
	}

	retained.captures = 0
	if err := cache.Capture("task-1", "root-1", fakeOutputReader{chunk: jobbatch.OutputChunk{Data: []byte("cap"), EOF: true}}, batchmeta.OutputCursorArgvRestart); err != nil {
		t.Fatalf("Capture with Retain sink: %v", err)
	}
	if retained.putForContract != 2 || retained.lastContract != batchmeta.OutputCursorArgvRestart {
		t.Fatalf("Capture must route through the Retain sink: put=%d contract=%v", retained.putForContract, retained.lastContract)
	}
}

// batchTestCountingFamily satisfies LeafFamily and records every Start
// call (kind, payload, launch) so the test can prove the router actually
// dispatched into the selected family instead of only erroring.
type batchTestCountingFamily struct {
	mu          sync.Mutex
	starts      int
	lastKind    string
	lastPayload LeafPayload
	lastLaunch  jobbatch.Launch
}

func (f *batchTestCountingFamily) Start(_ context.Context, _ LeafEnv, l jobbatch.Launch, p LeafPayload, _ func(jobbatch.Result)) (jobbatch.Execution, error) {
	f.mu.Lock()
	f.starts++
	f.lastKind = l.Task.Kind
	f.lastPayload = p
	f.lastLaunch = l
	f.mu.Unlock()
	return batchTestExecution{}, nil
}

func (f *batchTestCountingFamily) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.starts
}

// batchTestExecution is a minimal jobbatch.Execution so a family Start can
// return a real (non-nil) execution and the router's success path completes.
type batchTestExecution struct{}

func (batchTestExecution) Stop(context.Context) error { return nil }

// startErrorCode extracts the router's safe machine code from a Start error
// (batchdispatch.StartError.Code) without asserting on the concrete error
// type at the Executor boundary.
func startErrorCode(t *testing.T, err error) string {
	t.Helper()
	require.Error(t, err)
	var coder interface{ Code() string }
	require.ErrorAs(t, err, &coder, "Start errors must carry a machine code")
	return coder.Code()
}

// TestNewExecutorRoutesViaLeafPorts verifies NewExecutor builds a working
// Executor from an injected LeafPorts env (no package-global host var) and
// routes Start through the families map: an unknown kind errors with the
// `unknown_kind` machine code and never reaches any family, a known kind
// with a valid LeafPayload JSON (tool + session_id) dispatches into the
// selected family exactly once, and a payload missing tool/session_id fails
// payload preparation with the `bad_payload` code without touching the
// output store.
//
// Revert check: making the family lookup an unconditional miss (`nil, false`
// regardless of the map) turns the valid-payload assertions red -- the
// counting family records zero Start calls and Start reports unknown_kind.
func TestNewExecutorRoutesViaLeafPorts(t *testing.T) {
	store := &fakeOutputStore{}
	env := LeafEnv{
		OutputCache: store,
		Leaves: func(string) (*toolwrap.PolicyLeafRegistry, error) {
			return nil, errors.New("no leaves in test")
		},
		Ingress: func() WorkIngress { return nil },
		Ports: LeafPorts{
			ValidateAgentRoleInput:     func(json.RawMessage) error { return nil },
			LeafRunContext:             func(ctx context.Context, _ LeafPayload) context.Context { return ctx },
			ErrDiskProviderUnavailable: errors.New("disk provider unavailable"),
		},
	}
	family := &batchTestCountingFamily{}
	exec := NewExecutor(env, map[string]LeafFamily{"generic": family})
	if exec == nil {
		t.Fatal("NewExecutor returned nil")
	}

	// Unknown kind: specific routing code, and no family Start at all.
	_, err := exec.Start(t.Context(), jobbatch.Launch{ID: "t1", Task: jobbatch.TaskSpec{Kind: "unknown"}}, func(jobbatch.Result) {})
	require.Equal(t, batchdispatch.CodeUnknownKind, startErrorCode(t, err), "unknown kind must route to the unknown_kind machine code")
	require.Equal(t, 0, family.count(), "an unknown kind must never reach a family Start")

	// Known kind with a valid LeafPayload: dispatched into the selected
	// family exactly once, with the payload the router prepared.
	valid := jobbatch.Launch{ID: "t2", Task: jobbatch.TaskSpec{
		Kind:    "generic",
		Payload: json.RawMessage(`{"tool":"bash","session_id":"leaf-s1","input":{"cmd":"echo hi"}}`),
	}}
	execution, err := exec.Start(t.Context(), valid, func(jobbatch.Result) {})
	require.NoError(t, err, "a known kind with tool+session_id must start cleanly")
	require.NotNil(t, execution, "a successful start must return an execution")
	require.Equal(t, 1, family.count(), "the selected family's Start must be called exactly once")
	require.Equal(t, "generic", family.lastKind)
	require.Equal(t, "bash", family.lastPayload.Tool)
	require.Equal(t, "leaf-s1", family.lastPayload.SessionID)
	require.Equal(t, jobbatch.ID("t2"), family.lastLaunch.ID)

	// Payload without tool/session_id: bad_payload code, still no family
	// Start beyond the one valid dispatch above.
	_, err = exec.Start(t.Context(), jobbatch.Launch{ID: "t3", Task: jobbatch.TaskSpec{Kind: "generic", Payload: json.RawMessage(`{}`)}}, func(jobbatch.Result) {})
	require.Equal(t, batchdispatch.CodeBadPayload, startErrorCode(t, err), "payload without tool/session_id must fail Start with bad_payload")
	require.Equal(t, 1, family.count(), "a failed payload must never reach a family Start")

	// Failed starts must not touch the output store.
	if store.captures != 0 || store.putForContract != 0 {
		t.Fatal("failed starts must not touch the output store")
	}
}
