package queuecmd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/kit/sys/platform"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit"
	cliout "github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit/out"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/queue"
	"github.com/spf13/cobra"
)

// queueLockName returns the per-workspace queue lock file name (WS-1, #1142
// step C, P1 of docs/plans/2026-10-01-shared-data-dir.md): one queue.lock per
// checkout, so two linked worktrees sharing one data directory no longer block
// each other's `queue run` behind a single process-wide lock. A home process
// (workspaceRoot "") keeps the historical "queue.lock" name, so an existing
// installation's behaviour is byte-for-byte unchanged. The root is hashed to a
// short, fixed-length token because a raw checkout path has separators and
// other characters awkward in a file name; sha256 keeps the name deterministic
// (the same checkout gets the same lock on every run) and collision-resistant
// across the handful of checkouts a project realistically has.
func queueLockName(workspaceRoot string) string {
	if workspaceRoot == "" {
		return "queue.lock"
	}
	sum := sha256.Sum256([]byte(workspaceRoot))
	return fmt.Sprintf("queue-%s.lock", hex.EncodeToString(sum[:])[:16])
}

var queueCmd = &cobra.Command{
	Use:   "queue",
	Short: "Manage a persistent task queue for batched rush run invocations",
	Long: `The queue system allows batching multiple rush run prompts and
executing them sequentially or concurrently.

Workflow:
  1. rush queue add < prompt     — enqueue a task
  2. rush queue list              — inspect the queue
  3. rush queue run               — process pending tasks
  4. rush queue list              — see results`,
}

var queueAddCmd = &cobra.Command{
	Use:   "add",
	Args:  cobra.NoArgs,
	Short: "Add a task to the queue (reads prompt from stdin)",
	Long:  `Read a prompt from stdin and add it as a pending task to the queue.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		sessionID, _ := cmd.Flags().GetString("session")
		role, _ := cmd.Flags().GetString("role")
		maxCost, _ := cmd.Flags().GetFloat64("max-cost")
		maxTokens, _ := cmd.Flags().GetInt64("max-tokens")
		timeout, _ := cmd.Flags().GetDuration("timeout")
		promptFile, _ := cmd.Flags().GetString("prompt-file")

		var prompt string
		if promptFile != "" {
			bts, err := os.ReadFile(promptFile)
			if err != nil {
				return fmt.Errorf("failed to read prompt file: %w", err)
			}
			prompt = string(bts)
		} else {
			bts, err := io.ReadAll(os.Stdin)
			if err != nil {
				return fmt.Errorf("failed to read stdin: %w", err)
			}
			prompt = string(bts)
		}
		prompt = strings.TrimSpace(prompt)
		if prompt == "" {
			return fmt.Errorf("no prompt provided (pipe to stdin or use --prompt-file)")
		}

		a, err := cmdkit.SetupAppLite(cmd)
		if err != nil {
			return err
		}
		defer a.Shutdown()

		// WS-1 (#1142 step C): stamp the row with THIS checkout's workspace so
		// its own `queue run` claims it and another checkout's runner does not.
		// home is the single-source flag (config.WorkspaceHome(); false only for a
		// linked worktree on the shared data directory, SD-D #1143), never a
		// function of the root.
		q := queue.NewServiceWithWorkspace(a.DB(), config.WorkspaceRoot(a.Store().WorkingDir()), config.WorkspaceHome())
		var timeoutSec int64
		if timeout > 0 {
			timeoutSec = int64(timeout.Seconds())
		}
		id, err := q.Add(cmd.Context(), sessionID, prompt, role, maxCost, maxTokens, timeoutSec)
		if err != nil {
			return err
		}
		fmt.Println(id)
		return nil
	},
}

var queueListCmd = &cobra.Command{
	Use:   "list",
	Args:  cobra.NoArgs,
	Short: "List queue tasks",
	Long:  `List queue tasks, optionally filtered by --status (pending, running, done, failed, cancelled; exact match); --json prints one JSON object per task.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		status, _ := cmd.Flags().GetString("status")
		asJSON, _ := cmd.Flags().GetBool("json")

		a, err := cmdkit.SetupAppLite(cmd)
		if err != nil {
			return err
		}
		defer a.Shutdown()

		q := queue.NewService(a.DB())
		tasks, err := q.List(cmd.Context(), queue.TaskStatus(status))
		if err != nil {
			return err
		}

		if asJSON {
			enc := json.NewEncoder(os.Stdout)
			for _, t := range tasks {
				_ = enc.Encode(t)
			}
			return nil
		}

		tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "ID\tSTATUS\tSESSION\tCOST\tTOKENS\tCREATED")
		for _, t := range tasks {
			fmt.Fprintf(tw, "%s\t%s\t%s\t$%.4f\t%d\t%s\n",
				t.ID,
				t.Status,
				t.SessionID,
				t.Cost,
				t.Tokens,
				time.Unix(t.CreatedAt, 0).Format("2006-01-02 15:04"),
			)
		}
		return tw.Flush()
	},
}

