package wsconfig

// Config-surface handlers: the ConfigWire snapshot clients bootstrap
// from, theme/keep-alive/debug toggles, log tailing, and context- and
// skills-path management.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"

	"charm.land/catwalk/pkg/catwalk"
	"github.com/PHPCraftdream/rush/internal/agent/prompt/skills"
	"github.com/PHPCraftdream/rush/internal/agent/provider/cliprovider"
	appPkg "github.com/PHPCraftdream/rush/internal/app"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/config/providers/discover"
	"github.com/PHPCraftdream/rush/internal/kit/diag/version"
	hub "github.com/PHPCraftdream/rush/internal/serve/server/hub"
	wirePkg "github.com/PHPCraftdream/rush/internal/serve/server/wire"
)

// providerScopeWire reports the scope the provider's effective (merged)
// entry is governed by: the workspace config merges after the global one,
// so a workspace providers.<id> override shadows any global entry and the
// effective scope is "local"; otherwise "global".
func providerScopeWire(store *config.ConfigStore, id string) string {
	if store.HasConfigField(config.ScopeWorkspace, fmt.Sprintf("providers.%s", id)) {
		return "local"
	}
	return "global"
}

func modelInfoWire(model *catwalk.Model, provider string, live map[string]config.ModelEffortInfo) wirePkg.ModelInfoWire {
	info := wirePkg.ModelInfoWire{ID: model.ID, Name: model.Name, ContextWindow: model.ContextWindow}
	switch provider {
	case "openai-codex", "stepfun", "zai":
		if effort, ok := live[model.ID]; ok {
			info.ReasoningLevels = effort.Levels
			info.DefaultReasoningEffort = effort.Default
		}
	default:
		info.ReasoningLevels = model.ReasoningLevels
		info.DefaultReasoningEffort = model.DefaultReasoningEffort
	}
	return info
}

// visibleModelInfos copies a provider's models into the wire, dropping the
// superseded families (see discover.ModelVisible) so the web picker offers
// the same ids the CLI listings do.
func visibleModelInfos(provider string, models []catwalk.Model, live map[string]config.ModelEffortInfo) []wirePkg.ModelInfoWire {
	infos := make([]wirePkg.ModelInfoWire, 0, len(models))
	for i := range models {
		if !discover.ModelVisible(provider, models[i].ID) {
			continue
		}
		infos = append(infos, modelInfoWire(&models[i], provider, live))
	}
	return infos
}

func BuildConfigWire(a *appPkg.App) (wirePkg.ConfigWire, bool) { return buildConfigWire(a) }

