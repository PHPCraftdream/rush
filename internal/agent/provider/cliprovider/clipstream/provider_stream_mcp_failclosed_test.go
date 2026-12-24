package clipstream

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/provider/cliprovider/clipspec"
	"github.com/PHPCraftdream/rush/internal/agent/provider/cliprovider/cliptool"
	"github.com/PHPCraftdream/rush/internal/agent/safety/permission"
	"github.com/PHPCraftdream/rush/internal/kit/sync/csync"
	"github.com/stretchr/testify/require"
)

func TestStartStreamMCPPermissionSetupFailsClosedWithoutSession(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(*CLISpec)
	}{
		{"qwen", func(spec *CLISpec) { spec.QwenMCPIntegration = true }},
		{"gemini", func(spec *CLISpec) { spec.GeminiMCPIntegration = true }},
		{"codex", func(spec *CLISpec) { spec.CodexMCPIntegration = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateHomeDir(t)
			wd := t.TempDir()
			require.NoError(t, os.MkdirAll(filepath.Join(wd, ".rush"), 0o755))
			tmpDir := t.TempDir()
			t.Setenv("TMPDIR", tmpDir)
			t.Setenv("TMP", tmpDir)
			t.Setenv("TEMP", tmpDir)
			started := false
			const modelID = "test-model"
			spec := CLISpec{ModelID: modelID, Binary: "unused", NoPTY: true, BuildArgs: func(bool) []string { return nil }}
			tc.set(&spec)
			model := &cliModel{
				spec: spec, perms: &recordingMCPPermissionService{}, workingDir: wd,
				streamProcess: func(bool, []string) procHandle {
					started = true
					return procHandle{stdout: strings.NewReader(""), kill: func() {}, wait: func() (string, error) { return "", nil }}
				},
			}
			_, err := model.StartStream(t.Context(), fantasy.Call{})
			require.ErrorContains(t, err, "configured permission MCP server is unavailable for "+modelID)
			require.ErrorContains(t, err, "MCP server requires a session ID when permissions are enabled")
			require.False(t, started, "CLI process must not start when permissions cannot be routed through MCP")
			for _, pattern := range []string{"rush-qwen-mcp-*", "rush-gemini-mcp-*"} {
				matches, err := filepath.Glob(filepath.Join(tmpDir, pattern))
				require.NoError(t, err)
				require.Empty(t, matches, "unexpected MCP artifact matching %s", pattern)
			}
		})
	}
}

func TestStartStreamMCPIntegrationWithoutPermissionsOrBridgeStarts(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(*CLISpec)
	}{
		{"qwen", func(spec *CLISpec) { spec.QwenMCPIntegration = true }},
		{"gemini", func(spec *CLISpec) { spec.GeminiMCPIntegration = true }},
		{"codex", func(spec *CLISpec) { spec.CodexMCPIntegration = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateHomeDir(t)
			wd := t.TempDir()
			require.NoError(t, os.MkdirAll(filepath.Join(wd, ".rush"), 0o755))
			tmpDir := t.TempDir()
			t.Setenv("TMPDIR", tmpDir)
			t.Setenv("TMP", tmpDir)
			t.Setenv("TEMP", tmpDir)
			started := false
			spec := CLISpec{Binary: "unused", NoPTY: true, BuildArgs: func(bool) []string { return nil }}
			tc.set(&spec)
			model := &cliModel{
				spec: spec, workingDir: wd,
				streamProcess: func(bool, []string) procHandle {
					started = true
					return procHandle{stdout: strings.NewReader(""), kill: func() {}, wait: func() (string, error) { return "", nil }}
				},
			}
			stream, err := model.StartStream(t.Context(), fantasy.Call{})
			require.NoError(t, err)
			require.True(t, started, "CLI process should start when MCP permissions and bridge are not configured")
			stream.Stream()(func(fantasy.StreamPart) bool { return true })
		})
	}
}

// isolateHomeDir is a local copy of the clipmcp test helper
// (clipmcp/mcp_dereg_race_test.go): the MCP registration paths below write
// to ~/.qwen and ~/.gemini, so each test gets an isolated home directory.
func isolateHomeDir(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)        // POSIX
	t.Setenv("USERPROFILE", home) // Windows
	t.Setenv("HOMEDRIVE", "")     // avoid HOMEDRIVE+HOMEPATH overriding USERPROFILE on some Windows Go versions
	t.Setenv("HOMEPATH", "")
	return home
}

func TestStartStreamRunPolicyOnCLI(t *testing.T) {
	const sessionID = "run-policy-session"
	for _, tc := range []struct {
		modelID              string
		restrict, writeScope bool
		refused              bool
	}{
		{modelID: "cli-codex-gpt-5-5", restrict: true, refused: true},
		{modelID: "cli-gemini-pro", restrict: true, refused: true},
		{modelID: "cli-qwen", restrict: true, refused: true},
		{modelID: "cli-codex-gpt-5-5", writeScope: true, refused: true},
		{modelID: "cli-codex-gpt-5-5"},
		{modelID: "cli-claude-sonnet", restrict: true},
		{modelID: "cli-claude-sonnet", writeScope: true},
		{modelID: "cli-claude-sonnet"},
	} {
		name := fmt.Sprintf("%s restrict=%t writeScope=%t", tc.modelID, tc.restrict, tc.writeScope)
		t.Run(name, func(t *testing.T) {
			isolateHomeDir(t)
			i := slices.IndexFunc(clipspec.All, func(s CLISpec) bool { return s.ModelID == tc.modelID })
			require.GreaterOrEqual(t, i, 0)
			wd := t.TempDir()
			perms := permission.NewPermissionService(t.Context(), wd, false, nil, nil)
			if tc.restrict {
				allowlist, err := permission.BuildRunAllowlist(permission.RunAllowlistSpec{Restrict: true})
				require.NoError(t, err)
				perms.(permission.SessionRunAllowlistManager).SetSessionRunAllowlist(sessionID, allowlist)
			}
			var args []string
			started := false
			model := &cliModel{
				spec: clipspec.All[i], perms: perms, workingDir: wd,
				cliSessions: csync.NewMap[string, CLISessionEntry](),
				streamProcess: func(_ bool, got []string) procHandle {
					started, args = true, slices.Clone(got)
					return procHandle{stdout: strings.NewReader(""), kill: func() {}, wait: func() (string, error) { return "", nil }}
				},
			}
			ctx := context.WithValue(t.Context(), SessionIDContextKey, sessionID)
			ctx = context.WithValue(ctx, NonInteractiveContextKey, true)
			if tc.writeScope {
				ctx = cliptool.WithWriteScoped(ctx)
			}
			stream, err := model.StartStream(ctx, fantasy.Call{})
			if tc.refused {
				require.ErrorContains(t, err, "this run's tools are limited")
				require.False(t, started, "the CLI process must not start")
				return
			}
			require.NoError(t, err)
			stream.Stream()(func(fantasy.StreamPart) bool { return true })
			require.True(t, started)
			if tc.modelID != "cli-claude-sonnet" {
				require.Contains(t, args, "--dangerously-bypass-approvals-and-sandbox")
				return
			}
			require.Equal(t, tc.restrict || tc.writeScope, slices.Contains(args, "--strict-mcp-config"))
			toolsAt := slices.Index(args, "--tools")
			require.GreaterOrEqual(t, toolsAt, 0)
			if tc.restrict {
				require.Empty(t, args[toolsAt+1], "no native tool under a restricted run")
			} else {
				require.Contains(t, args[toolsAt+1], "WebFetch")
			}
		})
	}
}
