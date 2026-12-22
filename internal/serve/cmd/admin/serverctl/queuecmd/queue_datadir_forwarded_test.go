package queuecmd

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdtest"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/queue"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestQueueRunCmdRun_ForwardsDataDirToSpawnedChild is the regression test for
// task #247: queueRunCmd's RunE resolves dataDir from the already-resolved
// a.Config().Options.DataDirectory (honoring an explicit --data-dir on the
// PARENT `queue run` invocation, or a configured data_directory — see
// queue_configured_datadir_test.go for that half), but runQueueTask — which
// spawns each task as its own `rush run --session ...` subprocess — never
// forwarded that resolved value on to the child. Each spawned child then
// re-resolved its OWN data dir from scratch starting at --cwd, which for an
// explicit parent --data-dir diverges from what the parent queue actually
// used: the child could read/write session state in a different DB than the
// one the queue claimed the task from.
//
// This seeds a parent `queue run` with an explicit --data-dir that differs
// from the cwd-based default (<cwd>/.rush), queues one task, runs the real
// queueRunCmd.RunE, and uses the queueTaskExecOverride test seam (queue.go)
// to intercept the argv that would have been passed to the spawned child
// rush run process — without actually spawning one — asserting
// "--data-dir <resolved-parent-dir>" is present verbatim.
func TestQueueRunCmdRun_ForwardsDataDirToSpawnedChild(t *testing.T) {
	root := NewQueueCmd()
	queueAddCmd := queueChild(t, root, "add")
	queueRunCmd := queueChild(t, root, "run")
	tmp := isolateConfigEnvForTests(t)

	origCwd, err := os.Getwd()
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.Chdir(origCwd) })

	projectDir := filepath.Join(tmp, "project")
	require.NoError(t, os.MkdirAll(projectDir, 0o755))

	// Explicit --data-dir on the PARENT, deliberately NOT <cwd>/.rush (the
	// default a child would independently re-derive if it ignored the
	// parent's resolved value entirely), so the two are trivially
	// distinguishable.
	explicitDataDir := filepath.Clean(filepath.Join(tmp, "explicit-parent-datadir"))

	ensureRootFlagStandIns(queueRunCmd, explicitDataDir)
	if f := queueRunCmd.Flags().Lookup("cwd"); f == nil {
		queueRunCmd.Flags().StringP("cwd", "c", "", "")
	}
	require.NoError(t, queueRunCmd.Flags().Set("cwd", projectDir))
	t.Cleanup(func() { _ = queueRunCmd.Flags().Set("cwd", "") })
	if f := queueRunCmd.Flags().Lookup("concurrent"); f == nil {
		queueRunCmd.Flags().Int("concurrent", 1, "")
	}
	require.NoError(t, queueRunCmd.Flags().Set("concurrent", "1"))
	require.NoError(t, queueRunCmd.Flags().Set("stop-on-fail", "false"))
	require.NoError(t, queueRunCmd.Flags().Set("max-tasks", "0"))
	queueRunCmd.SetContext(context.Background())

	// Seed one pending task directly via `queue add`'s own command so the
	// task exists for `queue run` to claim, exercising the same app/db seam
	// queueRunCmd.RunE itself will reopen.
	ensureRootFlagStandIns(queueAddCmd, explicitDataDir)
	if f := queueAddCmd.Flags().Lookup("cwd"); f == nil {
		queueAddCmd.Flags().StringP("cwd", "c", "", "")
	}
	require.NoError(t, queueAddCmd.Flags().Set("cwd", projectDir))
	t.Cleanup(func() { _ = queueAddCmd.Flags().Set("cwd", "") })
	queueAddCmd.SetContext(context.Background())

	oldStdin := os.Stdin
	r, w, err := os.Pipe()
	require.NoError(t, err)
	_, err = w.WriteString("hello from task #247 regression test")
	require.NoError(t, err)
	require.NoError(t, w.Close())
	os.Stdin = r
	addErr := queueAddCmd.RunE(queueAddCmd, nil)
	os.Stdin = oldStdin
	require.NoError(t, addErr)

	// Install the test-only exec seam (queue.go) to intercept the argv that
	// runQueueTask would otherwise hand to platform.Command/execCmd.Output,
	// capturing it instead of spawning a real `rush run` child process.
	var mu sync.Mutex
	var capturedArgs []string
	queueTaskExecOverride = func(args []string, cwd, prompt string) ([]byte, error) {
		mu.Lock()
		capturedArgs = append([]string(nil), args...)
		mu.Unlock()
		out, _ := json.Marshal(map[string]any{
			"cost_usd":    0.0,
			"tokens":      int64(0),
			"exit_reason": "done",
		})
		return out, nil
	}
	t.Cleanup(func() { queueTaskExecOverride = nil })

	stderr := cmdtest.CaptureStderr(t, func() {
		runErr := queueRunCmd.RunE(queueRunCmd, nil)
		require.NoError(t, runErr)
	})
	t.Logf("queue run stderr:\n%s", stderr)
	require.Contains(t, stderr, "processed 1 task(s)")

	mu.Lock()
	defer mu.Unlock()
	require.NotEmpty(t, capturedArgs, "queueTaskExecOverride must have been invoked for the queued task")

	found := false
	for i, a := range capturedArgs {
		if a == "--data-dir" && i+1 < len(capturedArgs) {
			require.Equal(t, explicitDataDir, capturedArgs[i+1],
				"spawned child's --data-dir must match the parent's own resolved data dir, not be omitted or re-derived")
			found = true
			break
		}
	}
	require.True(t, found, "spawned child argv must include --data-dir: %v", capturedArgs)

	waitForSQLiteHandleRelease(t, explicitDataDir)
}