var queueShowCmd = &cobra.Command{
	Use:   "show <task-id>",
	Short: "Show details of a single queue task",
	Long:  `Print one queue task's details (prompt, role, limits, status, results) by id. The prompt line is truncated to at most 200 terminal display cells.`,
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		a, err := cmdkit.SetupAppLite(cmd)
		if err != nil {
			return err
		}
		defer a.Shutdown()

		q := queue.NewService(a.DB())
		t, err := q.Get(cmd.Context(), args[0])
		if err != nil {
			return fmt.Errorf("task not found: %w", err)
		}

		fmt.Printf("ID:          %s\n", t.ID)
		fmt.Printf("Status:      %s\n", t.Status)
		fmt.Printf("Session:     %s\n", t.SessionID)
		fmt.Printf("Role:        %s\n", t.Role)
		fmt.Printf("Prompt:      %s\n", cliout.Truncate(t.Prompt, 200))
		fmt.Printf("Max Cost:    %.4f\n", t.MaxCost)
		fmt.Printf("Max Tokens:  %d\n", t.MaxTokens)
		fmt.Printf("Timeout:     %ds\n", t.TimeoutSec)
		fmt.Printf("Cost:        $%.4f\n", t.Cost)
		fmt.Printf("Tokens:      %d\n", t.Tokens)
		fmt.Printf("Exit Reason: %s\n", t.ExitReason)
		fmt.Printf("Created:     %s\n", time.Unix(t.CreatedAt, 0).Format(time.RFC3339))
		if t.StartedAt.Valid {
			fmt.Printf("Started:     %s\n", time.Unix(t.StartedAt.Int64, 0).Format(time.RFC3339))
		}
		if t.FinishedAt.Valid {
			fmt.Printf("Finished:    %s\n", time.Unix(t.FinishedAt.Int64, 0).Format(time.RFC3339))
		}
		return nil
	},
}

