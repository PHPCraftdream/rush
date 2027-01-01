package modeluse

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/admin/reports"
)

// Task #393 regression coverage: `rush models state` must surface custom
// roles (`rush roles set`) in EFFECTIVE, SCOPES, RESTORE and --json, without
// changing a single byte when no custom role is configured (the no-roles
// byte-identity is pinned by the clie2etest golden test, which runs the real
// CLI; these in-package tests cover the per-feature behavior on isolated
// configs only — every test here runs against the harness's throwaway
// RUSH_GLOBAL_DATA/RUSH_GLOBAL_CONFIG, never the host config).

const customRolesSeed = `{"providers":{"zai":{"api_key":"test-zai-key"}},"roles":`

func writeCustomRoleFixture(t *testing.T, path, rolesJSON string) {
	t.Helper()
	doc := []byte(customRolesSeed + rolesJSON + "}")
	require.NoError(t, os.WriteFile(path, doc, 0o644))
}

func stateTextAndJSON(t *testing.T) (string, map[string]json.RawMessage) {
	t.Helper()
	resetOwnerStateFlags(t, ownerStateCmd)
	text, runErr := runModelsCmd(t, ownerStateCmd)
	require.NoError(t, runErr)
	resetOwnerStateFlags(t, ownerStateCmd)
	out, runErr := runModelsCmd(t, ownerStateCmd, "--json")
	require.NoError(t, runErr)
	var doc map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(out), &doc))
	return text, doc
}

func rolesBlock(t *testing.T, doc map[string]json.RawMessage) map[string]map[string]any {
	t.Helper()
	var roles map[string]map[string]any
	require.NoError(t, json.Unmarshal(doc["roles"], &roles))
	return roles
}

// Breaking edit: removing `payload["roles"] = rolesPayload` would drop the roles object from JSON.
func TestModelsState_CustomRoles_None(t *testing.T) {
	ktavGateOn(t)
	setupOwnerCommands(t)

	text, doc := stateTextAndJSON(t)
	assert.NotContains(t, text, "unrestricted",
		"no custom roles configured, so no custom NOTE may appear")
	assert.Contains(t, text, "(nothing is set explicitly)")
	roles := rolesBlock(t, doc)
	for _, key := range []string{"effective", "global", "local"} {
		require.Contains(t, roles, key, "roles.%s must always be present", key)
		assert.Empty(t, roles[key], "roles.%s must be an empty object when no role is set", key)
	}
}

// Breaking edit: removing `appendEffectiveCustomRoleRows(tw, effectiveRoleViews)` would drop cr_g's EFFECTIVE row.
func TestModelsState_CustomRoles_GlobalOnly(t *testing.T) {
	ktavGateOn(t)
	globalPath := setupOwnerCommands(t)
	writeCustomRoleFixture(t, globalPath,
		`{"cr_g":{"provider":"zai","model":"glm-4.6","reasoning_effort":"on"}}`)

	text, doc := stateTextAndJSON(t)

	row, ok := effectiveRow(text, "cr_g")
	require.True(t, ok, "expected a cr_g EFFECTIVE row:\n%s", text)
	cells := tableCells(row)
	require.Len(t, cells, 8)
	assert.Equal(t, "zai", cells[1])
	assert.Equal(t, "glm-4.6", cells[2])
	assert.Equal(t, "on", cells[3])
	assert.Equal(t, "global", cells[5], "SCOPE is the effective definition's scope")
	assert.Equal(t, "glm4_6-on", cells[6], "ATOM resolves like the built-in slots")
	assert.Equal(t, "unrestricted", cells[7])

	assert.Contains(t, strings.Join(strings.Fields(text), " "), "rush roles set cr_g glm4_6-on --inherit-tools --think=false", "RESTORE must remove an inherited tools restriction and explicitly disable thinking")
	commands := []string{}
	require.NoError(t, json.Unmarshal(doc["restore_commands"], &commands))
	assert.Contains(t, commands, "rush roles set cr_g glm4_6-on --inherit-tools --think=false")

	roles := rolesBlock(t, doc)
	eff := roles["effective"]["cr_g"].(map[string]any)
	require.Contains(t, eff, "scope")
	assert.Equal(t, "global", eff["scope"])
	assert.Nil(t, eff["restriction"], "unrestricted role must marshal restriction as null")
	assert.Equal(t, "zai", roles["global"]["cr_g"].(map[string]any)["provider"])
	assert.Empty(t, roles["local"], "no local definitions in this fixture")
}

// Breaking edit: delete `c += " --inherit-tools"`.
func TestCustomRoleRestoreCommands_Unit(t *testing.T) {
	global := map[string]config.CustomRole{
		"cr_r": {SelectedModel: config.SelectedModel{Provider: "zai", Model: "glm-4.6"}, Tools: ptrTools([]string{"web*", "shell?"})},
		"cr_a": {SelectedModel: config.SelectedModel{Provider: "zai", Model: "glm-4.6", ReasoningEffort: "on"}},
	}
	local := map[string]config.CustomRole{
		"cr_r": {SelectedModel: config.SelectedModel{Provider: "zai", Model: "glm-4.7-flash"}},
	}
	got := customRoleRestoreCommands(global, local)
	assert.Equal(t, []string{
		"rush roles set cr_a glm4_6-on --inherit-tools --think=false",
		"rush roles set cr_r glm4_6 --tools '[\"web*\",\"shell?\"]' --think=false",
		"rush roles set cr_r glm4_7_flash --local --inherit-tools --think=false",
	}, got, "global before local, name-sorted, restrictions preserved")

	assert.Empty(t, customRoleRestoreCommands(nil, nil))
}