func buildConfigWire(a *appPkg.App) (wirePkg.ConfigWire, bool) {
	store := a.Store()
	cfg := store.Config()
	if cfg == nil {
		return wirePkg.ConfigWire{}, false
	}
	wire := wirePkg.ConfigWire{
		Models:    make(map[string]wirePkg.ModelEntryWire, len(cfg.Models)),
		Providers: make(map[string]wirePkg.ProviderWire),
	}
	for k, v := range cfg.Models {
		wire.Models[string(k)] = wirePkg.ModelEntryWire{
			Provider: v.Provider,
			Model:    v.Model,
		}
	}

	enabledIDs := make(map[string]config.ProviderConfig)
	for _, ep := range cfg.EnabledProviders() {
		enabledIDs[ep.ID] = ep
	}

	for _, p := range store.KnownProviders() {
		id := string(p.ID)
		if ep, ok := enabledIDs[id]; ok {
			pw := wirePkg.ProviderWire{Name: p.Name, Enabled: true, Type: string(p.Type), APIKeySet: ep.APIKey != "", Scope: providerScopeWire(store, id), PeakHours: peakHoursToWire(ep.PeakHours), Models: visibleModelInfos(id, ep.Models, ep.LiveEfforts)}
			wire.Providers[id] = pw
		} else {
			pw := wirePkg.ProviderWire{Name: p.Name, Enabled: false, Type: string(p.Type), Scope: providerScopeWire(store, id), Models: visibleModelInfos(id, p.Models, nil)}
			wire.Providers[id] = pw
		}
	}

	for _, ep := range cfg.EnabledProviders() {
		if _, exists := wire.Providers[ep.ID]; !exists {
			// Custom provider not in the known catalog.
			// Built-in auto-detected providers (e.g. local-cli) are not user-added
			// custom providers and must not appear in the Custom Providers modal.
			isCustom := ep.Type != cliprovider.ProviderType
			pw := wirePkg.ProviderWire{
				Name:      ep.Name,
				Enabled:   true,
				Type:      string(ep.Type),
				BaseURL:   ep.BaseURL,
				IsCustom:  isCustom,
				APIKeySet: ep.APIKey != "",
				Scope:     providerScopeWire(store, ep.ID),
				PeakHours: peakHoursToWire(ep.PeakHours),
				Models:    visibleModelInfos(ep.ID, ep.Models, ep.LiveEfforts),
			}
			wire.Providers[ep.ID] = pw
		}
	}

	wire.Debug = cfg.Options.Debug
	if cfg.Options != nil {
		wire.ContextPaths = cfg.Options.ContextPaths
		paths, err := readGlobalSkillsPaths(store)
		if err != nil {
			slog.Warn("ws: failed to read explicit global skills paths for config wire", "err", err)
		} else {
			wire.SkillsPaths = paths
		}
		wire.InitializeAs = cfg.Options.InitializeAs
	}
	if cfg.Options != nil && cfg.Options.TUI != nil {
		wire.Theme = cfg.Options.TUI.Theme
	}
	// KeepAliveEnabled: default ON. nil → true; explicit value passes through.
	wire.KeepAliveEnabled = true
	if cfg.Options != nil && cfg.Options.KeepAliveEnabled != nil {
		wire.KeepAliveEnabled = *cfg.Options.KeepAliveEnabled
	}

	for _, m := range cfg.RecentModels[config.SelectedModelTypeSmart] {
		wire.RecentSmartModels = append(wire.RecentSmartModels, wirePkg.ModelEntryWire{Provider: m.Provider, Model: m.Model})
	}
	for _, m := range cfg.RecentModels[config.SelectedModelTypeFast] {
		wire.RecentFastModels = append(wire.RecentFastModels, wirePkg.ModelEntryWire{Provider: m.Provider, Model: m.Model})
	}
	for _, m := range cfg.RecentModels[config.SelectedModelTypeWorker] {
		wire.RecentWorkerModels = append(wire.RecentWorkerModels, wirePkg.ModelEntryWire{Provider: m.Provider, Model: m.Model})
	}
	for _, m := range cfg.RecentModels[config.SelectedModelTypeReviewer] {
		wire.RecentReviewerModels = append(wire.RecentReviewerModels, wirePkg.ModelEntryWire{Provider: m.Provider, Model: m.Model})
	}

	wire.Version = version.FullVersion()
	wire.CWD = store.WorkingDir()

	return wire, true
}

func handleGetConfig(a *appPkg.App, c *hub.Client, msg wirePkg.WSMessage) {
	wire, ok := buildConfigWire(a)
	if !ok {
		c.Reply(msg.ID, wirePkg.EventError, nil, "config not available")
		return
	}
	c.Reply(msg.ID, wirePkg.EventConfig, wire, "")
}

func handleGetLogs(a *appPkg.App, c *hub.Client, msg wirePkg.WSMessage) {
	var p wirePkg.GetLogsPayload
	if err := json.Unmarshal(msg.Payload, &p); err != nil {
		c.Reply(msg.ID, wirePkg.EventError, nil, "invalid payload")
		return
	}

	// Get log file path
	logPath := a.Store().LogPath()
	if logPath == "" {
		c.Reply(msg.ID, wirePkg.EventError, nil, "log path not configured")
		return
	}

	// Read last N lines from log file
	logs, err := readLastNLines(logPath, p.Lines)
	if err != nil {
		slog.Error("Failed to read log file", "path", logPath, "error", err)
		c.Reply(msg.ID, wirePkg.EventError, nil, fmt.Sprintf("failed to read logs: %v", err))
		return
	}

	c.Reply(msg.ID, wirePkg.EventLogs, logs, "")
}

// readLastNLines reads the last N lines from a file (0 = all lines).
func readLastNLines(path string, n int) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	return readLastNLinesFrom(f, n)
}

const logTailChunkSize = 32 * 1024

func readLastNLinesFrom(file io.ReadSeeker, n int) (string, error) {
	return readLastNLinesFromChunk(file, n, logTailChunkSize)
}