var queueRunCmd = &cobra.Command{
	Use:   "run",
	Args:  cobra.NoArgs,
	Short: "Process pending queue tasks by spawning rush run subprocesses",
	Long: `Acquire an exclusive lock and process pending tasks from the queue.

Each task is executed by spawning a ` + "`rush run`" + ` subprocess with the
task's prompt, role, cost limit, and timeout. Results (cost, tokens, exit
reason) are written back to the queue.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		concurrent, _ := cmd.Flags().GetInt("concurrent")
		stopOnFail, _ := cmd.Flags().GetBool("stop-on-fail")
		maxTasks, _ := cmd.Flags().GetInt("max-tasks")

		if concurrent < 1 {
			return fmt.Errorf("--concurrent must be >= 1")
		}

		a, err := cmdkit.SetupApp(cmd)
		if err != nil {
			return err
		}
		defer a.Shutdown()

		cwd, err := cmdkit.ResolveCwd(cmd)
		if err != nil {
			return err
		}

		// WS-1 (#1142 step C): this runner owns only its own workspace's queue
		// rows (queue.NewServiceWithWorkspace scopes ClaimPending/ReclaimRunning
		// by ownership) and takes a queue lock scoped to that same workspace, so
		// a linked worktree never contends on a home process's lock (and vice
		// versa) while both share one data directory.
		ws := config.WorkspaceRoot(cwd)

		// Use the already-resolved data directory from setupApp (honors
		// --data-dir AND any configured data_directory), not a re-read of
		// the raw --data-dir flag with a cwd-based fallback — the same
		// "prefer the raw flag" anti-pattern task #224 fixed in
		// sessions_kill.go (finding 1). A relative --data-dir combined
		// with a non-default --cwd used to diverge from what setupApp
		// itself resolved. See task #233.
		dataDir := a.Config().Options.DataDirectory

		// Acquire the queue lock. The name is per-workspace (queueLockName): a
		// home process keeps "queue.lock"; a linked worktree gets its own
		// "queue-<hash>.lock", so two checkouts' runners do not exclude each
		// other over a shared data directory.
		lockPath := filepath.Join(dataDir, queueLockName(ws))
		if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
			return err
		}
		release, err := acquireSpawnLock(lockPath)
		if err != nil {
			return fmt.Errorf("queue lock: %w (another runner may be active)", err)
		}
		defer release()

		q := queue.NewServiceWithWorkspace(a.DB(), ws, config.WorkspaceHome())
		ctx := cmd.Context()

		// Reclaim tasks orphaned in 'running' by a previous runner that
		// crashed, was killed, or lost its process before it could write
		// a final status. This is safe to do unconditionally right here
		// because we already hold queue.lock (acquireSpawnLock above),
		// and per queue.ReclaimRunning's doc comment that lock is
		// authoritative proof no other `queue run` is alive right now —
		// so every 'running' row at this point belongs to a dead
		// runner, never a live-but-busy one. See that doc comment for
		// why this does NOT use a lease/heartbeat/PID-liveness
		// threshold (task #269's lesson: time/PID-based reclaim can
		// steal from a runner merely busy on one long tool call).
		if reclaimed, rerr := q.ReclaimRunning(ctx); rerr != nil {
			return fmt.Errorf("failed to reclaim orphaned running tasks: %w", rerr)
		} else if reclaimed > 0 {
			fmt.Fprintf(os.Stderr, "reclaimed %d orphaned running task(s)\n", reclaimed)
		}

		processed := 0

		for maxTasks <= 0 || processed < maxTasks {

			limit := concurrent
			if maxTasks > 0 {
				remaining := maxTasks - processed
				if remaining < limit {
					limit = remaining
				}
			}

			tasks, err := q.ClaimPending(ctx, limit)
			if err != nil {
				return fmt.Errorf("failed to claim tasks: %w", err)
			}
			if len(tasks) == 0 {
				break
			}

			type taskResult struct {
				task       queue.Task
				sessionID  string
				cost       float64
				tokens     int64
				exitReason string
				err        error
			}
			ch := make(chan taskResult, len(tasks))

			batchErr := func() error {
				runCtx, runCancel := context.WithCancel(ctx)
				defer runCancel()

				for _, t := range tasks {
					go func(task queue.Task) {
						sessionID, cost, tokens, exitReason, runErr := runQueueTask(runCtx, cwd, dataDir, task)
						ch <- taskResult{task: task, sessionID: sessionID, cost: cost, tokens: tokens, exitReason: exitReason, err: runErr}
					}(t)
				}

				var firstErr error
				var statusErr error
				for range tasks {
					r := <-ch
					processed++
					finalStatus := queue.StatusDone
					if r.err != nil {
						slog.Error("queue task failed", "id", r.task.ID, "err", r.err)
						finalStatus = queue.StatusFailed
					}
					// Surface, never swallow: the pre-fix code did
					// `_ = q.UpdateStatus(...)` on both branches. A failed
					// status write here is worse than a failed task — the
					// row is left stuck in 'running' with no lease/heartbeat
					// to time it out (see queue.ReclaimRunning's doc comment
					// for why THIS process's own crash between here and its
					// next `queue run` invocation is exactly what that
					// reclaim path is for; a live DB error in this same
					// process must still be reported, not hidden). Record it
					// and keep draining the channel so every task still gets
					// its UpdateStatus attempt and every goroutine is
					// reaped, but remember to fail the command afterward.
					if uerr := q.UpdateStatusWithSession(ctx, r.task.ID, r.sessionID, finalStatus, r.cost, r.tokens, r.exitReason); uerr != nil {
						wrapped := fmt.Errorf("persist final status for task %s (%s): %w", r.task.ID, finalStatus, uerr)
						slog.Error("queue task status update failed", "id", r.task.ID, "status", finalStatus, "err", uerr)
						if statusErr == nil {
							statusErr = wrapped
						} else {
							statusErr = fmt.Errorf("%w; %w", statusErr, wrapped)
						}
					}
					if r.err != nil && stopOnFail && firstErr == nil {
						firstErr = fmt.Errorf("task %s failed: %w", r.task.ID, r.err)
						runCancel()
					}
				}
				// A status-persistence failure takes priority: it means the
				// task's outcome could not be recorded at all (stuck in
				// 'running' until the next `queue run` reclaims it), which
				// is a strictly worse outcome than a recorded task failure
				// and must not be masked by firstErr staying nil.
				if statusErr != nil {
					return statusErr
				}
				return firstErr
			}()
			if batchErr != nil {
				return batchErr
			}
		}

		fmt.Fprintf(os.Stderr, "processed %d task(s)\n", processed)
		return nil
	},
}

var queueRmCmd = &cobra.Command{
	Use:   "rm <task-id>",
	Short: "Remove a task from the queue",
	Long:  `Delete a queue task by id so ` + "`rush queue run`" + ` will no longer claim it. Only tasks in pending, done, failed or cancelled status are deleted; a running task is left in place.`,
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		a, err := cmdkit.SetupAppLite(cmd)
		if err != nil {
			return err
		}
		defer a.Shutdown()

		q := queue.NewService(a.DB())
		if err := q.Remove(cmd.Context(), args[0]); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "removed task %s\n", args[0])
		return nil
	},
}

var queueClearCmd = &cobra.Command{
	Use:   "clear",
	Args:  cobra.NoArgs,
	Short: "Clear tasks from the queue",
	Long:  `Delete queue tasks from the store. By default this deletes the pending, done, failed and cancelled tasks and leaves running tasks alone; with --status it deletes only the tasks whose status matches that exact status.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		status, _ := cmd.Flags().GetString("status")

		a, err := cmdkit.SetupAppLite(cmd)
		if err != nil {
			return err
		}
		defer a.Shutdown()

		q := queue.NewService(a.DB())
		var statuses []queue.TaskStatus
		if status != "" {
			statuses = []queue.TaskStatus{queue.TaskStatus(status)}
		}
		if err := q.Clear(cmd.Context(), statuses...); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "cleared queue\n")
		return nil
	},
}

