package interrupt

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/agent/runtime/contract/agentcall"
	"github.com/PHPCraftdream/rush/internal/session"
)

// fakeCancelAgent is a SessionAgent stub: only Cancel and ClearQueue are
// wired; every other method panics via the nil embedded interface if reached.
type fakeCancelAgent struct {
	agentcall.SessionAgent
	cancels         []string
	clearQueue      []string
	cancelAll       bool // CancelAll result: true when "still busy"
	cancelAllCalled bool
}

func (a *fakeCancelAgent) Cancel(sessionID string) { a.cancels = append(a.cancels, sessionID) }
func (a *fakeCancelAgent) ClearQueue(sessionID string) {
	a.clearQueue = append(a.clearQueue, sessionID)
}

func (a *fakeCancelAgent) CancelAll() (stillBusy bool) {
	a.cancelAllCalled = true
	return a.cancelAll
}

// fakeFacts is a BatchCutoverFacts stub: only LiveDelegationNodes is wired.
type fakeFacts struct {
	agentcall.BatchCutoverFacts
	nodes []session.BatchLiveNode
}

func (f fakeFacts) LiveDelegationNodes(ctx context.Context, owner string) ([]session.BatchLiveNode, error) {
	return f.nodes, nil
}

// fakeCancelHost is a fake host implementing the Tree port (and Shutdown
// below for the CancelAll test). It records every port call.
type fakeCancelHost struct {
	agent           *fakeCancelAgent
	facts           agentcall.BatchCutoverFacts
	stoppedOwners   []string
	suspended       []string
	clearedSleeps   []string
	rechecked       []string
	reactionStore   *session.BatchStore
	stoppedTicker   bool
	stoppedWake     bool
	closedTimeouts  bool
	closedResponses bool
	beganCallbacks  bool
	cancelledAgent  bool
	drivers         []*fakeCancelAgent
	releaseWG       sync.WaitGroup
	joinExpiry      chan time.Time // nil: the join grace never fires
}

func (h *fakeCancelHost) AgentFor(sessionID string) agentcall.SessionAgent { return h.agent }
func (h *fakeCancelHost) CurrentAgent() agentcall.SessionAgent             { return h.agent }
func (h *fakeCancelHost) BatchCutoverFacts() agentcall.BatchCutoverFacts   { return h.facts }
func (h *fakeCancelHost) ReactionStore() *session.BatchStore               { return h.reactionStore }

func (h *fakeCancelHost) StopBatchOwners(ids []string) {
	h.stoppedOwners = append(h.stoppedOwners, ids...)
}

func (h *fakeCancelHost) SuspendAutoResume(sessionID string) {
	h.suspended = append(h.suspended, sessionID)
}

func (h *fakeCancelHost) ClearSleepAll(sessionID string) {
	h.clearedSleeps = append(h.clearedSleeps, sessionID)
}

func (h *fakeCancelHost) AddToRecheckSet(sessionID string) {
	h.rechecked = append(h.rechecked, sessionID)
}

func (h *fakeCancelHost) StopRecheckTicker() { h.stoppedTicker = true }
func (h *fakeCancelHost) StopWakeScheduler() { h.stoppedWake = true }
func (h *fakeCancelHost) CloseTimeouts()     { h.closedTimeouts = true }
func (h *fakeCancelHost) CloseResponsesWS()  { h.closedResponses = true }
func (h *fakeCancelHost) BeginCallbackShutdown() context.CancelFunc {
	h.beganCallbacks = true
	return func() {}
}

func (h *fakeCancelHost) CancelCurrentAgentAll() bool {
	h.cancelledAgent = true
	return false
}

func (h *fakeCancelHost) DriverAgents() []agentcall.SessionAgent {
	agents := make([]agentcall.SessionAgent, len(h.drivers))
	for i, d := range h.drivers {
		agents[i] = d
	}
	return agents
}
func (h *fakeCancelHost) RecheckDone() <-chan struct{}  { return nil }
func (h *fakeCancelHost) ReleaseWG() *sync.WaitGroup    { return &h.releaseWG }
func (h *fakeCancelHost) NotifyWG() *sync.WaitGroup     { return &sync.WaitGroup{} }
func (h *fakeCancelHost) CallbackAfterWaitHook() func() { return nil }
func (h *fakeCancelHost) CallbackJoinTimeout() func() <-chan time.Time {
	// A nil channel never fires: the join outcome is decided by the waiters
	// alone, never by a race between the join and an already-ready expiry.
	return func() <-chan time.Time { return h.joinExpiry }
}

