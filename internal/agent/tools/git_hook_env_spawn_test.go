package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/agent/safety/permission"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/kit/sync/pubsub"
	"github.com/PHPCraftdream/rush/internal/kit/sys/shell/shellbg"
	"github.com/stretchr/testify/require"
)

func foreignGitHookEnvironment(t *testing.T) {
	t.Helper()
	for _, name := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE"} {
		t.Setenv(name, filepath.Join(t.TempDir(), "foreign", name))
	}
}

// quotedShellPath keeps a Windows temp path intact inside a shell script.
func quotedShellPath(path string) string {
	return "'" + filepath.ToSlash(path) + "'"
}

func shellEnvProbe(out string) string {
	return "bash -c 'printf \"%s\\n%s\\n%s\\n\" \"${GIT_DIR-unset}\" \"${GIT_WORK_TREE-unset}\" \"${GIT_INDEX_FILE-unset}\"' > " + quotedShellPath(out)
}

func requireFilteredGitHookOutput(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "unset\nunset\nunset\n", strings.ReplaceAll(string(data), "\r\n", "\n"))
}

func TestBashForegroundDoesNotInheritGitHookEnvironment(t *testing.T) {
	foreignGitHookEnvironment(t)
	out := filepath.Join(t.TempDir(), "probe.txt")
	perms := &recordingPermissionService{Broker: pubsub.NewBroker[permission.PermissionRequest](), allow: true}
	tool := NewBashTool(perms, t.TempDir(), &config.Attribution{TrailerStyle: config.TrailerStyleNone}, "test-model", nil, shellbg.NewBackgroundShellManager())
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "git-hook-env")
	resp := runBashTool(t, tool, ctx, BashParams{Command: shellEnvProbe(out)})
	require.False(t, resp.IsError, resp.Content)
	requireFilteredGitHookOutput(t, out)
}

func TestBashBackgroundDoesNotInheritGitHookEnvironment(t *testing.T) {
	foreignGitHookEnvironment(t)
	out := filepath.Join(t.TempDir(), "probe.txt")
	manager := shellbg.NewBackgroundShellManager()
	perms := &recordingPermissionService{Broker: pubsub.NewBroker[permission.PermissionRequest](), allow: true}
	tool := NewBashTool(perms, t.TempDir(), &config.Attribution{TrailerStyle: config.TrailerStyleNone}, "test-model", nil, manager)
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "git-hook-env")
	resp := runBashTool(t, tool, ctx, BashParams{Command: shellEnvProbe(out), RunInBackground: true})
	require.False(t, resp.IsError, resp.Content)
	waitForGitHookProbe(t, out)
	requireFilteredGitHookOutput(t, out)
}

func TestBashForegroundPreservesCommandEnvironmentAssignments(t *testing.T) {
	foreignGitHookEnvironment(t)
	out := filepath.Join(t.TempDir(), "probe.txt")
	perms := &recordingPermissionService{Broker: pubsub.NewBroker[permission.PermissionRequest](), allow: true}
	tool := NewBashTool(perms, t.TempDir(), &config.Attribution{TrailerStyle: config.TrailerStyleNone}, "test-model", nil, shellbg.NewBackgroundShellManager())
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "git-hook-env")
	command := "GIT_DIR=command-dir GIT_WORK_TREE=command-tree GIT_INDEX_FILE=command-index bash -c 'printf \"%s\\n%s\\n%s\\n\" \"$GIT_DIR\" \"$GIT_WORK_TREE\" \"$GIT_INDEX_FILE\"' > " + quotedShellPath(out)
	resp := runBashTool(t, tool, ctx, BashParams{Command: command})
	require.False(t, resp.IsError, resp.Content)
	data, err := os.ReadFile(out)
	require.NoError(t, err)
	require.Equal(t, "command-dir\ncommand-tree\ncommand-index\n", strings.ReplaceAll(string(data), "\r\n", "\n"))
}

func TestRunCommandForegroundDoesNotInheritGitHookEnvironment(t *testing.T) {
	foreignGitHookEnvironment(t)
	out := filepath.Join(t.TempDir(), "probe.txt")
	tool := newRunCommandToolForTest(t, t.TempDir())
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "git-hook-env")
	resp := runRunCommandTool(t, tool, ctx, RunCommandParams{Program: "bash", Args: []string{"-c", "printf '%s\\n%s\\n%s\\n' \"${GIT_DIR-unset}\" \"${GIT_WORK_TREE-unset}\" \"${GIT_INDEX_FILE-unset}\" > " + quotedShellPath(out)}})
	require.False(t, resp.IsError, resp.Content)
	requireFilteredGitHookOutput(t, out)
}

func TestRunCommandForegroundPreservesCommandEnvironmentAssignments(t *testing.T) {
	foreignGitHookEnvironment(t)
	out := filepath.Join(t.TempDir(), "probe.txt")
	tool := newRunCommandToolForTest(t, t.TempDir())
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "git-hook-env")
	assignment := "GIT_DIR=command-dir GIT_WORK_TREE=command-tree GIT_INDEX_FILE=command-index bash -c 'printf \"%s\\n%s\\n%s\\n\" \"$GIT_DIR\" \"$GIT_WORK_TREE\" \"$GIT_INDEX_FILE\"' > " + quotedShellPath(out)
	resp := runRunCommandTool(t, tool, ctx, RunCommandParams{Program: "bash", Args: []string{"-c", assignment}})
	require.False(t, resp.IsError, resp.Content)
	data, err := os.ReadFile(out)
	require.NoError(t, err)
	require.Equal(t, "command-dir\ncommand-tree\ncommand-index\n", strings.ReplaceAll(string(data), "\r\n", "\n"))
}

func TestRunCommandBackgroundDoesNotInheritGitHookEnvironment(t *testing.T) {
	foreignGitHookEnvironment(t)
	out := filepath.Join(t.TempDir(), "probe.txt")
	tool := newRunCommandToolForTest(t, t.TempDir())
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "git-hook-env")
	ctx = WithArgvLeaf(ctx, &ArgvLeaf{})
	command := "printf '%s\\n%s\\n%s\\n' \"${GIT_DIR-unset}\" \"${GIT_WORK_TREE-unset}\" \"${GIT_INDEX_FILE-unset}\" > " + quotedShellPath(out)
	resp := runRunCommandTool(t, tool, ctx, RunCommandParams{Program: "bash", Args: []string{"-c", command}})
	require.False(t, resp.IsError, resp.Content)
	waitForGitHookProbe(t, out)
	requireFilteredGitHookOutput(t, out)
}

func waitForGitHookProbe(t *testing.T, path string) {
	t.Helper()
	require.Eventually(t, func() bool {
		data, err := os.ReadFile(path)
		return err == nil && strings.Count(string(data), "\n") >= 3
	}, 10*time.Second, 10*time.Millisecond, "background probe did not write output")
}