// Tests for `rush queue add --fetch` persistence and forwarding: the
// fetch switch is stored on the task row and forwarded verbatim as
// `--fetch` to the spawned `rush run` by queue run.

// Revert-check: drop the worktree_fetch column/field and the flag value
// is lost between `queue add` and `queue run`.
func TestQueueAddFetchPersisted(t *testing.T) {
	env := newQueueTestEnv(t)
	addPrompt(t, env, "fetch lane", map[string]string{
		"worktree": "lane-f", "base": "main", "fetch": "true",
	})
	task := singleTask(t, env)
	assert.Equal(t, "lane-f", task.Worktree)
	assert.True(t, task.WorktreeFetch, "--fetch must be persisted on the task row")

	env2 := newQueueTestEnv(t)
	addPrompt(t, env2, "plain lane", map[string]string{"worktree": "lane-g"})
	assert.False(t, singleTask(t, env2).WorktreeFetch)
}

// Revert-check: accept --fetch without --worktree and the queued run has
// no worktree to fetch into.
func TestQueueAddFetchWithoutWorktreeRefused(t *testing.T) {
	env := newQueueTestEnv(t)
	err := addPromptErr(t, env, "p", map[string]string{"fetch": "true"})
	require.ErrorContains(t, err, "requires --worktree")
	assert.Empty(t, listJSON(t, env))
}

// Revert-check: drop the forwarding line in runQueueTaskOutcome and a
// queued --fetch task spawns rush run WITHOUT --fetch.
func TestQueueRunForwardsFetchToRushRun(t *testing.T) {
	env := newQueueTestEnv(t)
	var mu sync.Mutex
	var calls []capturedCall
	queueTaskExecOverride = func(args []string, cwd, prompt string) ([]byte, error) {
		mu.Lock()
		calls = append(calls, capturedCall{args: append([]string(nil), args...), prompt: prompt})
		mu.Unlock()
		return []byte(`{"session_id":"lane-h","exit_reason":"stop"}`), nil
	}

	addPrompt(t, env, "fetch lane", map[string]string{
		"worktree": "lane-h", "base": "main", "fetch": "true",
	})
	require.NoError(t, runQueue(t, env))

	mu.Lock()
	got := append([]capturedCall(nil), calls...)
	mu.Unlock()
	require.Len(t, got, 1)
	assert.Contains(t, got[0].args, "--fetch",
		"queue run must forward --fetch verbatim to rush run")
	consecutiveArgPairs(t, got[0].args, [][2]string{
		{"--worktree", "lane-h"}, {"--base", "main"},
	})
}