func readLastNLinesFromChunk(file io.ReadSeeker, n, chunkSize int) (string, error) {
	end, err := file.Seek(0, io.SeekEnd)
	if err != nil {
		return "", err
	}
	if n <= 0 {
		if _, err := file.Seek(0, io.SeekStart); err != nil {
			return "", err
		}
		data, err := io.ReadAll(file)
		return string(data), err
	}
	if end == 0 {
		return "", nil
	}
	if chunkSize <= 0 {
		chunkSize = logTailChunkSize
	}

	var data []byte
	position, lineBreaks := end, 0
	for position > 0 {
		size := int64(chunkSize)
		if position < size {
			size = position
		}
		position -= size
		if _, err := file.Seek(position, io.SeekStart); err != nil {
			return "", err
		}
		chunk := make([]byte, int(size))
		if _, err := io.ReadFull(file, chunk); err != nil {
			return "", err
		}
		data = append(chunk, data...)
		for i := len(chunk) - 1; i >= 0; i-- {
			if chunk[i] != '\n' {
				continue
			}
			lineBreaks++
			if lineBreaks == n {
				return string(data[i+1:]), nil
			}
		}
	}
	return string(data), nil
}

func HandleSetTheme(a *appPkg.App, c *hub.Client, msg wirePkg.WSMessage) {
	handleSetTheme(a, c, msg)
}

func HandleSetKeepAlive(a *appPkg.App, c *hub.Client, msg wirePkg.WSMessage) {
	handleSetKeepAlive(a, c, msg)
}

func HandleSetDebug(a *appPkg.App, c *hub.Client, msg wirePkg.WSMessage) {
	handleSetDebug(a, c, msg)
}

func HandleAddContextPath(a *appPkg.App, c *hub.Client, msg wirePkg.WSMessage) {
	handleAddContextPath(a, c, msg)
}

func HandleRemoveContextPath(a *appPkg.App, c *hub.Client, msg wirePkg.WSMessage) {
	handleRemoveContextPath(a, c, msg)
}

func HandleAddSkillsPath(a *appPkg.App, c *hub.Client, msg wirePkg.WSMessage) {
	handleAddSkillsPath(a, c, msg)
}

func HandleRemoveSkillsPath(a *appPkg.App, c *hub.Client, msg wirePkg.WSMessage) {
	handleRemoveSkillsPath(a, c, msg)
}

func handleSetTheme(a *appPkg.App, c *hub.Client, msg wirePkg.WSMessage) {
	var p wirePkg.SetThemePayload
	if err := json.Unmarshal(msg.Payload, &p); err != nil {
		c.Reply(msg.ID, wirePkg.EventError, nil, "invalid payload")
		return
	}
	if err := a.Store().SetConfigFieldWithAuthority(config.ScopeGlobal, "options.tui.theme", p.Theme, c.SettingsWriteAuthority()); err != nil {
		c.Reply(msg.ID, wirePkg.EventError, nil, err.Error())
		return
	}
	if wire, ok := buildConfigWire(a); ok {
		c.Hub().Broadcast(wirePkg.EventConfig, wire)
	}
}

func handleSetKeepAlive(a *appPkg.App, c *hub.Client, msg wirePkg.WSMessage) {
	var p wirePkg.SetKeepAlivePayload
	if err := json.Unmarshal(msg.Payload, &p); err != nil {
		c.Reply(msg.ID, wirePkg.EventError, nil, "invalid payload")
		return
	}
	if err := a.Store().SetConfigFieldWithAuthority(config.ScopeGlobal, "options.keep_alive_enabled", p.Enabled, c.SettingsWriteAuthority()); err != nil {
		c.Reply(msg.ID, wirePkg.EventError, nil, err.Error())
		return
	}
	if wire, ok := buildConfigWire(a); ok {
		c.Hub().Broadcast(wirePkg.EventConfig, wire)
	}
}

// ── Debug settings ────────────────────────────────────────────────────────────

