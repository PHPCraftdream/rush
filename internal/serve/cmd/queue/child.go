package queue

import (
	"errors"
	"fmt"
	"os/exec"
	"syscall"
	"time"

	"github.com/PHPCraftdream/rush/internal/kit/sys/proctrack"
)

// MaxChildStdoutBytes bounds the captured `rush run --json` envelope
// stdout; a healthy envelope is far smaller, so anything beyond this is
// noise and must hard-fail instead of being decoded.
const MaxChildStdoutBytes = 1 << 20

// maxChildStderrBytes clips the diagnostic stderr retained on failure.
const maxChildStderrBytes = 64 << 10

// ErrChildStdoutLimit is returned (wrapped) when the child's stdout
// exceeded MaxChildStdoutBytes; callers must not try to decode it.
var ErrChildStdoutLimit = errors.New("child stdout exceeded the capture limit")

// RunChild is cmd.Output() for a queued `rush run`, which must stop with its
// runner. cmd must come from a CommandContext. When the runner itself is
// stopping, RunChild never returns: the row stays running for the next runner
// instead of being recorded as this run's failure.
func RunChild(cmd *exec.Cmd) ([]byte, error) {
	stdout := proctrack.NewBoundedBuffer(MaxChildStdoutBytes)
	stderr := proctrack.NewBoundedBuffer(maxChildStderrBytes)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	// SIGTERM lets the child stop its own commands; Windows cannot send it.
	cmd.Cancel = func() error {
		if cmd.Process.Signal(syscall.SIGTERM) == nil {
			return nil
		}
		return cmd.Process.Kill()
	}
	cmd.WaitDelay = 5 * time.Second
	err := proctrack.StartProcessUnlessStopping(cmd.Start)
	if err == nil {
		release := proctrack.TrackChildRun(cmd.Process.Pid)
		err = cmd.Wait()
		release()
	}
	if proctrack.Stopping() {
		select {} // the process is exiting
	}
	// Hard fail oversized stdout before any decode: it is not a decodable
	// envelope, and partial JSON must never look like a real one. Exit
	// errors keep the captured stderr attached for diagnostics.
	return childStdoutResult(stdout, stderr, err)
}

// childStdoutResult hard-fails an overflowed capture before decoding while
// still reattaching the clipped stderr to a child exit error.
func childStdoutResult(stdout, stderr *proctrack.BoundedBuffer, err error) ([]byte, error) {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		exitErr.Stderr = stderr.Bytes()
	}
	if !stdout.Overflowed() {
		return stdout.Bytes(), err
	}
	kept, dropped := len(stdout.Bytes()), stdout.Dropped()
	if err == nil {
		return nil, fmt.Errorf("%w: kept %d bytes, dropped %d", ErrChildStdoutLimit, kept, dropped)
	}
	return nil, fmt.Errorf("%w: kept %d bytes, dropped %d: %w", ErrChildStdoutLimit, kept, dropped, err)
}
