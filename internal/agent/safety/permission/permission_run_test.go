package permission

import (
	"context"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeBashParams mirrors tools.BashPermissionsParams' interface contract
// (RunAllowlistCommand) without importing internal/agent/tools (which
// would be a cycle). Keep the method's output in sync with the real
// BashPermissionsParams.
type fakeBashParams struct {
	Description string `json:"description"`
	Command     string `json:"command"`
	WorkingDir  string `json:"working_dir"`
}

func (p fakeBashParams) RunAllowlistCommand() string { return p.Command }

// newRunTestService is newTestService + an auto-approved session, so the
// restricted-run gate is the only thing left to exercise.
func newRunTestService(t *testing.T) Service {
	t.Helper()
	svc := newTestService(t, false, nil)
	svc.AutoApproveSession("run-session")
	return svc
}

// TestRunGate_DefaultStillAutoApproves is the backwards-compatibility
// guarantee: with no restricted allowlist armed, `rush run` keeps its
// current behaviour of approving every permission request.
func TestRunGate_DefaultStillAutoApproves(t *testing.T) {
	svc := newRunTestService(t)

	// No SetRunAllowlist call => inert allowlist => legacy behaviour.
	result, err := svc.Request(t.Context(), CreatePermissionRequest{
		SessionID: "run-session",
		ToolName:  "bash",
		Action:    "execute",
		Path:      "/tmp",
		Params:    fakeBashParams{Command: "rm -rf /"},
	})
	require.NoError(t, err)
	assert.True(t, result, "default rush run must still auto-approve even rm -rf /")
}

// TestRunGate_RestrictedDeniesWithoutWaiting is the core safety
// property: when restricted mode is armed and the request does not match
// the allowlist, Request must return false promptly. It must NOT block
// waiting on a UI that doesn't exist in non-interactive mode.
func TestRunGate_RestrictedDeniesWithoutWaiting(t *testing.T) {
	svc := newRunTestService(t)
	armed, err := BuildRunAllowlist(RunAllowlistSpec{Restrict: true})
	require.NoError(t, err)
	svc.SetRunAllowlist(armed)

	done := make(chan bool, 1)
	go func() {
		r, _ := svc.Request(t.Context(), CreatePermissionRequest{
			SessionID: "run-session",
			ToolName:  "bash",
			Action:    "execute",
			Path:      "/tmp",
			Params:    fakeBashParams{Command: "rm -rf /"},
		})
		done <- r
	}()

	select {
	case got := <-done:
		assert.False(t, got, "non-allowlisted command must be denied in restricted mode")
	case <-time.After(2 * time.Second):
		t.Fatal("restricted-mode deny blocked for >2s; Request hung waiting for a UI event")
	}
}

// TestRunGate_BashAllowlistPermitsMatching verifies that a bash command
// matching an allowlist pattern is approved, and a non-matching one is
// rejected — both in restricted mode.
func TestRunGate_BashAllowlistPermitsMatching(t *testing.T) {
	svc := newRunTestService(t)
	armed, err := BuildRunAllowlist(RunAllowlistSpec{
		Restrict:  true,
		AllowBash: []string{"git diff", "glob:ls *"},
	})
	require.NoError(t, err)
	svc.SetRunAllowlist(armed)

	tests := []struct {
		name string
		cmd  string
		want bool
	}{
		{"matching prefix", "git diff HEAD~1", true},
		{"matching glob", "ls -la", true},
		{"non-matching", "rm -rf /", false},
		{"compound smuggling", "ls && rm -rf /", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := svc.Request(t.Context(), CreatePermissionRequest{
				SessionID: "run-session",
				ToolName:  "bash",
				Action:    "execute",
				Path:      "/tmp",
				Params:    fakeBashParams{Command: tt.cmd},
			})
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestRunGate_NonBashToolAllowedByToolTable verifies that non-bash tools
// are governed by the AllowTools table (tool / tool:action entries).
func TestRunGate_NonBashToolAllowedByToolTable(t *testing.T) {
	svc := newRunTestService(t)
	armed, err := BuildRunAllowlist(RunAllowlistSpec{
		Restrict:   true,
		AllowTools: []string{"view", "edit:write"},
	})
	require.NoError(t, err)
	svc.SetRunAllowlist(armed)

	t.Run("view allowed", func(t *testing.T) {
		got, err := svc.Request(t.Context(), CreatePermissionRequest{
			SessionID: "run-session", ToolName: "view", Action: "read", Path: "/tmp",
		})
		require.NoError(t, err)
		assert.True(t, got)
	})
	t.Run("edit:write allowed", func(t *testing.T) {
		got, err := svc.Request(t.Context(), CreatePermissionRequest{
			SessionID: "run-session", ToolName: "edit", Action: "write", Path: "/tmp",
		})
		require.NoError(t, err)
		assert.True(t, got)
	})
	t.Run("bash denied without command match", func(t *testing.T) {
		got, err := svc.Request(t.Context(), CreatePermissionRequest{
			SessionID: "run-session", ToolName: "bash", Action: "execute", Path: "/tmp",
			Params: fakeBashParams{Command: "ls"},
		})
		require.NoError(t, err)
		assert.False(t, got, "bash not in allow_tools and no allow_bash => deny")
	})
	t.Run("random tool denied", func(t *testing.T) {
		got, err := svc.Request(t.Context(), CreatePermissionRequest{
			SessionID: "run-session", ToolName: "download", Action: "fetch", Path: "/tmp",
		})
		require.NoError(t, err)
		assert.False(t, got)
	})
}

// TestRunGate_ConfigAndCLIMerge exercises the documented merge:
// override patterns (app.RunOverrides, SDK hosts) union with config
// patterns, and a Restrict override forces restrict on even when
// config has it off.
func TestRunGate_ConfigAndCLIMerge(t *testing.T) {
	// "Config" spec: restrict OFF, allows only git diff.
	configSpec := RunAllowlistSpec{
		Restrict:  false,
		AllowBash: []string{"git diff"},
	}
	// Override spec as an SDK host would set it: Restrict + AllowBash 'ls'.
	cliSpec := RunAllowlistSpec{
		Restrict:  true,
		AllowBash: []string{"ls"},
	}
	merged := MergeRunAllowlistSpecs(configSpec, cliSpec)
	require.True(t, merged.Restrict, "overrides.Restrict must arm the gate")

	compiled, err := BuildRunAllowlist(merged)
	require.NoError(t, err)

	svc := newRunTestService(t)
	svc.SetRunAllowlist(compiled)

	// Both config and CLI patterns are honoured.
	got, err := svc.Request(t.Context(), CreatePermissionRequest{
		SessionID: "run-session", ToolName: "bash", Action: "execute", Path: "/tmp",
		Params: fakeBashParams{Command: "git diff HEAD"},
	})
	require.NoError(t, err)
	assert.True(t, got, "config allow_bash pattern must be honoured")

	got, err = svc.Request(t.Context(), CreatePermissionRequest{
		SessionID: "run-session", ToolName: "bash", Action: "execute", Path: "/tmp",
		Params: fakeBashParams{Command: "ls -la"},
	})
	require.NoError(t, err)
	assert.True(t, got, "CLI allow_bash pattern must be honoured")

	got, err = svc.Request(t.Context(), CreatePermissionRequest{
		SessionID: "run-session", ToolName: "bash", Action: "execute", Path: "/tmp",
		Params: fakeBashParams{Command: "rm -rf /"},
	})
	require.NoError(t, err)
	assert.False(t, got, "non-allowlisted command denied after merge")
}

// TestRunGate_GlobalAllowedToolsStillBypasses confirms that the existing
// permissions.allowed_tools fast-path (checked before the gate) is
// preserved: if bash is listed there, it is allowed unconditionally even
// in restricted mode. This is the documented precedence — users who
// want command-level control must NOT list bash in allowed_tools.
func TestRunGate_GlobalAllowedToolsStillBypasses(t *testing.T) {
	svc := newTestService(t, false, []string{"bash"})
	svc.AutoApproveSession("run-session")
	armed, err := BuildRunAllowlist(RunAllowlistSpec{Restrict: true})
	require.NoError(t, err)
	svc.SetRunAllowlist(armed)

	got, err := svc.Request(t.Context(), CreatePermissionRequest{
		SessionID: "run-session", ToolName: "bash", Action: "execute", Path: "/tmp",
		Params: fakeBashParams{Command: "rm -rf /"},
	})
	require.NoError(t, err)
	assert.True(t, got, "allowed_tools is a global bypass that still wins over the run gate")
}

// TestRunGate_CanBeDisarmed verifies SetRunAllowlist is idempotent and
// that passing a non-restricted allowlist restores legacy behaviour.
func TestRunGate_CanBeDisarmed(t *testing.T) {
	svc := newRunTestService(t)
	armed, _ := BuildRunAllowlist(RunAllowlistSpec{Restrict: true})
	svc.SetRunAllowlist(armed)

	got, _ := svc.Request(t.Context(), CreatePermissionRequest{
		SessionID: "run-session", ToolName: "bash", Action: "execute", Path: "/tmp",
		Params: fakeBashParams{Command: "rm -rf /"},
	})
	require.False(t, got)

	inert, _ := BuildRunAllowlist(RunAllowlistSpec{Restrict: false})
	svc.SetRunAllowlist(inert)
	got, err := svc.Request(t.Context(), CreatePermissionRequest{
		SessionID: "run-session", ToolName: "bash", Action: "execute", Path: "/tmp",
		Params: fakeBashParams{Command: "rm -rf /"},
	})
	require.NoError(t, err)
	assert.True(t, got, "disarmed gate restores auto-approve")
}

func TestGuardConfigWriteSkipsConfigCallbackForNetworkPath(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("UNC paths are Windows-specific")
	}

	calls := 0
	svc := NewPermissionService(t.Context(), t.TempDir(), false, nil, nil, WithConfigFiles(func(path string) bool {
		calls++
		return filepath.Base(path) == "config.toml"
	}))
	guard := svc.(ContextConfigWriteGuard)

	err := guard.GuardConfigWriteContext(t.Context(), "sid", true, `\\server\share\config.toml`, "call")
	require.NoError(t, err)
	assert.Zero(t, calls, "network paths must not reach the config-file callback")

	err = guard.GuardConfigWriteContext(t.Context(), "sid", true, "config.toml", "call")
	require.Error(t, err)
	assert.Equal(t, 1, calls, "ordinary local config paths remain classified")

	err = guard.GuardConfigWriteContext(t.Context(), "sid", true, `\\server\share\rush.ktav`, "call")
	require.Error(t, err)
	assert.Equal(t, 1, calls, "protected network config basenames must be denied without callback")
}

func TestGuardConfigWriteProtectedPaths(t *testing.T) {
	root := t.TempDir()
	svc := NewPermissionService(t.Context(), root, false, nil, nil)
	guard := svc.(ContextConfigWriteGuard)

	paths := []string{
		".git",
		filepath.Join(".git", "config"),
		filepath.Join(".git", "nested", "config"),
		"api-tokens.json",
		"api-tokens.ktav",
		"api-tokens.state",
		filepath.Join(".rush", "state", "session.json"),
	}
	for _, path := range paths {
		t.Run(filepath.ToSlash(path), func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			err := guard.GuardConfigWriteContext(ctx, "sid", false, path, "call")
			require.Error(t, err)
			assert.Contains(t, err.Error(), "refused")
			assert.NotErrorIs(t, err, context.Canceled)
		})
	}
}

func TestGuardConfigWriteAskedPathsNeverAutoApproveOrScope(t *testing.T) {
	root := t.TempDir()
	svc := NewPermissionService(t.Context(), root, false, nil, nil)
	guard := svc.(ContextConfigWriteGuard)
	svc.AutoApproveSession("sid")
	paths := []string{
		filepath.Join(".claude", "settings.json"),
		filepath.Join(".githooks", "pre-commit"),
		filepath.Join(".agents", "skills", "sample", "SKILL.md"),
		"AGENTS.md",
		"CLAUDE.md",
	}
	for _, path := range paths {
		t.Run("auto/"+filepath.ToSlash(path), func(t *testing.T) {
			err := guard.GuardConfigWriteContext(t.Context(), "sid", false, path, "call")
			require.Error(t, err)
			assert.Contains(t, err.Error(), "refused")
		})
		t.Run("scoped/"+filepath.ToSlash(path), func(t *testing.T) {
			err := guard.GuardConfigWriteContext(t.Context(), "manual", true, path, "call")
			require.Error(t, err)
			assert.Contains(t, err.Error(), "refused")
		})
	}
}

func TestGuardConfigWriteOrdinaryInternalFileAllowed(t *testing.T) {
	root := t.TempDir()
	svc := NewPermissionService(t.Context(), root, false, nil, nil)
	guard := svc.(ContextConfigWriteGuard)
	err := guard.GuardConfigWriteContext(t.Context(), "sid", false, filepath.Join("internal", "agent", "prompt", "skills", "code.go"), "call")
	require.NoError(t, err)
}

func TestGuardConfigWriteRequiresFreshInteractiveApproval(t *testing.T) {
	root := t.TempDir()
	svc := NewPermissionService(t.Context(), root, false, nil, nil)
	guard := svc.(ContextConfigWriteGuard)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	requests := svc.Subscribe(ctx)

	done := make(chan error, 1)
	go func() {
		done <- guard.GuardConfigWriteContext(ctx, "sid", false, "AGENTS.md", "call")
	}()

	var request PermissionRequest
	select {
	case ev := <-requests:
		request = ev.Payload
	case <-ctx.Done():
		t.Fatalf("fresh permission request was not published: %v", ctx.Err())
	}
	require.Equal(t, "write", request.ToolName)
	require.Equal(t, "write", request.Action)
	require.Equal(t, "AGENTS.md", request.Path)
	svc.Grant(request)
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatalf("guard did not finish after approval: %v", ctx.Err())
	}
}

func TestGuardConfigWriteFreshInteractiveDenial(t *testing.T) {
	root := t.TempDir()
	svc := NewPermissionService(t.Context(), root, false, nil, nil)
	guard := svc.(ContextConfigWriteGuard)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	requests := svc.Subscribe(ctx)

	done := make(chan error, 1)
	go func() {
		done <- guard.GuardConfigWriteContext(ctx, "sid", false, "CLAUDE.md", "call")
	}()

	select {
	case ev := <-requests:
		svc.Deny(ev.Payload)
	case <-ctx.Done():
		t.Fatalf("fresh permission request was not published: %v", ctx.Err())
	}
	select {
	case err := <-done:
		require.Error(t, err)
		assert.Contains(t, err.Error(), "refused")
	case <-ctx.Done():
		t.Fatalf("guard did not finish after denial: %v", ctx.Err())
	}
}
