package apprun

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"runtime"
	"time"

	"github.com/PHPCraftdream/rush/internal/kit/sys/gitcmd"
	"github.com/PHPCraftdream/rush/internal/kit/sys/platform"
	"github.com/PHPCraftdream/rush/internal/kit/sys/proctrack"
	"github.com/PHPCraftdream/rush/internal/kit/sys/shell/shexec"
)

// Fork patch: batch 24 (run --on-finish hook), review-fix (30s timeout to prevent hangs).
var onFinishHookTimeout = 30 * time.Second // var: tests shorten it

// Fork patch: on-finish capture is capped so a chatty hook cannot grow
// memory without bound; only a prefix plus a dropped count is kept.
var onFinishCaptureCap = 32 * 1024 // var: tests shrink it

// hookCapture holds the bounded diagnostics captured from one hook run.
type hookCapture struct {
	output  []byte
	dropped int64
	err     error
}

// runHookCapture builds and runs the hook, capturing its combined output
// through proctrack.BoundedBuffer (retained prefix + dropped count).
func runHookCapture(hook, sessionID, exitReason string, cost float64, tokens int64, duration time.Duration) hookCapture {
	ctx, cancel := context.WithTimeout(context.Background(), onFinishHookTimeout)
	defer cancel()

	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = platform.Command(context.Background(), "cmd", "/c", hook)
		// /s strips only the outer quotes, so the hook's own quotes survive.
		platform.SetCommandLine(cmd, `cmd /s /c "`+hook+`"`)
	default:
		cmd = platform.Command(context.Background(), "bash", "-c", hook)
	}

	cmd.Env = gitcmd.WithoutHookEnv(append(
		os.Environ(),
		"RUSH_SESSION_ID="+sessionID,
		"RUSH_EXIT_REASON="+exitReason,
		fmt.Sprintf("RUSH_COST_USD=%.6f", cost),
		fmt.Sprintf("RUSH_TOKENS=%d", tokens),
		fmt.Sprintf("RUSH_DURATION_SEC=%.0f", duration.Seconds()),
	))

	capture := proctrack.NewBoundedBuffer(onFinishCaptureCap)
	cmd.Stdout, cmd.Stderr = capture, capture
	cmd.WaitDelay = shexec.OutputWaitDelay
	err := shexec.RunTree(ctx, capture, cmd, 0, nil)
	return hookCapture{output: capture.Bytes(), dropped: capture.Dropped(), err: err}
}

// RunOnFinishHook executes a shell command after the agent run completes.
// Errors from the hook are printed to stderr but don't affect the exit code.
// The whole process tree is killed after 30s; output held open by a background
// child is abandoned after shexec.OutputWaitDelay. Capture is capped at
// onFinishCaptureCap bytes; anything beyond is counted as dropped.
func RunOnFinishHook(hook, sessionID, exitReason string, cost float64, tokens int64, duration time.Duration) {
	res := runHookCapture(hook, sessionID, exitReason, cost, tokens, duration)
	if res.err != nil {
		if res.dropped > 0 {
			fmt.Fprintf(os.Stderr, "on-finish hook error: %v\n%s\n[%d more bytes dropped]\n", res.err, res.output, res.dropped)
			return
		}
		fmt.Fprintf(os.Stderr, "on-finish hook error: %v\n%s\n", res.err, res.output)
		return
	}
	if len(res.output) > 0 {
		slog.Debug("on-finish hook output", "output", string(res.output), "dropped_bytes", res.dropped)
	}
}
