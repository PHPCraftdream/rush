package wsconfig

import (
	"context"
	"encoding/json"

	appPkg "github.com/PHPCraftdream/rush/internal/app"
	"github.com/PHPCraftdream/rush/internal/kit/diag/audit"
	"github.com/PHPCraftdream/rush/internal/serve/server/hub"
	"github.com/PHPCraftdream/rush/internal/serve/server/wire"
)

// Dispatch carries the WS config-family commands (design §3 S5). Every handler
// runs behind the settings-lock check.
func Dispatch(ctx context.Context, a *appPkg.App, c *hub.Client, msg wire.WSMessage) bool {
	admitted := func(handle func()) func() {
		return func() {
			if admitSettingsWrite(a, c, msg) {
				handle()
			}
		}
	}
	run := func(name string, handle func()) { c.Dispatch(name, msg.ID, admitted(handle)) }
	// In order of arrival: an older scan must not answer after a newer one.
	runSkills := func(name string, handle func()) {
		c.DispatchOrdered(name, msg.ID, "config:skills", admitted(handle))
	}
	switch msg.Type {
	case wire.CmdUnlockSettings:
		run("handleUnlockSettings", func() { handleUnlockSettings(a, c, msg) })
		return true
	case wire.CmdGetConfig:
		run("handleGetConfig", func() { handleGetConfig(a, c, msg) })
		return true
	case wire.CmdGetLogs:
		run("handleGetLogs", func() { handleGetLogs(a, c, msg) })
		return true
	case wire.CmdSetTheme:
		run("handleSetTheme", func() { handleSetTheme(a, c, msg) })
		return true
	case wire.CmdSetKeepAlive:
		run("handleSetKeepAlive", func() { handleSetKeepAlive(a, c, msg) })
		return true
	case wire.CmdSetSessionModels:
		run("handleSetSessionModels", func() { handleSetSessionModels(ctx, a, c, msg) })
		return true
	case wire.CmdRemoveRecentModel:
		run("handleRemoveRecentModel", func() { handleRemoveRecentModel(a, c, msg) })
		return true
	case wire.CmdTrackModelUsage:
		run("handleTrackModelUsage", func() { handleTrackModelUsage(a, c, msg) })
		return true
	case wire.CmdGetScopedModels:
		run("handleGetScopedModels", func() { handleGetScopedModels(a, c, msg) })
		return true
	case wire.CmdSetScopedModel:
		run("handleSetScopedModel", func() { handleSetScopedModel(a, c, msg) })
		return true
	case wire.CmdClearScopedModel:
		run("handleClearScopedModel", func() { handleClearScopedModel(a, c, msg) })
		return true
	case wire.CmdGetCustomRoles:
		run("handleGetCustomRoles", func() { handleGetCustomRoles(a, c, msg) })
		return true
	case wire.CmdSetCustomRole:
		run("handleSetCustomRole", func() { handleSetCustomRole(a, c, msg) })
		return true
	case wire.CmdRemoveCustomRole:
		run("handleRemoveCustomRole", func() { handleRemoveCustomRole(a, c, msg) })
		return true
	case wire.CmdSetProviderKey:
		run("handleSetProviderKey", func() { handleSetProviderKey(a, c, msg) })
		return true
	case wire.CmdRemoveProviderKey:
		run("handleRemoveProviderKey", func() { handleRemoveProviderKey(a, c, msg) })
		return true
	case wire.CmdSetMCPDisabled:
		run("handleSetMCPDisabled", func() { SetMCPDisabled(ctx, a, c, msg) })
		return true
	case wire.CmdAddMCPServer:
		run("handleAddMCPServer", func() { handleAddMCPServer(ctx, a, c, msg) })
		return true
	case wire.CmdRemoveMCPServer:
		run("handleRemoveMCPServer", func() { handleRemoveMCPServer(a, c, msg) })
		return true
	case wire.CmdUpdateMCPServer:
		run("handleUpdateMCPServer", func() { handleUpdateMCPServer(ctx, a, c, msg) })
		return true
	case wire.CmdSetDebug:
		run("handleSetDebug", func() { handleSetDebug(a, c, msg) })
		return true
	case wire.CmdAddContextPath:
		run("handleAddContextPath", func() { handleAddContextPath(a, c, msg) })
		return true
	case wire.CmdRemoveContextPath:
		run("handleRemoveContextPath", func() { handleRemoveContextPath(a, c, msg) })
		return true
	case wire.CmdGetSkills:
		runSkills("handleGetSkills", func() { handleGetSkills(a, c, msg) })
		return true
	case wire.CmdAddSkillsPath:
		runSkills("handleAddSkillsPath", func() { handleAddSkillsPath(a, c, msg) })
		return true
	case wire.CmdRemoveSkillsPath:
		runSkills("handleRemoveSkillsPath", func() { handleRemoveSkillsPath(a, c, msg) })
		return true
	case wire.CmdAddCustomProvider:
		run("handleAddCustomProvider", func() { handleAddCustomProvider(a, c, msg) })
		return true
	case wire.CmdRemoveCustomProvider:
		run("handleRemoveCustomProvider", func() { handleRemoveCustomProvider(a, c, msg) })
		return true
	case wire.CmdUpdateCustomProvider:
		run("handleUpdateCustomProvider", func() { handleUpdateCustomProvider(a, c, msg) })
		return true
	case wire.CmdSetProviderPeakHours:
		run("handleSetProviderPeakHours", func() { handleSetProviderPeakHours(a, c, msg) })
		return true
	case wire.CmdPauseProviderPeakHours:
		run("handlePauseProviderPeakHours", func() { handlePauseProviderPeakHours(a, c, msg) })
		return true
	case wire.CmdResumeProviderPeakHours:
		run("handleResumeProviderPeakHours", func() { handleResumeProviderPeakHours(a, c, msg) })
		return true
	case wire.CmdGetPeakHoursStatus:
		run("handleGetPeakHoursStatus", func() { handleGetPeakHoursStatus(a, c, msg) })
		return true
	default:
		return false
	}
}

