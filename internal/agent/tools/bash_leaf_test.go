package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/safety/lockwrap"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/kit/sys/machinelock"
	"github.com/PHPCraftdream/rush/internal/kit/sys/shell/shellbg"
	"github.com/stretchr/testify/require"
)

func TestBashLeafForegroundEquality(t *testing.T) {
	tool := newBashToolForTest(t.TempDir())
	ctx := context.WithValue(t.Context(), SessionIDContextKey, "leaf-equality")
	for _, command := range []string{"echo equal", "printf err >&2; exit 7", "true", `echo "unclosed`} {
		p := BashParams{Command: command, Description: "same"}
		normal := runBashTool(t, tool, ctx, p)
		leaf := runBashTool(t, tool, WithShellLeaf(ctx, ShellLeaf{}), p)
		require.Equal(t, normal.Content, leaf.Content)
		require.Equal(t, normal.IsError, leaf.IsError)
		var a, b BashResponseMetadata
		require.NoError(t, json.Unmarshal([]byte(normal.Metadata), &a))
		require.NoError(t, json.Unmarshal([]byte(leaf.Metadata), &b))
		a.StartTime, a.EndTime, b.StartTime, b.EndTime = 0, 0, 0, 0
		require.Equal(t, a, b)
	}
}

func TestBashLeafGuardsAndPermissionOnce(t *testing.T) {
	for _, tc := range []struct {
		name, command string
		linked, allow bool
		calls         int
	}{
		{"blocked", "sudo echo denied", false, true, 0},
		{"agent", "claude", false, true, 0},
		{"git", "git checkout -- file", true, true, 0},
		{"permission", "printf denied", false, false, 1},
		{"allowed", "printf allowed", false, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.linked {
				dir = linkedWorktreeFixture(t)
			}
			tool, perms := newBashToolWithRecordingPerms(dir, tc.allow)
			ctx := context.WithValue(t.Context(), SessionIDContextKey, "leaf-policy")
			var handle *shellbg.BackgroundExecution
			response := runBashTool(t, tool, WithShellLeaf(ctx, ShellLeaf{OnStart: func(e *shellbg.BackgroundExecution) { handle = e }}), BashParams{Command: tc.command})
			require.Equal(t, tc.calls, perms.requestCount)
			if tc.name == "allowed" {
				require.NotNil(t, handle)
				require.NoError(t, handle.Dispose(t.Context()))
			} else {
				require.Nil(t, handle)
				require.True(t, response.IsError)
			}
		})
	}
}

func TestBashLeafCancellationWaitsDoneNoBackgroundEscape(t *testing.T) {
	dir := t.TempDir()
	manager := shellbg.NewBackgroundShellManager()
	t.Cleanup(func() { manager.Close(context.Background()) })
	tool := NewBashTool(&mockBashPermissionService{}, dir, &config.Attribution{TrailerStyle: config.TrailerStyleNone}, "test", nil, manager)
	base := context.WithValue(t.Context(), SessionIDContextKey, "leaf-cancel")
	ctx, cancel := context.WithCancel(base)
	defer cancel()
	started := make(chan *shellbg.BackgroundExecution, 1)
	ctx = WithShellLeaf(ctx, ShellLeaf{OnStart: func(e *shellbg.BackgroundExecution) { started <- e }})
	input, err := json.Marshal(BashParams{Command: "printf ready; sleep 30", RunInBackground: true, AutoBackgroundAfter: -1})
	require.NoError(t, err)
	returned := make(chan error, 1)
	response := make(chan fantasy.ToolResponse, 1)
	go func() {
		resp, err := tool.Run(ctx, fantasy.ToolCall{ID: "leaf", Name: BashToolName, Input: string(input)})
		response <- resp
		returned <- err
	}()
	var e *shellbg.BackgroundExecution
	select {
	case e = <-started:
	case <-returned:
		t.Fatal("LEAF_BACKGROUND_ESCAPE_BEFORE_ONSTART")
	case <-time.After(10 * time.Second):
		t.Fatal("leaf did not publish handle")
	}
	readCtx, readCancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer readCancel()
	chunk, err := e.ReadOutput(readCtx, 0)
	require.NoError(t, err)
	require.Equal(t, "ready", string(chunk.Data))
	select {
	case <-returned:
		t.Fatal("leaf escaped as background work")
	default:
	}
	cancel()
	select {
	case err := <-returned:
		require.ErrorIs(t, err, context.Canceled)
	case <-readCtx.Done():
		t.Fatal("cancelled leaf did not return")
	}
	select {
	case <-e.Done():
	default:
		t.Fatal("leaf returned before real done")
	}
	require.Contains(t, (<-response).Content, "ready")
	require.NoError(t, e.Dispose(t.Context()))
}

