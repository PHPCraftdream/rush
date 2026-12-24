package shexec

import (
	"context"
	"os/exec"
)

// Wait is cmd.Wait that keeps cmd.Cancel armed: os/exec stops watching ctx once
// the process exits, while its children may still hold the output open.
func (g *CommandGuard) Wait(ctx context.Context, cmd *exec.Cmd) error {
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(done)
		_ = cmd.Cancel()
	})
	err := cmd.Wait()
	if !stop() {
		<-done
		if err == nil {
			err = ctx.Err()
		}
	}
	return err
}

// LaunchRetained starts cmd on the retained route with a guard around it.
func LaunchRetained(ctx context.Context, launcher RetainedLauncher, cmd *exec.Cmd, register func(int)) (bool, error) {
	guard := &CommandGuard{}
	return launcher.Launch(ctx, cmd,
		// The guard goes first: on Windows it reaches orphaned descendants
		// whose parents already exited, which taskkill /T cannot.
		func() error {
			guard.Terminate()
			return KillRetainedProcess(cmd.Process.Pid)
		}, register,
		func(c *exec.Cmd) func() {
			guard.Attach(c)
			return guard.Detach
		})
}
