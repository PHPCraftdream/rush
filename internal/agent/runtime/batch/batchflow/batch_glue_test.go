package batchflow

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchadapter/subagents"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchcore"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchlife"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/contract/agentcall"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/exec/drainctl"
	"github.com/PHPCraftdream/rush/internal/session"
	coresession "github.com/PHPCraftdream/rush/internal/session/service"
)

// fakeGlueHost is a test-only fake implementing both cohesive ports of the
// moved cutover glue component.
type fakeGlueHost struct {
	nilHost      bool
	claimer      BatchDriverClaimer
	seams        []func()
	rerunCalls   int
	stopCalls    []string
	rerunReturns struct {
		runner batchcore.RunnerHandle
		hostID string
		store  *session.BatchStore
	}
	bgArrival subagents.ContextMutex
}

func (f *fakeGlueHost) Nil() bool { return f.nilHost }

func (f *fakeGlueHost) DriverClaimer() BatchDriverClaimer { return f.claimer }

func (f *fakeGlueHost) BGArrival() *subagents.ContextMutex { return &f.bgArrival }

func (f *fakeGlueHost) ForeignLiveDriver(ctx context.Context, sessionID string) (bool, error) {
	return false, nil
}

func (f *fakeGlueHost) Sessions() coresession.Service { return nil }

func (f *fakeGlueHost) DurableChild(ctx context.Context, sessionID string) (bool, error) {
	return false, nil
}

func (f *fakeGlueHost) AutonomyConfigured() bool { return false }

func (f *fakeGlueHost) AutonomyEnabled() bool { return false }

func (f *fakeGlueHost) ArbSnapshot(sessionID string) drainctl.ArbiterSnapshot {
	return drainctl.ArbiterSnapshot{}
}

func (f *fakeGlueHost) DriverHints() *batchlife.DriverHints { return nil }

func (f *fakeGlueHost) StopTree(sessionID string) { f.stopCalls = append(f.stopCalls, sessionID) }

func (f *fakeGlueHost) CutoverFacts() agentcall.BatchCutoverFacts { return nil }

func (f *fakeGlueHost) RerunRuntime() (batchcore.RunnerHandle, string, *session.BatchStore) {
	f.rerunCalls++
	return f.rerunReturns.runner, f.rerunReturns.hostID, f.rerunReturns.store
}

// TestBatchCutoverGlueComponent_DriverMarkerStore pins the moved
// driverMarkerStore nil semantics: a nil host or a nil store yields a TRUE
// nil interface (never a typed nil pointer), and a bound store passes
// through. Revert-check: returning a typed nil for the no-store case breaks
// the caller's `== nil` guard.
func TestBatchCutoverGlueComponent_DriverMarkerStore(t *testing.T) {
	fake := &fakeGlueHost{nilHost: true}
	g := NewBatchCutoverGlueComponent(fake, fake, nil)
	if got := g.DriverMarkerStore(); got != nil {
		t.Fatalf("nil host: want nil store, got %#v", got)
	}
	fake.nilHost = false
	if got := g.DriverMarkerStore(); got != nil {
		t.Fatalf("nil claimer: want true nil interface, got %#v", got)
	}
	want := &fakeDriverClaimer{}
	fake.claimer = want
	if got := g.DriverMarkerStore(); got != BatchDriverClaimer(want) {
		t.Fatalf("bound claimer: want passthrough, got %#v", got)
	}
}

type fakeDriverClaimer struct{}

func (fakeDriverClaimer) ClaimSessionDriver(ctx context.Context, sessionID string) error { return nil }

func (fakeDriverClaimer) ReleaseSessionDriver(ctx context.Context, sessionID string) error {
	return nil
}

// TestBatchRerunStopWorthy is the table test for the moved pure helper: the
// live states are stop-worthy, terminal and unknown states are not.
// Revert-check: adding a terminal state (e.g. "done") lets the stop chase
// dead rows; dropping a live state (e.g. "cancelling") skips stopping live
// incarnations.
func TestBatchRerunStopWorthy(t *testing.T) {
	cases := []struct {
		state string
		want  bool
	}{
		{"pending", true},
		{"starting", true},
		{"running", true},
		{"cancelling", true},
		{"done", false},
		{"failed", false},
		{"cancelled", false},
		{"", false},
		{"unknown", false},
	}
	for _, c := range cases {
		if got := BatchRerunStopWorthy(c.state); got != c.want {
			t.Errorf("BatchRerunStopWorthy(%q) = %v, want %v", c.state, got, c.want)
		}
	}
}