// compile-time assertions: the fakes satisfy the moved components' ports.
var (
	_ Tree     = (*fakeCancelHost)(nil)
	_ Shutdown = (*fakeCancelHost)(nil)
)

func TestCancelTurnCancelsOnlyLiveGeneration(t *testing.T) {
	agent := &fakeCancelAgent{}
	host := &fakeCancelHost{agent: agent, facts: fakeFacts{}}
	CancelTurn(host, "s1")
	if len(agent.cancels) != 1 || agent.cancels[0] != "s1" {
		t.Fatalf("cancels = %v, want [s1]", agent.cancels)
	}
	// No tree-walk side effects.
	if len(host.stoppedOwners)+len(host.suspended)+len(host.clearedSleeps)+len(host.rechecked) != 0 {
		t.Fatal("CancelTurn must not stop owners, suspend auto-resume, clear sleeps or recheck")
	}
	if host.agent.clearQueue != nil {
		t.Fatal("CancelTurn must not clear the queue")
	}
}

func TestCancelWalksTreeAndStopsSideEffects(t *testing.T) {
	agent := &fakeCancelAgent{}
	host := &fakeCancelHost{agent: agent, facts: fakeFacts{nodes: []session.BatchLiveNode{
		{ChildSessionID: "child-1"},
		{ChildSessionID: ""},        // ignored: empty child id
		{ChildSessionID: "child-1"}, // deduped
	}}}
	Cancel(host, "root")
	want := []string{"root", "child-1"}
	if len(host.stoppedOwners) != 2 || host.stoppedOwners[0] != "root" || host.stoppedOwners[1] != "child-1" {
		t.Fatalf("stoppedOwners = %v, want %v", host.stoppedOwners, want)
	}
	if len(agent.cancels) != 2 || agent.cancels[0] != "root" || agent.cancels[1] != "child-1" {
		t.Fatalf("cancels = %v, want %v", agent.cancels, want)
	}
	if len(host.suspended) != 2 || len(host.clearedSleeps) != 2 || len(host.rechecked) != 2 {
		t.Fatalf("suspended=%v clearedSleeps=%v rechecked=%v, want both ids in each",
			host.suspended, host.clearedSleeps, host.rechecked)
	}
}

func TestClearQueueClearsOnCurrentAgent(t *testing.T) {
	agent := &fakeCancelAgent{}
	host := &fakeCancelHost{agent: agent}
	ClearQueue(host, "s1")
	if len(agent.clearQueue) != 1 || agent.clearQueue[0] != "s1" {
		t.Fatalf("clearQueue = %v, want [s1]", agent.clearQueue)
	}
}

func TestCancelAllClosesAdmissionCancelsAgentsAndJoins(t *testing.T) {
	driver := &fakeCancelAgent{}
	host := &fakeCancelHost{agent: &fakeCancelAgent{}, facts: fakeFacts{}, drivers: []*fakeCancelAgent{driver}}
	stillBusy := CancelAll(host)
	if !host.stoppedTicker || !host.stoppedWake || !host.closedTimeouts || !host.closedResponses || !host.beganCallbacks {
		t.Fatal("CancelAll must close ticker/wake/timer/callback admission first")
	}
	if !host.cancelledAgent {
		t.Fatal("CancelAll must cancel the coordinator's own current agent")
	}
	if !driver.cancelAllCalled {
		t.Fatal("CancelAll must cancel delegated drivers")
	}
	// The join completes (no waiters) and the grace never fires, so the
	// driver's busy flag is the only stillBusy source here.
	if stillBusy {
		t.Fatalf("stillBusy = true, want false (driver not busy)")
	}
}

func TestCancelAllReportsStillBusyWhenTheCallbackJoinExpires(t *testing.T) {
	expiry := make(chan time.Time)
	close(expiry)
	host := &fakeCancelHost{agent: &fakeCancelAgent{}, facts: fakeFacts{}, joinExpiry: expiry}
	host.releaseWG.Add(1) // a release-shaped waiter that has not finished
	defer host.releaseWG.Done()
	if !CancelAll(host) {
		t.Fatal("stillBusy = false, want true when the callback join expires before the waiters finish")
	}
}

func TestCancelAllReportsStillBusyFromDriver(t *testing.T) {
	driver := &fakeCancelAgent{cancelAll: true}
	host := &fakeCancelHost{agent: &fakeCancelAgent{}, facts: fakeFacts{}, drivers: []*fakeCancelAgent{driver}}
	if !CancelAll(host) {
		t.Fatal("stillBusy = false, want true from busy driver")
	}
}
