package app

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/toolwrap"

	"github.com/PHPCraftdream/rush/internal/agent/safety/permission"
	"github.com/PHPCraftdream/rush/internal/agent/tools"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The restricted-run gate routes any tool whose permission params
// implement RunAllowlistCommand through allow_bash-pattern scrutiny
// (see internal/permission/runallowlist.go). These assertions pin that
// both command-executing tools' params keep satisfying that contract —
// the cross-package spot that can see both the tools and the contract.
var (
	_ interface{ RunAllowlistCommand() string } = tools.BashPermissionsParams{}
	_ interface{ RunAllowlistCommand() string } = tools.RunCommandPermissionsParams{}
)

// p mirrors a bash-params shape (Command field + RunAllowlistCommand
// contract) for use in requestAllowed stand-in requests.
type p struct{ Command string }

func (p p) RunAllowlistCommand() string { return p.Command }

// TestRunAllowlistSpecFromConfig_NilPreservesLegacy is the backwards-
// compatibility guarantee: with no permissions.run block at all, the
// derived spec is inert (Restrict = false) so `rush run` keeps
// auto-approving everything.
func TestRunAllowlistSpecFromConfig_NilPreservesLegacy(t *testing.T) {
	t.Parallel()

	t.Run("nil permissions", func(t *testing.T) {
		t.Parallel()
		spec := runAllowlistSpecFromConfig(nil)
		assert.False(t, spec.Restrict, "nil Permissions => inert spec")
		assert.Empty(t, spec.AllowTools)
		assert.Empty(t, spec.AllowBash)
	})
	t.Run("nil run block", func(t *testing.T) {
		t.Parallel()
		spec := runAllowlistSpecFromConfig(&config.Permissions{})
		assert.False(t, spec.Restrict, "nil Run => inert spec")
		assert.Empty(t, spec.AllowTools)
		assert.Empty(t, spec.AllowBash)
	})
	t.Run("restrict false", func(t *testing.T) {
		t.Parallel()
		spec := runAllowlistSpecFromConfig(&config.Permissions{
			Run: &config.RunPermissions{
				Restrict:   false,
				AllowBash:  []string{"git diff"},
				AllowTools: []string{"view"},
			},
		})
		// Lists are still copied (so a RunOverrides override can
		// arm them without re-reading config), but Restrict stays off.
		assert.False(t, spec.Restrict)
		assert.Equal(t, []string{"view"}, spec.AllowTools)
		assert.Equal(t, []string{"git diff"}, spec.AllowBash)
	})
}

// TestRunAllowlistSpecFromConfig_CopiesLists verifies the spec holds
// defensive copies of the config slices so a later config reload can't
// mutate an already-built allowlist.
func TestRunAllowlistSpecFromConfig_CopiesLists(t *testing.T) {
	t.Parallel()
	src := &config.Permissions{
		Run: &config.RunPermissions{
			Restrict:   true,
			AllowTools: []string{"view"},
			AllowBash:  []string{"git diff"},
		},
	}
	spec := runAllowlistSpecFromConfig(src)

	// Mutate the config after building the spec.
	src.Run.AllowTools = append(src.Run.AllowTools, "edit")
	src.Run.AllowBash = append(src.Run.AllowBash, "rm")
	src.Run.Restrict = false

	assert.Equal(t, []string{"view"}, spec.AllowTools, "spec slice is a copy, not an alias")
	assert.Equal(t, []string{"git diff"}, spec.AllowBash, "spec slice is a copy, not an alias")
	assert.True(t, spec.Restrict, "spec Restrict was captured before the mutation")
}

// TestRunAllowlistSpecFromConfig_FullConfig builds the spec from a fully
// populated config block and verifies it compiles into a working gate.
func TestRunAllowlistSpecFromConfig_FullConfig(t *testing.T) {
	t.Parallel()
	spec := runAllowlistSpecFromConfig(&config.Permissions{
		Run: &config.RunPermissions{
			Restrict:   true,
			AllowTools: []string{"view", "edit:write"},
			AllowBash:  []string{"git diff", "glob:ls *"},
		},
	})
	assert.True(t, spec.Restrict)
	assert.Equal(t, []string{"view", "edit:write"}, spec.AllowTools)
	assert.Equal(t, []string{"git diff", "glob:ls *"}, spec.AllowBash)

	// The compiled gate must actually work — this catches wiring bugs
	// where the spec is correct but BuildRunAllowlist disagrees.
	compiled, err := permission.BuildRunAllowlist(spec)
	require.NoError(t, err)
	require.True(t, compiled.IsRestricted())

	// Non-bash allow_tools entry works.
	spec2 := runAllowlistSpecFromConfig(&config.Permissions{
		Run: &config.RunPermissions{
			Restrict:   true,
			AllowTools: []string{"view"},
		},
	})
	compiled2, err := permission.BuildRunAllowlist(spec2)
	require.NoError(t, err)
	assert.True(t, requestAllowed(t, compiled2, permission.CreatePermissionRequest{
		ToolName: "view", Action: "read",
	}))
}