// Revert-check: forward --fetch unconditionally and non-fetch tasks
// change behavior.
func TestQueueRunNoFetchFlagWithoutFetch(t *testing.T) {
	env := newQueueTestEnv(t)
	var mu sync.Mutex
	var calls []capturedCall
	queueTaskExecOverride = func(args []string, cwd, prompt string) ([]byte, error) {
		mu.Lock()
		calls = append(calls, capturedCall{args: append([]string(nil), args...), prompt: prompt})
		mu.Unlock()
		return []byte(`{"session_id":"lane-i","exit_reason":"stop"}`), nil
	}

	addPrompt(t, env, "plain lane", map[string]string{"worktree": "lane-i"})
	require.NoError(t, runQueue(t, env))

	mu.Lock()
	got := append([]capturedCall(nil), calls...)
	mu.Unlock()
	require.Len(t, got, 1)
	assert.NotContains(t, got[0].args, "--fetch")
	task := singleTask(t, env)
	assert.False(t, task.WorktreeFetch)
}

// TestQueueRunCmdRun_ForwardsVerifyFlagsToSpawnedChild covers the fork patch
// (verify): the --verify* flags accepted by `queue add` are stored on the
// queue_tasks row and are appended verbatim to the spawned rush run argv in
// the same order they were given (--verify, --verify-rounds 0, --verify-lock,
// the two --verify-env pairs, --verify-timeout). An explicit --verify-rounds
// 0 must survive (it is a meaningful "verify once, no fix turn").
func TestQueueRunCmdRun_ForwardsVerifyFlagsToSpawnedChild(t *testing.T) {
	root := NewQueueCmd()
	queueAddCmd := queueChild(t, root, "add")
	queueRunCmd := queueChild(t, root, "run")
	tmp := isolateConfigEnvForTests(t)

	origCwd, err := os.Getwd()
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.Chdir(origCwd) })
	projectDir := filepath.Join(tmp, "project")
	require.NoError(t, os.MkdirAll(projectDir, 0o755))
	dataDir := filepath.Join(tmp, "parent-datadir")

	ensureRootFlagStandIns(queueRunCmd, dataDir)
	if f := queueRunCmd.Flags().Lookup("cwd"); f == nil {
		queueRunCmd.Flags().StringP("cwd", "c", "", "")
	}
	require.NoError(t, queueRunCmd.Flags().Set("cwd", projectDir))
	t.Cleanup(func() { _ = queueRunCmd.Flags().Set("cwd", "") })
	require.NoError(t, queueRunCmd.Flags().Set("concurrent", "1"))
	require.NoError(t, queueRunCmd.Flags().Set("stop-on-fail", "false"))
	require.NoError(t, queueRunCmd.Flags().Set("max-tasks", "0"))
	queueRunCmd.SetContext(context.Background())

	ensureRootFlagStandIns(queueAddCmd, dataDir)
	if f := queueAddCmd.Flags().Lookup("cwd"); f == nil {
		queueAddCmd.Flags().StringP("cwd", "c", "", "")
	}
	require.NoError(t, queueAddCmd.Flags().Set("cwd", projectDir))
	t.Cleanup(func() { _ = queueAddCmd.Flags().Set("cwd", "") })
	require.NoError(t, queueAddCmd.Flags().Set("verify", "go test ./..."))
	require.NoError(t, queueAddCmd.Flags().Set("verify-rounds", "0"))
	require.NoError(t, queueAddCmd.Flags().Set("verify-lock", "w406-verify"))
	require.NoError(t, queueAddCmd.Flags().Set("verify-env", "GOFLAGS=-count=1"))
	require.NoError(t, queueAddCmd.Flags().Set("verify-env", "WV_PROBE=1"))
	require.NoError(t, queueAddCmd.Flags().Set("verify-timeout", "5m"))
	queueAddCmd.SetContext(context.Background())

	// Queue the task via `queue add`'s own RunE (stdin prompt).
	oldStdin := os.Stdin
	r, w, err := os.Pipe()
	require.NoError(t, err)
	_, err = w.WriteString("verify forwarding task")
	require.NoError(t, err)
	require.NoError(t, w.Close())
	os.Stdin = r
	addErr := queueAddCmd.RunE(queueAddCmd, nil)
	os.Stdin = oldStdin
	require.NoError(t, r.Close())
	require.NoError(t, addErr)

	var mu sync.Mutex
	var capturedArgs []string
	queueTaskExecOverride = func(args []string, cwd, prompt string) ([]byte, error) {
		mu.Lock()
		capturedArgs = append([]string(nil), args...)
		mu.Unlock()
		out, _ := json.Marshal(map[string]any{"exit_reason": "done"})
		return out, nil
	}
	t.Cleanup(func() { queueTaskExecOverride = nil })

	stderr := cmdtest.CaptureStderr(t, func() {
		runErr := queueRunCmd.RunE(queueRunCmd, nil)
		require.NoError(t, runErr)
	})
	require.Contains(t, stderr, "processed 1 task(s)")

	mu.Lock()
	defer mu.Unlock()
	// The verbatim, ordered tail of the spawned argv.
	want := []string{
		"--verify", "go test ./...",
		"--verify-rounds", "0",
		"--verify-lock", "w406-verify",
		"--verify-env", "GOFLAGS=-count=1",
		"--verify-env", "WV_PROBE=1",
		"--verify-timeout", "5m0s",
	}
	// Order: the verify block appears contiguously at the argv tail.
	require.Equal(t, want, capturedArgs[len(capturedArgs)-len(want):],
		"verify flags must be forwarded verbatim, in order, at the argv tail: %v", capturedArgs)

	waitForSQLiteHandleRelease(t, dataDir)
}