// Under a settings lock a web client changes settings only after it proved the
// lock's password on its own connection (unlock_settings). The server process
// --password does not authorize a client.

// settingsWrites are the Dispatch commands that change settings; openCommands
// are all the others. A test keeps the two covering Dispatch, so a new command
// has to be put in one of them.
var settingsWrites = map[string]bool{
	wire.CmdSetTheme:                true,
	wire.CmdSetKeepAlive:            true,
	wire.CmdSetDebug:                true,
	wire.CmdSetScopedModel:          true,
	wire.CmdClearScopedModel:        true,
	wire.CmdSetCustomRole:           true,
	wire.CmdRemoveCustomRole:        true,
	wire.CmdSetProviderKey:          true,
	wire.CmdRemoveProviderKey:       true,
	wire.CmdAddCustomProvider:       true,
	wire.CmdUpdateCustomProvider:    true,
	wire.CmdRemoveCustomProvider:    true,
	wire.CmdSetProviderPeakHours:    true,
	wire.CmdPauseProviderPeakHours:  true,
	wire.CmdResumeProviderPeakHours: true,
	wire.CmdSetMCPDisabled:          true,
	wire.CmdAddMCPServer:            true,
	wire.CmdUpdateMCPServer:         true,
	wire.CmdRemoveMCPServer:         true,
	wire.CmdAddContextPath:          true,
	wire.CmdRemoveContextPath:       true,
	wire.CmdAddSkillsPath:           true,
	wire.CmdRemoveSkillsPath:        true,
}

// Session models live in the session, and the lock never covers the recent
// models history.
var openCommands = map[string]bool{
	wire.CmdGetConfig:          true,
	wire.CmdGetLogs:            true,
	wire.CmdGetScopedModels:    true,
	wire.CmdGetCustomRoles:     true,
	wire.CmdGetSkills:          true,
	wire.CmdGetPeakHoursStatus: true,
	wire.CmdSetSessionModels:   true,
	wire.CmdRemoveRecentModel:  true,
	wire.CmdTrackModelUsage:    true,
	wire.CmdUnlockSettings:     true,
}

// refuseSettings journals the denial and replies with a code the UI knows. The
// password never reaches either.
func refuseSettings(c *hub.Client, msg wire.WSMessage, code, text string) {
	_ = audit.Write(audit.Event{"kind": "command_denied", "cmd": "ws " + msg.Type, "reason": text})
	c.Reply(msg.ID, wire.EventError, wire.SettingsRefusalPayload{Code: code}, text)
}

// admitSettingsWrite answers a refusal itself and reports false. The password
// is verified on every write, so a new lock takes effect at once. API token
// clients are not the web UI: their scopes and the store guard decide.
func admitSettingsWrite(a *appPkg.App, c *hub.Client, msg wire.WSMessage) bool {
	if !settingsWrites[msg.Type] || c.HasAuth() {
		return true
	}
	store := a.Store()
	locked, err := store.SettingsLocked()
	if err != nil {
		c.Reply(msg.ID, wire.EventError, nil, err.Error())
		return false
	}
	if !locked {
		return true
	}
	password := c.SettingsPassword()
	if password == "" {
		refuseSettings(c, msg, wire.SettingsPasswordRequired, "settings are locked: a password is required")
		return false
	}
	if err := store.VerifyLockPassword(password); err != nil {
		refuseSettings(c, msg, wire.SettingsPasswordWrong, "wrong password")
		return false
	}
	return true
}

func handleUnlockSettings(a *appPkg.App, c *hub.Client, msg wire.WSMessage) {
	var p wire.UnlockSettingsPayload
	if err := json.Unmarshal(msg.Payload, &p); err != nil {
		// The decode error may quote the payload, which holds the password.
		c.Reply(msg.ID, wire.EventError, nil, "invalid payload")
		return
	}
	if err := a.Store().VerifyLockPassword(p.Password); err != nil {
		refuseSettings(c, msg, wire.SettingsPasswordWrong, "wrong password")
		return
	}
	c.SetSettingsPassword(p.Password)
	c.Reply(msg.ID, wire.EventResponse, map[string]string{"status": "ok"}, "")
}
