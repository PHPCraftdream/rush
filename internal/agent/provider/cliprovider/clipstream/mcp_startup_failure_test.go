package clipstream

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/safety/permission"
	"github.com/stretchr/testify/require"
)

func TestStartStreamRequiredMCPFailureFailsClosed(t *testing.T) {
	self, err := os.Executable()
	require.NoError(t, err)
	m := &cliModel{
		spec: CLISpec{
			ModelID:    "required-mcp",
			Binary:     self,
			UseRushMCP: true,
			BuildArgs:  func(bool) []string { return nil },
		},
		perms: &recordingMCPPermissionService{},
		streamProcess: func(bool, []string) procHandle {
			t.Fatal("process started without required MCP")
			return procHandle{}
		},
	}
	_, err = m.StartStream(context.Background(), fantasy.Call{})
	require.ErrorContains(t, err, "required MCP server failed to start")
}

func TestStartStreamRequiredMCPConfigFileFailureFailsClosed(t *testing.T) {
	self, err := os.Executable()
	require.NoError(t, err)
	missingTemp := filepath.Join(t.TempDir(), "missing")
	for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(name, missingTemp)
	}
	m := &cliModel{
		spec: CLISpec{
			ModelID: "required-mcp", Binary: self, UseRushMCP: true,
			BuildArgs: func(bool) []string { return nil },
		},
		perms: &recordingMCPPermissionService{},
		streamProcess: func(bool, []string) procHandle {
			t.Fatal("process started without required MCP config file")
			return procHandle{}
		},
	}
	ctx := context.WithValue(t.Context(), SessionIDContextKey, "config-file-failure")
	stream, err := m.StartStream(ctx, fantasy.Call{})
	require.Nil(t, stream)
	require.ErrorContains(t, err, "required MCP config file failed")
	require.NoDirExists(t, missingTemp)
}

// A CLI process that does not start leaves no token file, attachment or
// settings entry behind.
func TestStartStreamProcessStartFailureReleasesRunFiles(t *testing.T) {
	const missing = "rush-test-no-such-cli"
	for _, tc := range []struct {
		name, settingsDir string
		spec              CLISpec
	}{
		{name: "claude", spec: CLISpec{UseRushMCP: true}},
		{name: "qwen", settingsDir: ".qwen", spec: CLISpec{QwenMCPIntegration: true}},
		{name: "gemini", settingsDir: ".gemini", spec: CLISpec{GeminiMCPIntegration: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := isolateHomeDir(t)
			workingDir := t.TempDir()
			require.NoError(t, os.MkdirAll(filepath.Join(workingDir, ".rush"), 0o755))
			tmp := t.TempDir()
			for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
				t.Setenv(name, tmp)
			}
			spec := tc.spec
			spec.ModelID, spec.Binary, spec.AlwaysStdin = "no-start", missing, true
			spec.BuildArgs = func(bool) []string { return nil }
			m := &cliModel{spec: spec, workingDir: workingDir}
			ctx := context.WithValue(t.Context(), SessionIDContextKey, "start-failure")
			ctx = WithToolBridge(ctx, mcpRegistrationTestBridge{})

			stream, err := m.StartStream(ctx, fantasy.Call{Prompt: fantasy.Prompt{{
				Role:    fantasy.MessageRoleUser,
				Content: []fantasy.MessagePart{fantasy.FilePart{Filename: "a.png", Data: []byte("x"), MediaType: "image/png"}},
			}}})

			require.Nil(t, stream)
			require.ErrorContains(t, err, "start "+missing)
			left, err := filepath.Glob(filepath.Join(tmp, "rush-*"))
			require.NoError(t, err)
			require.Empty(t, left)
			if tc.settingsDir != "" {
				settings, err := os.ReadFile(filepath.Join(home, tc.settingsDir, "settings.json"))
				require.NoError(t, err, "the server must have been registered")
				require.NotContains(t, string(settings), "Bearer")
			}
		})
	}
}

func TestStartStreamRequiredMCPStartsNormally(t *testing.T) {
	self, err := os.Executable()
	require.NoError(t, err)
	started := false
	m := &cliModel{
		spec: CLISpec{
			ModelID:    "required-mcp",
			Binary:     self,
			UseRushMCP: true,
			BuildArgs:  func(bool) []string { return nil },
		},
		perms: &recordingMCPPermissionService{},
		streamProcess: func(bool, []string) procHandle {
			started = true
			return procHandle{
				stdout: strings.NewReader("done\n"),
				kill:   func() {},
				wait:   func() (string, error) { return "", nil },
			}
		},
	}
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "session")
	stream, err := m.Stream(ctx, fantasy.Call{})
	require.NoError(t, err)
	for range stream {
	}
	require.True(t, started)
}

func TestStartStreamWithoutRushMCPRemainsAvailable(t *testing.T) {
	self, err := os.Executable()
	require.NoError(t, err)
	started := false
	m := &cliModel{
		spec: CLISpec{ModelID: "no-tools", Binary: self, UseRushMCP: true, BuildArgs: func(bool) []string { return nil }},
		streamProcess: func(bool, []string) procHandle {
			started = true
			return procHandle{
				stdout: io.NopCloser(strings.NewReader("done\n")),
				kill:   func() {},
				wait:   func() (string, error) { return "", nil },
			}
		},
	}
	stream, err := m.Stream(context.Background(), fantasy.Call{})
	require.NoError(t, err)
	for range stream {
	}
	require.True(t, started)
}

// recordingMCPPermissionService is a local copy of the clipmcp test helper
// (clipmcp/mcpserver_session_test.go): this white-box test of the facade's
// cliModel.StartStream fails-closed path needs a permission service while
// the helper itself lives with the MCP host package tests.
type recordingMCPPermissionService struct {
	permission.Service
	mu       sync.Mutex
	requests []permission.CreatePermissionRequest
	deny     bool
}

func (s *recordingMCPPermissionService) Request(ctx context.Context, opts permission.CreatePermissionRequest) (bool, error) {
	s.mu.Lock()
	s.requests = append(s.requests, opts)
	deny := s.deny
	s.mu.Unlock()
	if deny {
		return false, nil
	}
	return s.Service.Request(ctx, opts)
}