// TestRunOverridesMerge_ConfigPlusRunOverrides is the unit-level
// test for the merge that RunNonInteractive performs: RunOverrides
// (only SDK hosts set them now) union with config, and RestrictedRun
// forces restrict on even when config has it off. It replicates the
// exact merge code from RunNonInteractive so a regression there is
// caught here without spinning up a full App.
func TestRunOverridesMerge_ConfigPlusRunOverrides(t *testing.T) {
	t.Parallel()

	// "Config" spec: restrict OFF, allows only git diff via bash and
	// view via tools.
	configPerms := &config.Permissions{
		Run: &config.RunPermissions{
			Restrict:   false,
			AllowBash:  []string{"git diff"},
			AllowTools: []string{"view"},
		},
	}
	// Override as an SDK host would set it: RestrictedRun + AllowBash 'ls' + AllowTools 'edit'.
	overrides := RunOverrides{
		RestrictedRun: true,
		AllowBash:     []string{"ls"},
		AllowTools:    []string{"edit"},
	}

	// Replicate the merge from RunNonInteractive.
	runSpec := runAllowlistSpecFromConfig(configPerms)
	if overrides.RestrictedRun {
		runSpec.Restrict = true
	}
	runSpec.AllowBash = append(runSpec.AllowBash, overrides.AllowBash...)
	runSpec.AllowTools = append(runSpec.AllowTools, overrides.AllowTools...)

	require.True(t, runSpec.Restrict, "overrides.RestrictedRun forces restrict on")
	compiled, err := permission.BuildRunAllowlist(runSpec)
	require.NoError(t, err)
	require.True(t, compiled.IsRestricted())

	// Config bash pattern survives.
	assert.True(t, requestAllowed(t, compiled, permission.CreatePermissionRequest{
		ToolName: "bash", Action: "execute", Params: p{Command: "git diff HEAD~1"},
	}), "config allow_bash pattern honoured after merge")
	// CLI bash pattern survives.
	assert.True(t, requestAllowed(t, compiled, permission.CreatePermissionRequest{
		ToolName: "bash", Action: "execute", Params: p{Command: "ls -la"},
	}), "override allow_bash pattern honoured after merge")
	// Non-matching bash command denied.
	assert.False(t, requestAllowed(t, compiled, permission.CreatePermissionRequest{
		ToolName: "bash", Action: "execute", Params: p{Command: "rm -rf /"},
	}))
	// Config + CLI non-bash tool entries both survive.
	assert.True(t, requestAllowed(t, compiled, permission.CreatePermissionRequest{
		ToolName: "view", Action: "read",
	}))
	assert.True(t, requestAllowed(t, compiled, permission.CreatePermissionRequest{
		ToolName: "edit", Action: "",
	}))
}

// TestRunOverridesMerge_OverridesRestrictOffKeepsConfigBehaviour verifies
// that when neither the overrides nor the config arms restrict, the
// merged gate stays inert — i.e. legacy auto-approve is preserved.
func TestRunOverridesMerge_OverridesRestrictOffKeepsConfigBehaviour(t *testing.T) {
	t.Parallel()
	configPerms := &config.Permissions{
		Run: &config.RunPermissions{Restrict: false},
	}
	overrides := RunOverrides{RestrictedRun: false}

	runSpec := runAllowlistSpecFromConfig(configPerms)
	if overrides.RestrictedRun {
		runSpec.Restrict = true
	}
	compiled, _ := permission.BuildRunAllowlist(runSpec)
	assert.False(t, compiled.IsRestricted(), "no restrict from either side => inert gate")
}

// TestRunOverridesMerge_ConfigBashEntryInAllowToolsIsIgnored is the
// app-level mirror of the conservative bash guarantee: even if the
// config lists "bash" in run.allow_tools, the merged gate must NOT
// authorise bash commands without an allow_bash match. This catches a
// regression where the config helper accidentally undoes the
// gate-level guard.
func TestRunOverridesMerge_ConfigBashEntryInAllowToolsIsIgnored(t *testing.T) {
	t.Parallel()
	configPerms := &config.Permissions{
		Run: &config.RunPermissions{
			Restrict:   true,
			AllowTools: []string{"bash", "bash:execute"}, // must be ignored
			// No AllowBash => every bash command denied.
		},
	}
	spec := runAllowlistSpecFromConfig(configPerms)
	compiled, err := permission.BuildRunAllowlist(spec)
	require.NoError(t, err)

	denied := requestAllowed(t, compiled, permission.CreatePermissionRequest{
		ToolName: "bash", Action: "execute", Params: p{Command: "ls"},
	})
	assert.False(t, denied, "allow_tools with bash/bash:execute must not bypass the gate")
}