func handleSetDebug(a *appPkg.App, c *hub.Client, msg wirePkg.WSMessage) {
	var p wirePkg.SetDebugPayload
	if err := json.Unmarshal(msg.Payload, &p); err != nil {
		c.Reply(msg.ID, wirePkg.EventError, nil, "invalid payload")
		return
	}
	store := a.Store()
	cfg := store.Config()
	if cfg == nil {
		c.Reply(msg.ID, wirePkg.EventError, nil, "config not available")
		return
	}
	if err := store.SetConfigFieldWithAuthority(config.ScopeGlobal, "options.debug", p.Debug, c.SettingsWriteAuthority()); err != nil {
		slog.Warn("ws: failed to persist debug setting", "err", err)
		c.Reply(msg.ID, wirePkg.EventError, nil, err.Error())
		return
	}
	if wire, ok := buildConfigWire(a); ok {
		c.Hub().Broadcast(wirePkg.EventConfig, wire)
	}
	c.Reply(msg.ID, wirePkg.EventResponse, map[string]string{"status": "ok"}, "")
}

// ── Context paths ─────────────────────────────────────────────────────────────

func handleAddContextPath(a *appPkg.App, c *hub.Client, msg wirePkg.WSMessage) {
	var p wirePkg.AddContextPathPayload
	if err := json.Unmarshal(msg.Payload, &p); err != nil {
		c.Reply(msg.ID, wirePkg.EventError, nil, "invalid payload")
		return
	}
	if p.Path == "" {
		c.Reply(msg.ID, wirePkg.EventError, nil, "path is required")
		return
	}
	store := a.Store()
	cfg := store.Config()
	if cfg == nil {
		c.Reply(msg.ID, wirePkg.EventError, nil, "config not available")
		return
	}
	paths := []string(nil)
	if cfg.Options != nil {
		paths = cfg.Options.ContextPaths
	}
	if slices.Contains(paths, p.Path) {
		c.Reply(msg.ID, wirePkg.EventResponse, map[string]string{"status": "ok"}, "")
		return
	}
	paths = append(slices.Clone(paths), p.Path)
	if err := store.SetConfigFieldWithAuthority(config.ScopeGlobal, "options.context_paths", paths, c.SettingsWriteAuthority()); err != nil {
		slog.Warn("ws: failed to persist context paths", "err", err)
		c.Reply(msg.ID, wirePkg.EventError, nil, err.Error())
		return
	}
	if wire, ok := buildConfigWire(a); ok {
		c.Hub().Broadcast(wirePkg.EventConfig, wire)
	}
	c.Reply(msg.ID, wirePkg.EventResponse, map[string]string{"status": "ok"}, "")
}

func handleRemoveContextPath(a *appPkg.App, c *hub.Client, msg wirePkg.WSMessage) {
	var p wirePkg.RemoveContextPathPayload
	if err := json.Unmarshal(msg.Payload, &p); err != nil {
		c.Reply(msg.ID, wirePkg.EventError, nil, "invalid payload")
		return
	}
	store := a.Store()
	cfg := store.Config()
	if cfg == nil {
		c.Reply(msg.ID, wirePkg.EventError, nil, "config not available")
		return
	}
	if cfg.Options == nil {
		c.Reply(msg.ID, wirePkg.EventResponse, map[string]string{"status": "ok"}, "")
		return
	}
	paths := slices.DeleteFunc(slices.Clone(cfg.Options.ContextPaths), func(s string) bool { return s == p.Path })
	if err := store.SetConfigFieldWithAuthority(config.ScopeGlobal, "options.context_paths", paths, c.SettingsWriteAuthority()); err != nil {
		slog.Warn("ws: failed to persist context paths", "err", err)
		c.Reply(msg.ID, wirePkg.EventError, nil, err.Error())
		return
	}
	if wire, ok := buildConfigWire(a); ok {
		c.Hub().Broadcast(wirePkg.EventConfig, wire)
	}
	c.Reply(msg.ID, wirePkg.EventResponse, map[string]string{"status": "ok"}, "")
}

// ── Skills paths ──────────────────────────────────────────────────────────────

func handleGetSkills(a *appPkg.App, c *hub.Client, msg wirePkg.WSMessage) {
	cfg := a.Config()
	if cfg == nil {
		c.Reply(msg.ID, wirePkg.EventError, nil, "config not available")
		return
	}
	paths := []string{}
	if cfg.Options != nil {
		paths = cfg.Options.SkillsPaths
	}
	discovered := skills.Discover(paths)
	commands := skills.DiscoverCommands(skills.DefaultCommandDirs())
	all := append(discovered, commands...)
	infos := make([]wirePkg.SkillInfo, 0, len(all))
	for _, s := range all {
		infos = append(infos, wirePkg.SkillInfo{
			Name:         s.Name,
			Description:  s.Description,
			Path:         s.Path,
			Source:       s.Source,
			Instructions: s.Instructions,
		})
	}
	c.Reply(msg.ID, wirePkg.EventSkills, wirePkg.SkillsSnapshot{Skills: infos, Paths: paths}, "")
}