func runRealRolesCLI(t *testing.T, workspace, cwd string, args ...string) (string, error) {
	t.Helper()
	command := reports.NewRolesCmd()
	command.PersistentFlags().String("data-dir", workspace, "")
	command.PersistentFlags().String("cwd", cwd, "")
	command.SetContext(t.Context())
	var output bytes.Buffer
	command.SetOut(&output)
	command.SetErr(&output)
	command.SetArgs(args)
	err := command.Execute()
	return output.String(), err
}

func replayRoleRestoreCommand(t *testing.T, workspace, cwd, restore string) {
	t.Helper()
	fields := strings.Fields(restore)
	require.GreaterOrEqual(t, len(fields), 5, "invalid restore command: %q", restore)
	require.Equal(t, []string{"rush", "roles", "set"}, fields[:3])
	args := []string{"set", strings.Trim(fields[3], "'"), strings.Trim(fields[4], "'")}
	for i := 5; i < len(fields); i++ {
		if fields[i] == "--tools" {
			require.Less(t, i+1, len(fields), "--tools has no value: %q", restore)
			args = append(args, fields[i], strings.Trim(fields[i+1], "'"))
			i++
		} else {
			args = append(args, fields[i])
		}
	}
	output, err := runRealRolesCLI(t, workspace, cwd, args...)
	require.NoError(t, err, "replaying %q: %s", restore, output)
}

// Breaking edit: omit the explicit think value; replay over the opposite setting then preserves the wrong state.
func TestModelsState_CustomRolesRestoreReplayWithRealRolesCLI(t *testing.T) {
	ktavGateOn(t)
	workspace := separateOwnerScopes(t, setupOwnerCommands(t))
	cwd, err := os.Getwd()
	require.NoError(t, err)

	type roleCase struct {
		name  string
		local bool
		think bool
		tools *[]string
	}
	cases := []roleCase{
		{name: "cr_g_nil"},
		{name: "cr_g_empty", tools: ptrTools([]string{})},
		{name: "cr_g_list", tools: ptrTools([]string{"web*", "shell?"})},
		{name: "cr_g_think", think: true},
		{name: "cr_l_nil", local: true},
		{name: "cr_l_empty", local: true, tools: ptrTools([]string{})},
		{name: "cr_l_list", local: true, tools: ptrTools([]string{"local*"})},
		{name: "cr_l_think", local: true, think: true},
	}
	for _, role := range cases {
		args := []string{"set", role.name, "zai/glm-4.6"}
		if role.local {
			args = append(args, "--local")
		}
		if role.think {
			args = append(args, "--think=true")
		}
		if role.tools != nil {
			encoded, err := json.Marshal(*role.tools)
			require.NoError(t, err)
			args = append(args, "--tools", string(encoded))
		}
		output, err := runRealRolesCLI(t, workspace, cwd, args...)
		require.NoError(t, err, "%s", output)
	}
	// A same-named global role keeps its own restriction when the local one is restored.
	output, err := runRealRolesCLI(t, workspace, cwd, "set", "cr_l_nil", "zai/glm-4.6", "--tools", `["inherited*"]`)
	require.NoError(t, err, "%s", output)
	output, err = runRealRolesCLI(t, workspace, cwd, "set", "cr_l_nil", "zai/glm-4.6", "--local", "--inherit-tools")
	require.NoError(t, err, "%s", output)

	_, stateJSON := stateTextAndJSON(t)
	var restore []string
	require.NoError(t, json.Unmarshal(stateJSON["restore_commands"], &restore))
	for _, expected := range []string{
		`rush roles set cr_g_nil glm4_6 --inherit-tools --think=false`,
		`rush roles set cr_g_empty glm4_6 --tools '[]' --think=false`,
		`rush roles set cr_g_list glm4_6 --tools '["web*","shell?"]' --think=false`,
		`rush roles set cr_g_think glm4_6 --inherit-tools --think=true`,
		`rush roles set cr_l_nil glm4_6 --local --inherit-tools --think=false`,
		`rush roles set cr_l_empty glm4_6 --local --tools '[]' --think=false`,
		`rush roles set cr_l_list glm4_6 --local --tools '["local*"]' --think=false`,
		`rush roles set cr_l_think glm4_6 --local --inherit-tools --think=true`,
	} {
		assert.Contains(t, restore, expected)
	}

	for _, role := range cases {
		thinkValue := "--think=true"
		if role.think {
			thinkValue = "--think=false"
		}
		args := []string{"set", role.name, "zai/glm-4.6", thinkValue, "--tools", `["changed"]`}
		if role.local {
			args = append(args, "--local")
		}
		output, err := runRealRolesCLI(t, workspace, cwd, args...)
		require.NoError(t, err, "%s", output)
	}
	for _, command := range restore {
		replayRoleRestoreCommand(t, workspace, cwd, command)
	}

	for _, scope := range []string{"global", "local"} {
		output, err = runRealRolesCLI(t, workspace, cwd, "list", "--scope", scope, "--json")
		require.NoError(t, err, "%s", output)
		var views []reports.CustomRoleView
		require.NoError(t, json.Unmarshal([]byte(output), &views))
		got := make(map[string]reports.CustomRoleView, len(views))
		for _, view := range views {
			got[view.Name] = view
		}
		for _, role := range cases {
			if (scope == "local") != role.local {
				continue
			}
			assert.Contains(t, got, role.name, "%s scope must list role %s", scope, role.name)
			assert.Equal(t, role.tools, got[role.name].Role.Tools, "%s scope role %s after replay", scope, role.name)
			assert.Equal(t, role.think, got[role.name].Role.Think, "%s scope role %s thinking after replay", scope, role.name)
		}
	}
	output, err = runRealRolesCLI(t, workspace, cwd, "list", "--scope", "global", "--json")
	require.NoError(t, err, "%s", output)
	var globalViews []reports.CustomRoleView
	require.NoError(t, json.Unmarshal([]byte(output), &globalViews))
	var globalTools *[]string
	for _, view := range globalViews {
		if view.Name == "cr_l_nil" {
			globalTools = view.Role.Tools
		}
	}
	assert.Equal(t, []string{"inherited*"}, derefTools(globalTools), "restoring the local role must not touch the global one")
}