// isolateLockWrap points machine locks at a temp dir and returns the lock name.
func isolateLockWrap(t *testing.T, pattern, command string) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	t.Setenv("TMP", dir)
	t.Setenv("TEMP", dir)
	wrap, name := lockwrap.Decision([]string{pattern}, command, false)
	require.True(t, wrap)
	return name
}

// onlyLock is the single lock of an isolated lock directory.
func onlyLock() (machinelock.Entry, bool) {
	entries, err := machinelock.List()
	if err != nil || len(entries) != 1 {
		return machinelock.Entry{}, false
	}
	return entries[0], true
}

func TestRetainedLeafRunsUnderMachineLock(t *testing.T) {
	argv := argvParams(t, "output")
	for _, tc := range []struct {
		tool, pattern, command string
		params                 any
		background             bool
		build                  func(*testing.T, string) fantasy.AgentTool
		leaf                   func(context.Context, func()) context.Context
	}{
		{
			tool: BashToolName, pattern: "exact:echo lockleaf", command: "echo lockleaf",
			params: BashParams{Command: "echo lockleaf"},
			build: func(t *testing.T, pattern string) fantasy.AgentTool {
				return NewBashToolWithLockWrapPatterns(&mockBashPermissionService{}, t.TempDir(), &config.Attribution{TrailerStyle: config.TrailerStyleNone}, "test", nil, []string{pattern})
			},
			leaf: func(ctx context.Context, started func()) context.Context {
				return WithShellLeaf(ctx, ShellLeaf{OnStart: func(*shellbg.BackgroundExecution) { started() }})
			},
		},
		{
			// The flag must not bypass the lock: a leaf runs it as a job anyway.
			tool: BashToolName, pattern: "exact:echo lockleaf", command: "echo lockleaf", background: true,
			params: BashParams{Command: "echo lockleaf", RunInBackground: true},
			build: func(t *testing.T, pattern string) fantasy.AgentTool {
				return NewBashToolWithLockWrapPatterns(&mockBashPermissionService{}, t.TempDir(), &config.Attribution{TrailerStyle: config.TrailerStyleNone}, "test", nil, []string{pattern})
			},
			leaf: func(ctx context.Context, started func()) context.Context {
				return WithShellLeaf(ctx, ShellLeaf{OnStart: func(*shellbg.BackgroundExecution) { started() }})
			},
		},
		{
			tool: RunCommandToolName, pattern: "regex:.*argv_leaf_helper.*",
			command: RunCommandPermissionsParams{Program: argv.Program, Args: argv.Args}.RunAllowlistCommand(),
			params:  argv,
			build: func(t *testing.T, pattern string) fantasy.AgentTool {
				return newRunCommandToolForTest(t, t.TempDir(), pattern)
			},
			leaf: func(ctx context.Context, started func()) context.Context {
				return WithArgvLeaf(ctx, &ArgvLeaf{OnStart: func(*ArgvProcess) { started() }})
			},
		},
	} {
		for _, cancelWait := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/background=%v/cancel=%v", tc.tool, tc.background, cancelWait), func(t *testing.T) {
				name := isolateLockWrap(t, tc.pattern, tc.command)
				held, err := machinelock.Acquire(t.Context(), name, machinelock.Record{Command: "other"}, time.Minute)
				require.NoError(t, err)
				t.Cleanup(func() { _ = held.Release() })
				tool := tc.build(t, tc.pattern)
				input, err := json.Marshal(tc.params)
				require.NoError(t, err)

				ctx, cancel := context.WithCancel(context.WithValue(t.Context(), SessionIDContextKey, "leaf-lock"))
				defer cancel()
				// The holder record as seen when the leaf's process starts.
				started := make(chan bool, 1)
				ctx = tc.leaf(ctx, func() {
					entry, ok := onlyLock()
					started <- ok && entry.Holder != nil
				})
				type result struct {
					resp fantasy.ToolResponse
					err  error
				}
				done := make(chan result, 1)
				go func() {
					resp, err := tool.Run(ctx, fantasy.ToolCall{ID: "leaf", Name: tc.tool, Input: string(input)})
					done <- result{resp, err}
				}()

				require.Eventually(t, func() bool {
					entry, ok := onlyLock()
					return ok && len(entry.Waiters) == 1
				}, 30*time.Second, 20*time.Millisecond, "leaf never waited for the lock")
				require.Empty(t, started, "leaf started while another holder had the lock")

				if cancelWait {
					cancel()
				} else {
					require.NoError(t, held.Release())
				}
				var got result
				select {
				case got = <-done:
				case <-time.After(30 * time.Second):
					t.Fatal("leaf did not return")
				}
				if cancelWait {
					require.ErrorIs(t, got.err, context.Canceled)
					require.Empty(t, started)
					entry, ok := onlyLock()
					require.True(t, ok)
					require.Empty(t, entry.Waiters)
					return
				}
				require.NoError(t, got.err)
				require.False(t, got.resp.IsError, got.resp.Content)
				require.True(t, <-started, "lock was not held while the leaf ran")
				entries, err := machinelock.List()
				require.NoError(t, err)
				require.Empty(t, entries, "lock was not released")
			})
		}
	}
}