func handleAddSkillsPath(a *appPkg.App, c *hub.Client, msg wirePkg.WSMessage) {
	var p wirePkg.AddSkillsPathPayload
	if err := json.Unmarshal(msg.Payload, &p); err != nil {
		c.Reply(msg.ID, wirePkg.EventError, nil, "invalid payload")
		return
	}
	if p.Path == "" {
		c.Reply(msg.ID, wirePkg.EventError, nil, "path is required")
		return
	}
	store := a.Store()
	cfg := store.Config()
	if cfg == nil {
		c.Reply(msg.ID, wirePkg.EventError, nil, "config not available")
		return
	}
	paths, err := readGlobalSkillsPaths(store)
	if err != nil {
		c.Reply(msg.ID, wirePkg.EventError, nil, fmt.Sprintf("failed to read global skills paths: %v", err))
		return
	}
	if slices.Contains(paths, p.Path) {
		c.Reply(msg.ID, wirePkg.EventResponse, map[string]string{"status": "ok"}, "")
		return
	}
	paths = append(paths, p.Path)
	if err := store.SetConfigFieldWithAuthority(config.ScopeGlobal, "options.skills_paths", paths, c.SettingsWriteAuthority()); err != nil {
		slog.Warn("ws: failed to persist skills paths", "err", err)
		c.Reply(msg.ID, wirePkg.EventError, nil, err.Error())
		return
	}
	if wire, ok := buildConfigWire(a); ok {
		c.Hub().Broadcast(wirePkg.EventConfig, wire)
	}
	c.Reply(msg.ID, wirePkg.EventResponse, map[string]string{"status": "ok"}, "")
}

func handleRemoveSkillsPath(a *appPkg.App, c *hub.Client, msg wirePkg.WSMessage) {
	var p wirePkg.RemoveSkillsPathPayload
	if err := json.Unmarshal(msg.Payload, &p); err != nil {
		c.Reply(msg.ID, wirePkg.EventError, nil, "invalid payload")
		return
	}
	store := a.Store()
	cfg := store.Config()
	if cfg == nil {
		c.Reply(msg.ID, wirePkg.EventError, nil, "config not available")
		return
	}
	paths, err := readGlobalSkillsPaths(store)
	if err != nil {
		c.Reply(msg.ID, wirePkg.EventError, nil, fmt.Sprintf("failed to read global skills paths: %v", err))
		return
	}
	if !slices.Contains(paths, p.Path) {
		c.Reply(msg.ID, wirePkg.EventResponse, map[string]string{"status": "ok"}, "")
		return
	}
	paths = slices.DeleteFunc(paths, func(s string) bool { return s == p.Path })
	if err := store.SetConfigFieldWithAuthority(config.ScopeGlobal, "options.skills_paths", paths, c.SettingsWriteAuthority()); err != nil {
		slog.Warn("ws: failed to persist skills paths", "err", err)
		c.Reply(msg.ID, wirePkg.EventError, nil, err.Error())
		return
	}
	if wire, ok := buildConfigWire(a); ok {
		c.Hub().Broadcast(wirePkg.EventConfig, wire)
	}
	c.Reply(msg.ID, wirePkg.EventResponse, map[string]string{"status": "ok"}, "")
}

// readGlobalSkillsPaths returns the paths the global file itself names; the
// effective options also hold the folders of the current project.
func readGlobalSkillsPaths(store *config.ConfigStore) ([]string, error) {
	path, err := store.ConfigPath(config.ScopeGlobal)
	if err != nil {
		return nil, err
	}
	data, err := config.ReadConfigDocumentLight(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, nil
	}
	var document struct {
		Options struct {
			SkillsPaths []string `json:"skills_paths"`
		} `json:"options"`
	}
	if err := json.Unmarshal(data, &document); err != nil {
		return nil, fmt.Errorf("decode global settings document: %w", err)
	}
	return slices.Clone(document.Options.SkillsPaths), nil
}