// TestRunAllowlist_RunCommandGovernedByAllowBash pins the app-level
// generalisation: run_command requests are governed by allow_bash command
// patterns via RunCommandPermissionsParams.RunAllowlistCommand, not by
// run.allow_tools entries.
func TestRunAllowlist_RunCommandGovernedByAllowBash(t *testing.T) {
	t.Parallel()

	allowlist, err := permission.BuildRunAllowlist(permission.RunAllowlistSpec{
		Restrict:  true,
		AllowBash: []string{"go test"},
	})
	require.NoError(t, err)

	assert.True(t, requestAllowed(t, allowlist, permission.CreatePermissionRequest{
		ToolName: "run_command", Action: "execute",
		Params: tools.RunCommandPermissionsParams{Program: "go", Args: []string{"test", "./..."}},
	}), "matching allow_bash pattern approves run_command")
	assert.False(t, requestAllowed(t, allowlist, permission.CreatePermissionRequest{
		ToolName: "run_command", Action: "execute",
		Params: tools.RunCommandPermissionsParams{Program: "rm", Args: []string{"-rf", "x"}},
	}), "non-matching command denied")

	allowlistToolsOnly, err := permission.BuildRunAllowlist(permission.RunAllowlistSpec{
		Restrict:   true,
		AllowTools: []string{"run_command"},
	})
	require.NoError(t, err)
	assert.False(t, requestAllowed(t, allowlistToolsOnly, permission.CreatePermissionRequest{
		ToolName: "run_command", Action: "execute",
		Params: tools.RunCommandPermissionsParams{Program: "go", Args: []string{"test", "./..."}},
	}), "allow_tools entry for run_command must not approve commands without allow_bash")
}

func requestAllowed(t *testing.T, allowlist permission.RunAllowlist, req permission.CreatePermissionRequest) bool {
	t.Helper()

	dbDir := t.TempDir()
	conn, err := db.Connect(t.Context(), dbDir)
	require.NoError(t, err)
	// db.Release, not conn.Close() -- see newRecoveryTestApp in
	// recovery_test.go for why.
	t.Cleanup(func() { _ = db.Release(dbDir) })

	const sessionID = "run-session"
	if req.SessionID == "" {
		req.SessionID = sessionID
	}
	if req.Path == "" {
		req.Path = "/tmp"
	}

	svc := permission.NewPermissionService(t.Context(), "/tmp", false, nil, db.New(conn))
	svc.AutoApproveSession(sessionID)
	svc.SetRunAllowlist(allowlist)

	allowed, err := svc.Request(t.Context(), req)
	require.NoError(t, err)
	return allowed
}

// A limited run must not write the files Rush takes commands and policy from.
func TestRestrictedRunRefusesWritesToConfigFiles(t *testing.T) {
	configHome, dataHome := t.TempDir(), t.TempDir()
	t.Setenv("RUSH_GLOBAL_CONFIG", configHome)
	t.Setenv("RUSH_GLOBAL_DATA", dataHome)
	t.Setenv("RUSH_DISABLE_PROVIDER_AUTO_UPDATE", "1")
	t.Setenv("RUSH_PROVIDER_CACHE_ONLY", "1")
	root := t.TempDir()
	store, err := config.Load(root, filepath.Join(root, ".rush"), false, config.WithDiscoveryProviders())
	require.NoError(t, err)

	allowlist, err := permission.BuildRunAllowlist(permission.RunAllowlistSpec{Restrict: true, AllowTools: []string{"edit"}})
	require.NoError(t, err)
	service := permission.NewPermissionService(t.Context(), root, false, nil, nil, permission.WithConfigFiles(store.IsConfigFile))
	gate, ok := service.(interface {
		SetSessionRunAllowlist(string, permission.RunAllowlist)
	})
	require.True(t, ok)
	gate.SetSessionRunAllowlist("limited", allowlist)
	edit := toolwrap.DecorateSessionTools(
		[]fantasy.AgentTool{tools.NewEditTool(service, nil, nil, root)},
		toolwrap.RestrictedRunAuthorizer(service),
	)[0]
	ctx := context.WithValue(t.Context(), tools.SessionIDContextKey, "limited")

	for _, path := range []string{"rush.ktav", ".rush/rush.json", ".mcp.json", filepath.Join(dataHome, "rush.json")} {
		input, err := json.Marshal(tools.EditParams{FilePath: path, NewString: "x"})
		require.NoError(t, err)
		response, err := edit.Run(ctx, fantasy.ToolCall{ID: "call", Name: tools.EditToolName, Input: string(input)})
		require.NoError(t, err)
		require.True(t, response.IsError, path)
		require.Contains(t, response.Content, "Rush config file", path)
	}
	require.NoFileExists(t, filepath.Join(root, "rush.ktav"))

	guard, ok := service.(permission.ConfigWriteGuard)
	require.True(t, ok)
	require.NoError(t, guard.GuardConfigWrite("limited", false, "main.go"))
	require.NoError(t, guard.GuardConfigWrite("free", false, "rush.ktav"), "unrestricted runs keep editing config")
	require.Error(t, guard.GuardConfigWrite("free", true, "rush.ktav"), "a write scope limits the run")
}