func derefTools(tools *[]string) []string {
	if tools == nil {
		return nil
	}
	return *tools
}

func ptrTools(patterns []string) *[]string { return &patterns }

// Breaking edit: delete `status = "overridden by local"`.
func TestAppendScopeCustomRoleRows_Statuses(t *testing.T) {
	global := map[string]config.CustomRole{
		"cr_r": {SelectedModel: config.SelectedModel{Provider: "zai", Model: "glm-4.6"}},
	}
	local := map[string]config.CustomRole{
		"cr_r": {SelectedModel: config.SelectedModel{Provider: "zai", Model: "glm-4.7-flash"}},
		"cr_l": {SelectedModel: config.SelectedModel{Provider: "zai", Model: "glm-5-turbo"}},
	}
	tw := newStateTable("SCOPE", "ROLE", "PROVIDER", "MODEL", "EFFORT", "TIER", "STATUS", "NOTE")
	appendScopeCustomRoleRows(tw, "global", global, local)
	appendScopeCustomRoleRows(tw, "local", local, global)
	rows := tw.rows
	require.Len(t, rows, 4)
	assert.Equal(t, []string{"global", "cr_l", "—", "—", "—", "—", "not set", ""}, rows[0])
	assert.Equal(t, []string{"global", "cr_r", "zai", "glm-4.6", "—", "—", "overridden by local", "unrestricted; unset -> thinking on, high"}, rows[1])
	assert.Equal(t, []string{"local", "cr_l", "zai", "glm-5-turbo", "—", "—", "effective", "unrestricted; unset -> thinking on, high"}, rows[2])
	assert.Equal(t, []string{"local", "cr_r", "zai", "glm-4.7-flash", "—", "—", "effective", "unrestricted; unset -> thinking on, high"}, rows[3])
}

// Breaking edit: delete the not-set `tw.row` call for `!has`.
func TestAppendScopeCustomRoleRows_OneSided(t *testing.T) {
	globalOnly := map[string]config.CustomRole{
		"cr_g": {SelectedModel: config.SelectedModel{Provider: "zai", Model: "glm-4.6"}},
	}
	localOnly := map[string]config.CustomRole{
		"cr_l": {SelectedModel: config.SelectedModel{Provider: "zai", Model: "glm-5-turbo"}},
	}
	tw := newStateTable("SCOPE", "ROLE", "PROVIDER", "MODEL", "EFFORT", "TIER", "STATUS", "NOTE")
	appendScopeCustomRoleRows(tw, "global", globalOnly, nil)
	appendScopeCustomRoleRows(tw, "local", nil, globalOnly)
	appendScopeCustomRoleRows(tw, "global", nil, localOnly)
	appendScopeCustomRoleRows(tw, "local", localOnly, nil)
	rows := tw.rows
	require.Len(t, rows, 4)
	assert.Equal(t, []string{"global", "cr_g", "zai", "glm-4.6", "—", "—", "effective", "unrestricted; unset -> thinking on, high"}, rows[0])
	assert.Equal(t, []string{"local", "cr_g", "—", "—", "—", "—", "not set", ""}, rows[1])
	assert.Equal(t, []string{"global", "cr_l", "—", "—", "—", "—", "not set", ""}, rows[2])
	assert.Equal(t, []string{"local", "cr_l", "zai", "glm-5-turbo", "—", "—", "effective", "unrestricted; unset -> thinking on, high"}, rows[3])
}
