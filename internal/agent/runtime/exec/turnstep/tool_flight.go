package turnstep

import (
	"context"
	"sync"

	"github.com/PHPCraftdream/rush/internal/agent/provider/cliprovider"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/exec/drainctl"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/exec/watchdog"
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
