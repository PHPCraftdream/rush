package apprun

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"runtime"
	"time"

	"github.com/PHPCraftdream/rush/internal/kit/sys/gitcmd"
	"github.com/PHPCraftdream/rush/internal/kit/sys/platform"
	"github.com/PHPCraftdream/rush/internal/kit/sys/shell/shexec"
)

// Fork patch: batch 24 (run --on-finish hook), review-fix (30s timeout to prevent hangs).
var onFinishHookTimeout = 30 * time.Second // var: tests shorten it

// RunOnFinishHook executes a shell command after the agent run completes.
// Errors from the hook are printed to stderr but don't affect the exit code.
// The whole process tree is killed after 30s; output held open by a background
// child is abandoned after shexec.OutputWaitDelay.
func RunOnFinishHook(hook, sessionID, exitReason string, cost float64, tokens int64, duration time.Duration) {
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

	var combined bytes.Buffer
	cmd.Stdout, cmd.Stderr = &combined, &combined
	cmd.WaitDelay = shexec.OutputWaitDelay
	err := shexec.RunTree(ctx, &combined, cmd, 0, nil)
	output := combined.Bytes()
	if err != nil {
		fmt.Fprintf(os.Stderr, "on-finish hook error: %v\n%s\n", err, output)
		return
	}
	if len(output) > 0 {
		slog.Debug("on-finish hook output", "output", string(output))
	}
}