// queueTaskExecOverride is a test-only seam for runQueueTask. When non-nil,
// it replaces the real platform.Command + execCmd.Output() call, letting a
// test intercept the spawned child's argv (e.g. to assert --data-dir
// forwarding) without spawning a real rush run subprocess. Always nil in
// production.
var queueTaskExecOverride func(args []string, cwd, prompt string) ([]byte, error)

// runQueueTask executes a single queue task by spawning rush run.
// Returns the resolved session ID, session cost/tokens, exit reason, and any error.
func runQueueTask(ctx context.Context, cwd, dataDir string, task queue.Task) (string, float64, int64, string, error) {
	sessionID := task.SessionID
	if sessionID == "" {
		sessionID = task.ID
	}

	// os.Executable() resolves to whatever binary the OS currently has
	// mapped under the canonical install path. Since deploy.go hot-swaps
	// that binary via rename-aside instead of killing live sessions (see
	// docs/plans/2026-07-29-relaunch-from-cache.md §7), a queued `rush
	// run` spawned from a long-lived parent always gets the CURRENT
	// canonical binary — the just-updated version, in the unlucky case —
	// never the version the parent itself was loaded from. This is
	// deliberate: it's the OS's default path-resolution behavior, not a
	// bug we're choosing not to fix. Resolving the parent's own path once
	// at startup would not "freeze" a version either (the same path just
	// points at different bytes after a hot swap), so pinning the child
	// to the parent's version was considered and rejected as incoherent.
	rushBin, err := os.Executable()
	if err != nil {
		return sessionID, 0, 0, "", err
	}

	role := "smart"
	if task.Role != "" {
		role = task.Role
	}
	cmdArgs := []string{
		"run",
		"--session", sessionID,
		"--json",
		"--role", role,
		"--data-dir", dataDir,
	}
	if task.MaxCost > 0 {
		cmdArgs = append(cmdArgs, "--max-cost", fmt.Sprintf("%.4f", task.MaxCost))
	}
	if task.MaxTokens > 0 {
		cmdArgs = append(cmdArgs, "--max-tokens", fmt.Sprintf("%d", task.MaxTokens))
	}
	if task.TimeoutSec > 0 {
		cmdArgs = append(cmdArgs, "--timeout", fmt.Sprintf("%ds", task.TimeoutSec))
	}

	// The child may print a complete JSON envelope before exiting non-zero.
	cost, tokens := 0.0, int64(0)
	exitReason := ""

	// mergeEnvelope folds a decoded child envelope into the outcome: it
	// overrides the fallback session ID, usage and exit reason with whatever
	// the envelope actually carries.
	mergeEnvelope := func(env queueRunEnvelope) {
		if env.SessionID != "" {
			sessionID = env.SessionID
		}
		if env.Usage.Session != nil {
			cost, tokens = env.Usage.Session.CostUSD, env.Usage.Session.TotalTokens
		} else {
			cost, tokens = env.Usage.DeltaCostUSD, env.Usage.DeltaTokens
		}
		if env.ExitReason != "" {
			exitReason = env.ExitReason
		}
	}

	var output []byte
	var execErr error
	if queueTaskExecOverride != nil {
		output, execErr = queueTaskExecOverride(cmdArgs, cwd, task.Prompt)
	} else {
		execCmd := platform.Command(ctx, rushBin, cmdArgs...)
		execCmd.Dir = cwd
		execCmd.Stdin = strings.NewReader(task.Prompt)
		output, execErr = execCmd.Output()
	}

	env, ok := decodeRunEnvelope(output)
	if ok {
		mergeEnvelope(env)
	}
	if execErr != nil {
		if exitErr, isExitErr := execErr.(*exec.ExitError); isExitErr {
			if exitReason == "" {
				exitReason = fmt.Sprintf("exit %d", exitErr.ExitCode())
			}
			stderr := cliout.Truncate(string(exitErr.Stderr), 512)
			diagnostic := ""
			if !ok {
				diagnostic = fmt.Sprintf(" (stdout excerpt: %q)", cliout.Truncate(string(output), 512))
			}
			if stderr == "" {
				return sessionID, cost, tokens, exitReason, fmt.Errorf("rush run failed%s: %w", diagnostic, execErr)
			}
			return sessionID, cost, tokens, exitReason, fmt.Errorf("rush run failed (stderr: %q)%s: %w", stderr, diagnostic, execErr)
		}
		return sessionID, cost, tokens, exitReason, fmt.Errorf("rush run failed (exec: %v): %w", execErr, execErr)
	}
	if !ok {
		excerpt := cliout.Truncate(string(output), 512)
		return sessionID, 0, 0, "", fmt.Errorf("parse rush run JSON output: %w (stdout excerpt: %q)", env.parseErr, excerpt)
	}
	return sessionID, cost, tokens, exitReason, nil
}