// TestQueueTaskVerifyPersistenceRoundTrip checks the typed verify fields on
// the row (fork patch (verify)): AddTask stores them, Get returns them, the
// explicit --verify-rounds 0 survives as a non-NULL 0, and VerifyEnvPairs
// splits the stored newline-joined pairs back apart.
func TestQueueTaskVerifyPersistenceRoundTrip(t *testing.T) {
	db := setupTestDB(t)
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	q := queue.NewService(db)
	id, err := q.AddTask(ctx, queue.Task{
		Prompt:        "verify task",
		VerifyCommand: "go test ./...",
		VerifyRounds:  sql.NullInt64{Int64: 0, Valid: true},
		VerifyLock:    "w406-verify",
		VerifyEnv:     "GOFLAGS=-count=1\nWV_PROBE=1",
		VerifyTimeout: "5m0s",
	})
	require.NoError(t, err)
	stored, err := q.Get(ctx, id)
	require.NoError(t, err)
	require.Equal(t, "go test ./...", stored.VerifyCommand)
	require.True(t, stored.VerifyRounds.Valid)
	require.Equal(t, int64(0), stored.VerifyRounds.Int64, "an explicit --verify-rounds 0 must survive")
	require.Equal(t, "w406-verify", stored.VerifyLock)
	require.Equal(t, "GOFLAGS=-count=1\nWV_PROBE=1", stored.VerifyEnv)
	require.Equal(t, []string{"GOFLAGS=-count=1", "WV_PROBE=1"}, stored.VerifyEnvPairs())
	require.Equal(t, "5m0s", stored.VerifyTimeout)

	// A task without --verify keeps every verify field zero-valued and
	// forwards nothing.
	plain, err := q.AddTask(ctx, queue.Task{Prompt: "plain task"})
	require.NoError(t, err)
	storedPlain, err := q.Get(ctx, plain)
	require.NoError(t, err)
	require.Empty(t, storedPlain.VerifyCommand)
	require.False(t, storedPlain.VerifyRounds.Valid)
	require.Equal(t, []string{"run"}, appendVerifyTaskArgs([]string{"run"}, storedPlain),
		"a task without --verify forwards no verify flags")
}

// runoptsTestConfigJSON is a minimal rush.json valid for SetupAppLite and
// config.ReviewerModelConfigured (withReviewer selects the models.reviewer
// entry that arms --until-review-pass).
func runoptsTestConfigJSON(withReviewer bool) string {
	reviewer := ""
	if withReviewer {
		reviewer = `,"reviewer":{"provider":"local","model":"r"}`
	}
	return `{"options":{"disable_default_providers":true},"providers":{"local":{"id":"local","name":"Local","type":"openai-compat","base_url":"http://127.0.0.1:1","api_key":"test-only","discover_models":false,"models":[{"id":"m","name":"M","context_window":200000,"default_max_tokens":128},{"id":"r","name":"R","context_window":200000,"default_max_tokens":128}]}},"models":{"smart":{"provider":"local","model":"m"},"fast":{"provider":"local","model":"m"}` + reviewer + `}}`
}

