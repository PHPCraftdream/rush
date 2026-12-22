package clipstream

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/provider/cliprovider/clipspec"
	"github.com/stretchr/testify/require"
)

func TestCLIProviderChildDoesNotInheritGitHookEnvironment(t *testing.T) {
	for _, name := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE"} {
		t.Setenv(name, filepath.Join(t.TempDir(), "foreign", name))
	}
	out := filepath.Join(t.TempDir(), "provider-env.txt")
	t.Setenv(gitHookEnvHelperEnv, out)
	self, err := os.Executable()
	require.NoError(t, err)
	spec := CLISpec{
		ModelID: "git-hook-env-test", ModelName: "Git Hook Env Test", Binary: self,
		BuildArgs:     func(bool) []string { return nil },
		NewPartParser: clipspec.GeminiPartParser,
		NoPTY:         true,
	}
	m := &cliModel{spec: spec, workingDir: t.TempDir()}
	stream, err := m.Stream(context.Background(), fantasy.Call{Prompt: fantasy.Prompt{fantasy.NewUserMessage("probe")}})
	require.NoError(t, err)
	for range stream { // the probe prints nothing; only the file it writes matters
	}
	data, err := os.ReadFile(out)
	require.NoError(t, err)
	require.Empty(t, data, "provider child received inherited Git hook variables")
}

func TestCLIProviderPTYChildDoesNotInheritGitHookEnvironment(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix PTY spawn")
	}
	require.False(t, testDisablePTY, "Unix PTY must not be globally disabled")
	for _, name := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE"} {
		t.Setenv(name, filepath.Join(t.TempDir(), "foreign", name))
	}
	out := filepath.Join(t.TempDir(), "provider-pty-env.txt")
	t.Setenv(gitHookEnvHelperEnv, out)
	self, err := os.Executable()
	require.NoError(t, err)
	spec := CLISpec{
		ModelID: "git-hook-env-pty-test", ModelName: "Git Hook Env PTY Test", Binary: self,
		BuildArgs:     func(bool) []string { return nil },
		NewPartParser: clipspec.GeminiPartParser,
		NoPTY:         false,
	}
	m := &cliModel{spec: spec, workingDir: t.TempDir()}
	stream, err := m.Stream(context.Background(), fantasy.Call{Prompt: fantasy.Prompt{fantasy.NewUserMessage("probe")}})
	require.NoError(t, err)
	for range stream { // the probe prints nothing; only the file it writes matters
	}
	data, err := os.ReadFile(out)
	require.NoError(t, err)
	require.Equal(t, "PTY", string(data), "PTY provider child did not reach a PTY or received inherited Git hook variables")
}