// queueRunEnvelope is the subset of the child `rush run --json` envelope the
// queue runner consumes (see internal/app/app_run_result.go for the producer).
type queueRunEnvelope struct {
	SessionID  string `json:"session_id"`
	ExitReason string `json:"exit_reason"`
	Usage      struct {
		DeltaTokens  int64   `json:"delta_tokens"`
		DeltaCostUSD float64 `json:"delta_cost_usd"`
		Session      *struct {
			TotalTokens int64   `json:"total_tokens"`
			CostUSD     float64 `json:"cost_usd"`
		} `json:"session"`
	} `json:"usage"`
	// parseErr is non-nil only when decoding failed.
	parseErr error
}

// decodeRunEnvelope decodes the child's full buffered stdout so large
// final_text fields cannot hide usage fields later in the envelope.
func decodeRunEnvelope(output []byte) (queueRunEnvelope, bool) {
	var env queueRunEnvelope
	if len(bytes.TrimSpace(output)) == 0 {
		env.parseErr = fmt.Errorf("child stdout is empty")
		return env, false
	}
	if jsonErr := json.Unmarshal(output, &env); jsonErr != nil {
		env.parseErr = jsonErr
		return env, false
	}
	return env, true
}

// NewQueueCmd returns the rush queueCmd command tree, registering its flags and children
// exactly once (former package init body; lane K2 of the sprint0 cmd split
// removed package init registration). The command object itself is a package
// var that only this constructor mutates.
var newQueueCmdOnce sync.Once

func NewQueueCmd() *cobra.Command {
	newQueueCmdOnce.Do(func() {
		queueAddCmd.Flags().String("session", "", "Session ID for the run (default: auto-generated from task ID)")
		queueAddCmd.Flags().String("role", "", "Model role forwarded verbatim to the spawned `rush run --role <role>` (queue run): smart | fast | worker | reviewer (default: smart)")
		queueAddCmd.Flags().Float64("max-cost", 0, "Abort if cost exceeds this value (USD)")
		queueAddCmd.Flags().Int64("max-tokens", 0, "Abort if tokens exceed this value")
		queueAddCmd.Flags().Duration("timeout", 0, "Timeout for the run (e.g. 10m)")
		queueAddCmd.Flags().String("prompt-file", "", "Read prompt from this file instead of stdin")

		queueListCmd.Flags().String("status", "", "Filter by status: pending|running|done|failed|cancelled")
		queueListCmd.Flags().Bool("json", false, "Emit NDJSON (one object per line)")

		queueRunCmd.Flags().Int("concurrent", 1, "Number of tasks to run concurrently")
		queueRunCmd.Flags().Bool("stop-on-fail", false, "Stop processing if any task fails")
		queueRunCmd.Flags().Int("max-tasks", 0, "Maximum number of tasks to process (0 = unlimited)")

		queueClearCmd.Flags().String("status", "", "Only clear tasks with this status")

		queueCmd.AddCommand(queueAddCmd, queueListCmd, queueShowCmd, queueRunCmd, queueRmCmd, queueClearCmd)
	})
	return cmdkit.DeepFreshCmd(queueCmd)
}