// TestBatchRerunStopVoided_NoRuntimeRetiresByFencing pins the moved
// component's stop shape with no bound runtime: RerunRuntime is consulted
// once, every voided delegation's child tree is stopped even when its root is
// already terminal ("done"), and a stop-worthy root without a runner stops
// nothing more. Revert-check: moving the stop-worthy state filter ahead of
// StopTree leaves the terminal root's child tree running and fails the
// [child-1] assertion.
func TestBatchRerunStopVoided_NoRuntimeRetiresByFencing(t *testing.T) {
	fake := &fakeGlueHost{}
	g := NewBatchCutoverGlueComponent(fake, fake, nil)
	g.BatchRerunStopVoided(context.Background(), "owner", []session.BatchRerunVoidedNode{
		{RootID: "r1", ChildSessionID: "child-1", State: "done"}, // not stop-worthy, but child tree stops first
		{RootID: "r2", State: "running"},                         // stop-worthy, runner nil -> skipped
	})
	if fake.rerunCalls != 1 {
		t.Fatalf("RerunRuntime calls = %d, want 1", fake.rerunCalls)
	}
	if len(fake.stopCalls) != 1 || fake.stopCalls[0] != "child-1" {
		t.Fatalf("stop tree calls = %v, want [child-1]", fake.stopCalls)
	}
}

// TestActionableHeldQuestionRoutes_NilWriterFailsClosed pins the moved
// helper's fail-closed behavior: a nil writer returns the deps'
// FactsUnavailable error with a single placeholder route.
// Revert-check: returning an empty route set on an unreadable source would
// ungatE the await/resume paths (held questions silently ignored).
func TestActionableHeldQuestionRoutes_NilWriterFailsClosed(t *testing.T) {
	routes, err := ActionableHeldQuestionRoutes(context.Background(), nil, "owner")
	if !errors.Is(err, batchlife.ErrBatchFactsUnavailable) {
		t.Fatalf("err = %v, want ErrBatchFactsUnavailable", err)
	}
	if len(routes) != 1 {
		t.Fatalf("routes = %d, want 1 placeholder route", len(routes))
	}
}

// TestReadTurnFactsBatch_DebtReadErrorFailsClosed pins the moved order law
// and conservative error path: an unreadable debt read (UnknownBatchCutoverFacts
// answers ErrBatchFactsUnavailable) aborts before the in-process half, echoes
// the input TurnFacts unchanged (never a partial overwrite), still fires the
// gate seam once, and wraps batchlife.ErrBatchFactsUnavailable. Revert-check:
// overwriting f on a failed read would surface partial debt rows as facts.
func TestReadTurnFactsBatch_DebtReadErrorFailsClosed(t *testing.T) {
	fake := &fakeGlueHost{}
	seams := 0
	g := NewBatchCutoverGlueComponent(fake, fake, func() { seams++ })
	in := drainctl.TurnFacts{}
	out, err := g.ReadTurnFactsBatch(context.Background(), batchlife.UnknownBatchCutoverFacts{}, "owner", in)
	if !errors.Is(err, batchlife.ErrBatchFactsUnavailable) {
		t.Fatalf("err = %v, want wrapped ErrBatchFactsUnavailable", err)
	}
	if seams != 1 {
		t.Fatalf("gate seam fires = %d, want 1", seams)
	}
	if !reflect.DeepEqual(out, in) {
		t.Fatalf("facts must be echoed unchanged on a failed debt read, got %+v want %+v", out, in)
	}
	if out.Debt.PendingIncl {
		t.Fatalf("failed read must not mark debt pending-incl")
	}
}

// TestHeldQuestionMethods_AbsentCapabilityAreNoOps pins the moved
// absent-capability behavior: facts without the
// batchlife.BatchHeldQuestionSource capability (UnknownBatchCutoverFacts)
// never gate the await and never refuse or annotate a resume. Revert-check:
// gating or refusing on capability-absent facts breaks legacy coordinators
// without the held-question source.
func TestHeldQuestionMethods_AbsentCapabilityAreNoOps(t *testing.T) {
	fake := &fakeGlueHost{}
	g := NewBatchCutoverGlueComponent(fake, fake, nil)
	if err := g.HeldQuestionAwaitRefusal(context.Background(), "owner"); err != nil {
		t.Fatalf("absent capability: await refusal = %v, want nil", err)
	}
	if s := g.BatchHeldQuestionResumeRefusal(context.Background(), "owner", "child"); s != "" {
		t.Fatalf("absent capability: resume refusal = %q, want empty", s)
	}
	if s := g.BatchHeldQuestionResumeHint(context.Background(), "owner"); s != "" {
		t.Fatalf("absent capability: resume hint = %q, want empty", s)
	}
}
