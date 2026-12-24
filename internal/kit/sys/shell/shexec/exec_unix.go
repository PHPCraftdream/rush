//go:build !windows

package shexec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"syscall"
	"time"

	"github.com/PHPCraftdream/rush/internal/kit/sys/proctrack"
	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/interp"
)

// defaultKillTimeout matches mvdan's DefaultExecHandler default. Extracted
// so the coupling to upstream is explicit rather than a buried literal.
const DefaultKillTimeout = 2 * time.Second

// OutputWaitDelay bounds Wait on output held open after the process exited.
const OutputWaitDelay = 5 * time.Second

// isolateProcess sets SysProcAttr so the child runs in its own session,
// fully detached from Rush's controlling terminal and process group.
//
// Fork context: Rush has no interactive TTY of its own (the upstream TUI
// was replaced by the web UI), so the original "don't let zsh steal the
// terminal" motivation is moot for us. What still matters for agent-tooling
// is the second half: a child must not be able to deliver SIGINT/SIGTERM to
// Rush's own process group, and — paired with the negative-PID kill in
// processGroupExecHandler — a cancelled `rush run` step must take its whole
// subtree (build → compiler → spawned helpers) down with it instead of
// leaking orphaned grandchildren.
func IsolateProcess(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setsid = true
}

// processGroupExecHandler returns an ExecHandlerFunc that replaces
// interp.DefaultExecHandler with one that fully isolates child processes
// from Rush's session and signals the entire child process group on
// cancellation.
//
// The implementation mirrors interp.DefaultExecHandler with two additions:
// isolateProcess(&cmd) after construction, and negative-PID signal targeting
// in the cancellation callback so grandchildren spawned by the command are
// reaped along with it.
//
// Grandchild-holds-stdio wedge (task #313, investigated as the exec_unix
// counterpart to cliprovider's grandchild-holds-stderr fix, commit
// 271d4505): cmd.Stdout/cmd.Stderr here are plain io.Writers, not *os.File,
// so os/exec backs them with an OS pipe plus a copy-goroutine that
// cmd.Wait() joins — that goroutine only sees EOF once EVERY process
// holding the pipe's write end has closed it, not just this direct child.
// A shell command that backgrounds a grandchild without waiting for it
// (`server & echo done`, a common pattern for starting a dev server or
// proxy from an agent) leaves that grandchild holding the SAME inherited
// stdout/stderr fd open long after the direct child (this cmd) exits, so
// an unbounded cmd.Wait() would hang until the grandchild itself closes
// that fd — exactly cliprovider's bug, just one layer removed.
//
// This IS already bounded here, unlike the pre-fix cliprovider code,
// because of how isolateProcess's Setsid interacts with normal Unix
// process-group inheritance: Setsid makes this cmd (say pid X) both a new
// session leader AND its own process group leader (pgid X). Any process
// IT forks — including a `foo &` backgrounded inside a shell script this
// cmd runs — inherits pgid X via fork() unless that process explicitly
// calls setpgid/setsid itself (ordinary shells running non-interactively,
// i.e. without job control, do not). So syscall.Kill(-X, ...) in the
// ctx-cancellation callback below reaches the grandchild too, even after X
// itself has already exited (a pgid remains a valid signal target as long
// as ANY process is still a member, regardless of whether the original
// leader is still alive) — which closes the grandchild's fd, which EOFs
// the pipe, which unblocks cmd.Wait(). See
// TestProcessIsolation_GrandchildHoldingStdoutDoesNotWedgeForever
// (isolation_unix_test.go) for the regression test proving this bound
// holds for exactly the "direct child exits, backgrounded grandchild
// lingers holding stdio" shape.
//
// Which of the two signals below actually does the unwedging, for the
// ordinary `foo &` case: NOT the initial SIGINT. POSIX (XCU 2.11)
// requires a non-job-control shell to set SIGINT/SIGQUIT to SIG_IGN for
// asynchronous (backgrounded) commands, and bash/dash/ksh all do this —
// so the SIGINT below is delivered and ignored by a plain background job.
// It's the SIGKILL sent killTimeout later that actually reaches and kills
// it, unblocking cmd.Wait() at that point (bounded by killTimeout, not
// instant — see TestProcessIsolation_GrandchildHoldingStdoutDoesNotWedgeForever's
// 4s assertion window, not the ctx deadline alone).
//
// Known accepted gaps, NOT covered by the above:
//   - A grandchild that deliberately escapes this process group by
//     calling setsid() itself (the classic double-fork daemonize
//     pattern, or an explicit `setsid cmd &` shell invocation) is no
//     longer a member of pgid X and will not receive the negative-PID
//     kill.
//   - Same escape, different trigger: `bash -c 'set -m; foo &'` enables
//     job control non-interactively, which puts the backgrounded job in
//     its OWN process group without any setsid() call at all.
//
// Either way cmd.Wait() would then block until ctx-independent
// termination. Both are narrower and more deliberate than the ordinary
// backgrounded-job case above (`nohup`/`disown`/plain `&` without `set -m`
// do NOT get their own process group and remain covered); fixing them
// would require walking the full process tree (as Windows' taskkill /T
// does, see exec_windows.go) rather than relying on a single process-group
// signal, and was judged out of scope for this LOW-priority investigation
// since neither has been observed in practice, unlike cliprovider's
// grandchild bug which was a real, reproducible CI failure.
//
// Also worth noting: all of the above protection requires ctx to actually
// be cancelled or deadlined — it is the ctx-cancellation callback that
// does the killing. A caller that starts this exec handler's shell with
// context.Background() (as internal/agent/tools/bash.go's foreground path
// does) has no independent timeout of its own here; in practice it's
// bounded by whatever OUTER mechanism eventually cancels that context
// (turn cancellation, the stream watchdog, batch_stop for a backgrounded
// tool run), not by anything in this file.
func ProcessGroupExecHandler(killTimeout time.Duration, registerProcess func(int)) interp.ExecHandlerFunc {
	return func(ctx context.Context, args []string) error {
		hc := interp.HandlerCtx(ctx)
		path, err := interp.LookPathDir(hc.Dir, hc.Env, args[0])
		if err != nil {
			fmt.Fprintln(hc.Stderr, err)
			return interp.ExitStatus(127)
		}

		cmd := exec.Cmd{
			Path:   path,
			Args:   args,
			Env:    ExecEnvList(hc.Env),
			Dir:    hc.Dir,
			Stdin:  hc.Stdin,
			Stdout: hc.Stdout,
			Stderr: hc.Stderr,
		}
		IsolateProcess(&cmd)

		if launcher := RetainedLauncherFrom(ctx); launcher != nil {
			if handled, err := LaunchRetained(ctx, launcher, &cmd, registerProcess); handled {
				return RetainedCommandResult(ctx, hc.Stderr, err)
			}
		}
		return RunTree(ctx, hc.Stderr, &cmd, killTimeout, registerProcess)
	}
}

