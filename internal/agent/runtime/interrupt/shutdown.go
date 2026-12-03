package interrupt

import (
	"context"
	"sync"
	"time"

	"github.com/PHPCraftdream/rush/internal/agent/runtime/contract/agentcall"
)

// Shutdown is the shutdown port over the coordinator host for the
// process-wide CancelAll and its callback join.
type Shutdown interface {
	// StopRecheckTicker stops the recheck ticker producer.
	StopRecheckTicker()
	// StopWakeScheduler stops the wake scheduler.
	StopWakeScheduler()
	// CloseTimeouts closes timer admission (watchdog TimeoutService).
	CloseTimeouts()
	// CloseResponsesWS closes the Responses WebSocket manager (no-op when
	// unwired).
	CloseResponsesWS()
	// BeginCallbackShutdown locks the callback fence, latches callback
	// closing, refreshes the callback context, and returns the callback
	// cancel func.
	BeginCallbackShutdown() context.CancelFunc
	// CancelCurrentAgentAll cancels the coordinator's own current agent.
	CancelCurrentAgentAll() bool
	// DriverAgents lists the delegated children's driver agents.
	DriverAgents() []agentcall.SessionAgent
	// RecheckDone is the channel closed when the recheck ticker goroutine
	// actually returns (nil when none).
	RecheckDone() <-chan struct{}
	// ReleaseWG joins the release-shaped waiters.
	ReleaseWG() *sync.WaitGroup
	// NotifyWG joins the async-completion wake goroutines.
	NotifyWG() *sync.WaitGroup
	// CallbackAfterWaitHook runs after both callback groups have joined
	// (nil when unset).
	CallbackAfterWaitHook() func()
	// CallbackJoinTimeout returns the test override for the join grace
	// timer (nil for the default grace).
	CallbackJoinTimeout() func() <-chan time.Time
}

// CancelAll stops the whole coordinator: timers, wake scheduler, callback
// admission, every SessionAgent (own and delegated drivers), joined under
// the shared shutdown grace.
func CancelAll(c Shutdown) (stillBusy bool) {
	c.StopRecheckTicker()
	c.StopWakeScheduler()
	// Stop timer admission before closing callback admission. Detached timer
	// deliveries and recheck wakes remain separate lifecycle backlog.
	c.CloseTimeouts()
	c.CloseResponsesWS()
	// Close admission before cancelling agent work: releases during unwind
	// must not create new DB readers. Ownership cleanup already happened in
	// agent_ownership.go.
	cancelCallbacks := c.BeginCallbackShutdown()
	cancelCallbacks()
	stillBusy = c.CancelCurrentAgentAll()
	// B18 fix: a delegated child's driver is a SEPARATE SessionAgent from
	// c.currentAgent (task #1049) -- CancelAll must reach it too, or its own
	// in-flight Drain turn (built on context.Background(), doc sec.3.4)
	// survives this process's shutdown entirely.
	for _, driver := range c.DriverAgents() {
		if driver.CancelAll() {
			stillBusy = true
		}
	}
	if joinShutdownCallbacks(c) {
		stillBusy = true
	}
	return stillBusy
}

// joinShutdownCallbacks shares one five-second grace across BOTH callback
// groups and the stopped recheck producer, before App can release its store.
// Admission is already closed, including for late natural completions.
func joinShutdownCallbacks(c Shutdown) bool {
	done := make(chan struct{})
	go func() {
		if c.RecheckDone() != nil {
			<-c.RecheckDone()
		}
		c.ReleaseWG().Wait()
		c.NotifyWG().Wait()
		if hook := c.CallbackAfterWaitHook(); hook != nil {
			hook()
		}
		close(done)
	}()
	timer := time.NewTimer(agentcall.DefaultCancelAllGrace)
	defer timer.Stop()
	expired := timer.C
	if joinTimeout := c.CallbackJoinTimeout(); joinTimeout != nil {
		expired = joinTimeout()
	}
	select {
	case <-done:
		return false
	case <-expired:
		return true
	}
}