func TestRetainedLeafLockHolderIsChildProcess(t *testing.T) {
	argv := argvParams(t, "pid")
	shellCommand := fmt.Sprintf("%q %s pid", filepath.ToSlash(argv.Program), argvHelper)
	// read returns the leaf's first output.
	type read func(context.Context) ([]byte, error)
	for _, tc := range []struct {
		tool, pattern, command string
		params                 any
		build                  func(*testing.T, string) fantasy.AgentTool
		leaf                   func(context.Context, chan<- read) context.Context
	}{
		{
			tool: BashToolName, pattern: "regex:.*argv_leaf_helper.*", command: shellCommand,
			params: BashParams{Command: shellCommand},
			build: func(t *testing.T, pattern string) fantasy.AgentTool {
				return NewBashToolWithLockWrapPatterns(&mockBashPermissionService{}, t.TempDir(), &config.Attribution{TrailerStyle: config.TrailerStyleNone}, "test", nil, []string{pattern})
			},
			leaf: func(ctx context.Context, started chan<- read) context.Context {
				return WithShellLeaf(ctx, ShellLeaf{OnStart: func(e *shellbg.BackgroundExecution) {
					started <- func(ctx context.Context) ([]byte, error) {
						out, err := e.ReadOutput(ctx, 0)
						return out.Data, err
					}
				}})
			},
		},
		{
			tool:    RunCommandToolName,
			pattern: "regex:.*argv_leaf_helper.*",
			command: RunCommandPermissionsParams{Program: argv.Program, Args: argv.Args}.RunAllowlistCommand(),
			params:  argv,
			build: func(t *testing.T, pattern string) fantasy.AgentTool {
				return newRunCommandToolForTest(t, t.TempDir(), pattern)
			},
			leaf: func(ctx context.Context, started chan<- read) context.Context {
				return WithArgvLeaf(ctx, &ArgvLeaf{OnStart: func(p *ArgvProcess) {
					started <- func(ctx context.Context) ([]byte, error) {
						out, err := p.ReadOutput(ctx, 0)
						return out.Data, err
					}
				}})
			},
		},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			pattern := tc.pattern
			if pattern == "" {
				pattern = "regex:.*argv_leaf_helper.*"
			}
			isolateLockWrap(t, pattern, tc.command)
			tool := tc.build(t, pattern)
			input, err := json.Marshal(tc.params)
			require.NoError(t, err)
			ctx, cancel := context.WithCancel(context.WithValue(t.Context(), SessionIDContextKey, "leaf-holder"))
			defer cancel()
			started := make(chan read, 1)
			ctx = tc.leaf(ctx, started)
			done := make(chan struct{})
			go func() {
				defer close(done)
				_, _ = tool.Run(ctx, fantasy.ToolCall{ID: "leaf", Name: tc.tool, Input: string(input)})
			}()
			defer func() {
				cancel()
				select {
				case <-done:
				case <-time.After(30 * time.Second):
					t.Error("leaf did not return")
				}
			}()

			var output read
			select {
			case output = <-started:
			case <-time.After(30 * time.Second):
				t.Fatal("leaf did not start")
			}
			readCtx, readCancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer readCancel()
			data, err := output(readCtx)
			require.NoError(t, err)
			var pid int
			_, err = fmt.Sscanf(string(data), "pid=%d", &pid)
			require.NoError(t, err, string(data))

			require.Eventually(t, func() bool {
				entry, ok := onlyLock()
				return ok && entry.Holder != nil && entry.Holder.PID == pid && entry.Holder.OwnerPID == os.Getpid()
			}, 30*time.Second, 20*time.Millisecond, "holder record does not name the command's process")
		})
	}
}

func TestRetainedLeafLockForcesIdleLimit(t *testing.T) {
	isolateLockWrap(t, "exact:echo lockidle", "echo lockidle")
	ctx := WithBackgroundJobLimits(t.Context(), 0, 0)
	release, err := holdLeafLock(&ctx, "echo lockidle", []string{"exact:echo lockidle"})
	require.NoError(t, err)
	defer release()
	limits, ok := BackgroundJobLimitsFrom(ctx)
	require.True(t, ok)
	require.Equal(t, BackgroundJobLimits{IdleQuiet: lockwrap.IdleLimit}, limits)
}