// resetRunOptsFlags registers a t.Cleanup that resets the run-input flags on
// the given `queue add` command object. NewQueueCmd() returns package-level
// command objects, so flags set by one test would otherwise leak into later
// tests in this package.
func resetRunOptsFlags(t *testing.T, add *cobra.Command) {
	t.Cleanup(func() {
		resetStringFlag := func(name, val string) {
			if f := add.Flags().Lookup(name); f != nil {
				f.Value.Set(val)
				f.Changed = false
			}
		}
		resetSliceFlag := func(name string) {
			if f := add.Flags().Lookup(name); f != nil {
				if sv, ok := f.Value.(pflag.SliceValue); ok {
					_ = sv.Replace(nil)
				}
				f.Changed = false
			}
		}
		resetStringFlag("until-review-pass", "false")
		resetStringFlag("max-attempts", "3")
		resetSliceFlag("prompt-file")
		resetSliceFlag("system-prompt-include")
		resetStringFlag("role", "")
	})
}

// TestQueueAddStoresAndRunForwardsRunOptsFlags covers the fork patch
// (runopts) end to end: `queue add` reads the shared run-input flags via
// runopts.Read (repeatable --prompt-file becomes the prompt, stdin is NOT
// consumed), stores them on the row and `queue run` forwards them verbatim
// to the spawned rush run argv (--until-review-pass, --max-attempts 5, the
// --system-prompt-include path) after the stored flags.
func TestQueueAddStoresAndRunForwardsRunOptsFlags(t *testing.T) {
	tmp := isolateConfigEnvForTests(t)

	origCwd, err := os.Getwd()
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.Chdir(origCwd) })

	projectDir := filepath.Join(tmp, "project")
	dataDir := filepath.Join(projectDir, ".rush")
	require.NoError(t, os.MkdirAll(dataDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dataDir, "rush.json"), []byte(runoptsTestConfigJSON(true)), 0o644))

	prompt1 := filepath.Join(tmp, "prompt1.md")
	prompt2 := filepath.Join(tmp, "prompt2.md")
	rules := filepath.Join(tmp, "rules.md")
	require.NoError(t, os.WriteFile(prompt1, []byte("PART-ONE\n"), 0o644))
	require.NoError(t, os.WriteFile(prompt2, []byte("PART-TWO\n"), 0o644))
	require.NoError(t, os.WriteFile(rules, []byte("RULE-MARKER\n"), 0o644))

	root := NewQueueCmd()
	add := queueChild(t, root, "add")
	run := queueChild(t, root, "run")

	for _, cmd := range []*cobra.Command{add, run} {
		ensureRootFlagStandIns(cmd, dataDir)
		if f := cmd.Flags().Lookup("cwd"); f == nil {
			cmd.Flags().StringP("cwd", "c", "", "")
		}
		require.NoError(t, cmd.Flags().Set("cwd", projectDir))
	}
	t.Cleanup(func() { _ = add.Flags().Set("cwd", "") })
	t.Cleanup(func() { _ = run.Flags().Set("cwd", "") })

	require.NoError(t, add.Flags().Set("role", "smart"))
	require.NoError(t, add.Flags().Set("until-review-pass", "true"))
	require.NoError(t, add.Flags().Set("max-attempts", "5"))
	require.NoError(t, add.Flags().Set("prompt-file", prompt1))
	require.NoError(t, add.Flags().Set("prompt-file", prompt2))
	require.NoError(t, add.Flags().Set("system-prompt-include", rules))
	resetRunOptsFlags(t, add)

	// Stdin carries content that must NOT become the prompt: a passed
	// --prompt-file wins and stdin is never read.
	oldStdin := os.Stdin
	r, w, err := os.Pipe()
	require.NoError(t, err)
	_, err = w.WriteString("SHOULD-NOT-READ")
	require.NoError(t, err)
	os.Stdin = r
	t.Cleanup(func() {
		os.Stdin = oldStdin
		_ = r.Close()
		_ = w.Close()
	})
	add.SetContext(context.Background())
	addErr := add.RunE(add, nil)
	require.NoError(t, addErr)

	require.NoError(t, run.Flags().Set("concurrent", "1"))
	require.NoError(t, run.Flags().Set("stop-on-fail", "false"))
	require.NoError(t, run.Flags().Set("max-tasks", "0"))
	run.SetContext(context.Background())

	var mu sync.Mutex
	var capturedArgs []string
	var capturedPrompt string
	queueTaskExecOverride = func(args []string, cwd, prompt string) ([]byte, error) {
		mu.Lock()
		capturedArgs = append([]string(nil), args...)
		capturedPrompt = prompt
		mu.Unlock()
		out, _ := json.Marshal(map[string]any{
			"cost_usd":    0,
			"tokens":      0,
			"exit_reason": "done",
		})
		return out, nil
	}
	t.Cleanup(func() { queueTaskExecOverride = nil })

	stderr := cmdtest.CaptureStderr(t, func() {
		runErr := run.RunE(run, nil)
		require.NoError(t, runErr)
	})
	require.Contains(t, stderr, "processed 1 task(s)")

	mu.Lock()
	defer mu.Unlock()
	untilIdx := indexOf(capturedArgs, "--until-review-pass")
	maxIdx := indexOf(capturedArgs, "--max-attempts")
	attemptsIdx := maxIdx + 1
	includeIdx := indexOf(capturedArgs, "--system-prompt-include")
	require.GreaterOrEqual(t, untilIdx, 0, "argv must forward --until-review-pass: %v", capturedArgs)
	require.Greater(t, maxIdx, untilIdx, "--max-attempts must follow --until-review-pass: %v", capturedArgs)
	require.Equal(t, "5", capturedArgs[attemptsIdx], "--max-attempts value must be forwarded verbatim")
	require.Greater(t, includeIdx, attemptsIdx, "--system-prompt-include must follow the retry flags: %v", capturedArgs)
	require.Equal(t, rules, capturedArgs[includeIdx+1])
	require.Equal(t, "PART-ONE\n\nPART-TWO", capturedPrompt,
		"prompt must be the --prompt-file files in order (one blank line apart); stdin must NOT be included")

	waitForSQLiteHandleRelease(t, dataDir)
}

