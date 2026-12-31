package turnstep

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/PHPCraftdream/rush/internal/agent/provider/cliprovider"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/contract/agentcall"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/exec/drainctl"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/exec/watchdog"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/retrycls"
	"github.com/PHPCraftdream/rush/internal/config"
)

// turnToolFlightCount keeps the stream generation alive until every parallel
// tool has completed its own stop grace period.
type ToolFlightCount struct {
	mu          sync.Mutex
	count       int
	stopLatched bool
}

func (f *ToolFlightCount) Started() {
	f.mu.Lock()
	f.count++
	f.mu.Unlock()
}

func (f *ToolFlightCount) LatchStop() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopLatched = true
	return f.count == 0
}

func (f *ToolFlightCount) Count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.count
}

func (f *ToolFlightCount) Finished(cancel context.CancelFunc) {
	f.mu.Lock()
	f.count--
	shouldCancel := f.count == 0 && f.stopLatched
	f.mu.Unlock()
	if shouldCancel {
		cancel()
	}
}

// WithCLIToolActivity lets a CLI-provider stream, which runs its tools itself,
// keep the turn's watchdogs informed. stall may be nil.
func WithCLIToolActivity(ctx context.Context, alive func(), wd watchdog.StreamWatchdog, stall *drainctl.StallClock) context.Context {
	return cliprovider.WithToolActivity(ctx, cliprovider.ToolActivity{
		Alive: alive,
		Started: func(id, name string) {
			wd.ToolStarted()
			stall.ToolEnter(name, id)
			stall.MarkProgress()
		},
		Finished: func() {
			wd.ToolFinished()
			stall.ToolExit()
			stall.MarkProgress()
		},
	})
}

// IdleRetry returns the watchdog hook that issues a silent provider request
// again, up to stream_stall_retries times between two finished steps. Finished
// tools are not run again: the new request is built from the stored history.
func IdleRetry(ctx context.Context, stall *drainctl.StallClock, call agentcall.SessionAgentCall, store *config.ConfigStore, provider string) func(time.Duration) bool {
	budget := idleRetryBudget(call, store, provider)
	stall.ArmIdleRetries(budget)
	return func(idle time.Duration) bool {
		retry, ok := stall.RetryIdle()
		if !ok {
			return false
		}
		slog.Warn("provider went silent, asking again",
			"session_id", call.SessionID, "provider", provider, "idle", idle.String(), "retry", retry, "max_retries", budget)
		if sink := agentcall.RateLimitNotifySinkFrom(ctx); sink != nil {
			// Off the watchdog goroutine: a blocked stderr must not stop it.
			go fmt.Fprintf(sink, "Provider %s sent nothing for %s; asking again (retry %d of %d)\n", provider, idle.Round(time.Second), retry, budget)
		}
		return true
	}
}

// idleRetryBudget is 0 where silence must end the turn at once: an explicit
// --idle-timeout, a web-queue execution (it settles once) and a local CLI
// provider, whose own process may already have run tools.
func idleRetryBudget(call agentcall.SessionAgentCall, store *config.ConfigStore, provider string) int {
	if call.WebExecutionDone != nil || (call.CallOptions != nil && call.CallOptions.IdleTimeout > 0) {
		return 0
	}
	if store == nil {
		return retrycls.StreamStallRetriesDefault
	}
	cfg := store.Config()
	if pc, ok := cfg.Providers.Get(provider); ok && config.IsLocalCLIProvider(pc.ID, string(pc.Type)) {
		return 0
	}
	if cfg.Options != nil && cfg.Options.StreamStallRetries != nil {
		return max(0, *cfg.Options.StreamStallRetries)
	}
	return retrycls.StreamStallRetriesDefault
}
