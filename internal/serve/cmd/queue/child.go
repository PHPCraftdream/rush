package queue

import (
	"bytes"
	"errors"
	"os/exec"
	"syscall"
	"time"

	"github.com/PHPCraftdream/rush/internal/kit/sys/proctrack"
)

// RunChild is cmd.Output() for a queued `rush run`, which must stop with its
// runner. cmd must come from a CommandContext. When the runner itself is
// stopping, RunChild never returns: the row stays running for the next runner
// instead of being recorded as this run's failure.
func RunChild(cmd *exec.Cmd) ([]byte, error) {
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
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
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		exitErr.Stderr = stderr.Bytes()
	}
	return stdout.Bytes(), err
}