// indexOf returns the first index of needle in haystack, or -1.
func indexOf(haystack []string, needle string) int {
	for i, s := range haystack {
		if s == needle {
			return i
		}
	}
	return -1
}

// TestQueueAddUntilReviewPassRefusalsChangeNothing proves every
// --until-review-pass refusal happens inside runopts.Read BEFORE any state
// changes: no queue database is created, no session or queue row is written
// and the data directory is left exactly as it was.
func TestQueueAddUntilReviewPassRefusalsChangeNothing(t *testing.T) {
	tmp := isolateConfigEnvForTests(t)

	origCwd, err := os.Getwd()
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.Chdir(origCwd) })

	// Subtest 1: --role reviewer is refused and no file appears next to the
	// existing config.
	t.Run("reviewer role refused", func(t *testing.T) {
		projectDir := filepath.Join(tmp, "project-reviewer")
		dataDir := filepath.Join(projectDir, ".rush")
		require.NoError(t, os.MkdirAll(dataDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dataDir, "rush.json"), []byte(runoptsTestConfigJSON(true)), 0o644))

		root := NewQueueCmd()
		add := queueChild(t, root, "add")
		ensureRootFlagStandIns(add, dataDir)
		if f := add.Flags().Lookup("cwd"); f == nil {
			add.Flags().StringP("cwd", "c", "", "")
		}
		require.NoError(t, add.Flags().Set("cwd", projectDir))
		t.Cleanup(func() { _ = add.Flags().Set("cwd", "") })
		require.NoError(t, add.Flags().Set("role", "reviewer"))
		require.NoError(t, add.Flags().Set("until-review-pass", "true"))
		resetRunOptsFlags(t, add)

		err := add.RunE(add, nil)
		require.ErrorContains(t, err, "--role reviewer")

		entries, err := os.ReadDir(dataDir)
		require.NoError(t, err)
		require.Len(t, entries, 1)
		require.Equal(t, "rush.json", entries[0].Name())
	})

	// Subtest 2: a missing reviewer model is refused and the not-yet-existing
	// data dir path is never created.
	t.Run("missing reviewer refused", func(t *testing.T) {
		projectDir2 := filepath.Join(tmp, "project-noreviewer")
		require.NoError(t, os.MkdirAll(projectDir2, 0o755))
		dataDir2 := filepath.Join(projectDir2, ".rush")
		require.NoError(t, os.MkdirAll(dataDir2, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dataDir2, "rush.json"), []byte(runoptsTestConfigJSON(false)), 0o644))
		untouchedData := filepath.Join(tmp, "untouched-data")

		root := NewQueueCmd()
		add := queueChild(t, root, "add")
		ensureRootFlagStandIns(add, untouchedData)
		if f := add.Flags().Lookup("cwd"); f == nil {
			add.Flags().StringP("cwd", "c", "", "")
		}
		require.NoError(t, add.Flags().Set("cwd", projectDir2))
		t.Cleanup(func() { _ = add.Flags().Set("cwd", "") })
		require.NoError(t, add.Flags().Set("role", "smart"))
		require.NoError(t, add.Flags().Set("until-review-pass", "true"))

		err := add.RunE(add, nil)
		require.ErrorContains(t, err, "no reviewer model is configured")
		require.ErrorContains(t, err, "models.reviewer")

		_, err = os.Stat(untouchedData)
		require.True(t, os.IsNotExist(err), "the untouched data dir must never be created")
		entries, err := os.ReadDir(projectDir2)
		require.NoError(t, err)
		require.Len(t, entries, 1, "the project dir must gain no database or session state")
		require.Equal(t, ".rush", entries[0].Name())
	})

	// Subtest 3: an out-of-range --max-attempts is refused in the
	// reviewer-configured project and no file appears beyond the config.
	t.Run("max attempts out of range refused", func(t *testing.T) {
		projectDir3 := filepath.Join(tmp, "project-maxattempts")
		dataDir3 := filepath.Join(projectDir3, ".rush")
		require.NoError(t, os.MkdirAll(dataDir3, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dataDir3, "rush.json"), []byte(runoptsTestConfigJSON(true)), 0o644))

		root := NewQueueCmd()
		add := queueChild(t, root, "add")
		ensureRootFlagStandIns(add, dataDir3)
		if f := add.Flags().Lookup("cwd"); f == nil {
			add.Flags().StringP("cwd", "c", "", "")
		}
		require.NoError(t, add.Flags().Set("cwd", projectDir3))
		t.Cleanup(func() { _ = add.Flags().Set("cwd", "") })
		require.NoError(t, add.Flags().Set("role", "smart"))
		require.NoError(t, add.Flags().Set("until-review-pass", "true"))
		require.NoError(t, add.Flags().Set("max-attempts", "11"))
		resetRunOptsFlags(t, add)

		err := add.RunE(add, nil)
		require.ErrorContains(t, err, "between 1 and 10")
		require.ErrorContains(t, err, "11")

		entries, err := os.ReadDir(dataDir3)
		require.NoError(t, err)
		require.Len(t, entries, 1)
		require.Equal(t, "rush.json", entries[0].Name())
	})
}

// An empty --prompt-file is refused; it must not fall back to reading stdin.
func TestQueueAddEmptyPromptFileDoesNotReadStdin(t *testing.T) {
	tmp := isolateConfigEnvForTests(t)
	t.Chdir(tmp)
	dataDir := filepath.Join(tmp, ".rush")
	require.NoError(t, os.MkdirAll(dataDir, 0o755))
	empty := filepath.Join(tmp, "empty.md")
	require.NoError(t, os.WriteFile(empty, []byte("\n"), 0o644))

	add := queueChild(t, NewQueueCmd(), "add")
	ensureRootFlagStandIns(add, dataDir)
	resetRunOptsFlags(t, add)
	require.NoError(t, add.Flags().Set("role", "smart"))
	require.NoError(t, add.Flags().Set("prompt-file", empty))

	oldStdin := os.Stdin
	r, w, err := os.Pipe()
	require.NoError(t, err)
	_, err = w.WriteString("FROM-STDIN")
	require.NoError(t, err)
	require.NoError(t, w.Close())
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = oldStdin; _ = r.Close() })
	add.SetContext(context.Background())
	require.ErrorContains(t, add.RunE(add, nil), "no prompt provided")
}