// RunTree runs cmd in its own session and kills its process group when ctx is
// done. cmd must not carry a cancel of its own.
func RunTree(ctx context.Context, stderr io.Writer, cmd *exec.Cmd, killTimeout time.Duration, registerProcess func(int)) error {
	IsolateProcess(cmd)
	err := cmd.Start()
	if err == nil {
		defer proctrack.TrackCommandGroup(cmd.Process.Pid)()
		if registerProcess != nil && cmd.Process != nil {
			registerProcess(cmd.Process.Pid)
		}
		killed := make(chan struct{})
		stopf := context.AfterFunc(ctx, func() {
			defer close(killed)
			group := -cmd.Process.Pid
			if killTimeout > 0 {
				// Signal the child's process group (negative PID) so
				// grandchildren also receive it.
				_ = syscall.Kill(group, syscall.SIGINT)
				for deadline := time.Now().Add(killTimeout); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
					if errors.Is(syscall.Kill(group, 0), syscall.ESRCH) {
						return
					}
				}
			}
			_ = syscall.Kill(group, syscall.SIGKILL)
		})

		err = cmd.Wait()
		// The escalation must finish before rush can exit.
		if !stopf() {
			<-killed
		}
		// Success with leftover output holders (only under WaitDelay).
		if errors.Is(err, exec.ErrWaitDelay) {
			err = nil
		}
	}

	return exitStatusFromError(ctx, stderr, err)
}

// CommandGuard keeps one started command's process group known to the CLI stop.
type CommandGuard struct{ release func() }

// Attach records the group of the started cmd, which must lead its own group.
func (g *CommandGuard) Attach(cmd *exec.Cmd) {
	g.release = proctrack.TrackCommandGroup(cmd.Process.Pid)
}

// Terminate is a no-op: the caller's group kill reaches the whole tree.
func (g *CommandGuard) Terminate() {}

// Detach forgets the group unless processes are still in it.
func (g *CommandGuard) Detach() {
	if g.release != nil {
		g.release()
	}
}

func KillRetainedProcess(pid int) error {
	err := syscall.Kill(-pid, syscall.SIGKILL)
	// ESRCH: the group is gone. EPERM: macOS refuses to signal a group whose
	// members have all exited but are not reaped yet (the group is ours).
	if err == syscall.ESRCH || err == syscall.EPERM {
		return nil
	}
	return err
}

// ExecEnvList converts an expand.Environ to the []string form that
// os/exec.Cmd.Env expects. Only exported string variables are included,
// matching what a real shell would pass to a child process.
func ExecEnvList(env expand.Environ) []string {
	var out []string
	env.Each(func(name string, vr expand.Variable) bool {
		if vr.Exported && vr.Kind == expand.String {
			out = append(out, name+"="+vr.Str)
		}
		return true
	})
	return out
}

func RetainedCommandResult(ctx context.Context, stderr io.Writer, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return exitStatusFromError(ctx, stderr, err)
}

// exitStatusFromError translates an exec error into an interp exit status,
// matching the conventions of interp.DefaultExecHandler. Extracted so the
// platform-specific exec handler stays focused on isolation mechanics.
func exitStatusFromError(ctx context.Context, stderr io.Writer, err error) error {
	if err == nil {
		return nil
	}
	switch err := err.(type) {
	case *exec.ExitError:
		if status, ok := err.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return interp.ExitStatus(128 + uint8(status.Signal()))
		}
		return interp.ExitStatus(uint8(err.ExitCode()))
	case *exec.Error:
		fmt.Fprintf(stderr, "%v\n", err)
		return interp.ExitStatus(127)
	default:
		return err
	}
}
