package mcp

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"reflect"
	"strings"

	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/kit/sync/pubsub"
)

func mediaMatchesMagic(data []byte, mediaType string) bool {
	mediaType = strings.ToLower(strings.TrimSpace(strings.SplitN(mediaType, ";", 2)[0]))
	if strings.HasPrefix(mediaType, "image/") {
		// Any image: servers mix up the subtype.
		return strings.HasPrefix(http.DetectContentType(data), "image/") ||
			mediaType == "image/svg+xml" && bytes.Contains(data[:min(len(data), 1024)], []byte("<svg"))
	}
	switch mediaType {
	case "audio/wav", "audio/x-wav", "audio/wave":
		return len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WAVE"
	case "audio/ogg":
		return bytes.HasPrefix(data, []byte("OggS"))
	case "audio/flac", "audio/x-flac":
		return bytes.HasPrefix(data, []byte("fLaC"))
	case "audio/mpeg", "audio/mp3":
		return bytes.HasPrefix(data, []byte("ID3")) || (len(data) >= 2 && data[0] == 0xff && data[1]&0xe0 == 0xe0)
	case "audio/mp4", "audio/m4a":
		return len(data) >= 12 && string(data[4:8]) == "ftyp"
	default:
		return false
	}
}

func startFallbackAfterRetirement(
	name string,
	session *ClientSession,
	cfg *config.ConfigStore,
	result config.MCPMutationResult,
	o *Owner,
) {
	if session == nil {
		o.enqueueFallback(cfg, result)
		return
	}
	adoptSessionForRetirement(name, session)
	session.afterCloseContext(o.lifecycleCtx, func() {
		o.enqueueFallback(cfg, result)
	})
	session.retire()
}

func currentMCPMutationResult(cfg *config.ConfigStore, operation, oldName, newName string) config.MCPMutationResult {
	result := config.MCPMutationResult{
		Operation: operation,
		OldName:   oldName,
		NewName:   newName,
	}
	if current, ok := cfg.MCPConfig(newName); ok {
		result.NewExists = true
		result.NewConfig = current
	}
	if current, ok := cfg.MCPConfig(oldName); ok {
		result.OldExists = true
		result.OldConfig = current
		if operation == "remove" || (operation == "replace" && oldName != newName) {
			result.FallbackExists = true
			result.FallbackConfig = current
		}
	}
	return result
}

type replacementCleanup struct {
	detachedOld *ClientSession
	detachedNew *ClientSession
	canceled    []context.CancelFunc
	events      []replacementEvent
}

type replacementEvent struct {
	kind  pubsub.EventType
	event Event
}

// cleanupReplacementRuntimeLocked leaves both names inactive after a durable
// replacement that can no longer publish its prepared candidate.
func cleanupReplacementRuntimeLocked(o *Owner, cfg *config.ConfigStore, oldName, newName string) replacementCleanup {
	cleanup := replacementCleanup{}
	configured, _ := cfg.Snapshot()
	seen := make(map[string]struct{}, 2)
	for _, name := range []string{oldName, newName} {
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		cleanup.canceled = append(cleanup.canceled, o.invalidateServerLocked(name)...)
		var hadRuntime bool
		if name == oldName {
			cleanup.detachedOld = detachSessionLifecycleLocked(name)
		} else {
			cleanup.detachedNew = detachSessionLifecycleLocked(name)
		}
		_, hadState := states.Get(name)
		if name == oldName && cleanup.detachedOld != nil {
			hadRuntime = true
		}
		if name == newName && cleanup.detachedNew != nil {
			hadRuntime = true
		}
		clearAdvertised(name)
		_, exists := configured.MCP[name]
		if exists {
			setState(name, StateDisabled, nil, nil, Counts{})
			if name == newName || hadRuntime || hadState {
				cleanup.events = append(cleanup.events, replacementEvent{
					kind:  pubsub.UpdatedEvent,
					event: Event{Type: EventStateChanged, Name: name, State: StateDisabled},
				})
			}
		} else {
			states.Del(name)
			emitDeleted := (name == newName && oldName != newName) ||
				(name != newName && (hadRuntime || hadState))
			if emitDeleted {
				cleanup.events = append(cleanup.events, replacementEvent{
					kind:  pubsub.DeletedEvent,
					event: Event{Type: EventStateChanged, Name: name, State: StateDisabled},
				})
			}
		}
	}
	return cleanup
}

// startFallback keeps the old test/helper shape while production callers pass
// the exact durable mutation through startFallbackMutation.
func startFallback(ctx context.Context, cfg *config.ConfigStore, name string, mcpCfg config.MCPConfig, o *Owner) {
	snapshot := cfg.SnapshotMCPAdmission(name)
	result := config.MCPMutationResult{
		Operation:  "fallback",
		OldName:    name,
		NewName:    name,
		Generation: snapshot.Generation,
		NewExists:  snapshot.Exists,
		NewConfig:  mcpCfg,
	}
	startFallbackMutation(ctx, cfg, result, o)
}

func startFallbackMutation(ctx context.Context, cfg *config.ConfigStore, result config.MCPMutationResult, o *Owner) {
	if o == nil {
		return
	}
	name, mcpCfg, selectedExists := fallbackDefinition(result)
	if !selectedExists {
		return
	}
	if result.Operation == "fallback" && mcpCfg.Disabled {
		lease := serverLeaseFor(name)
		if lease.lockContext(ctx, true) {
			setState(name, StateDisabled, nil, nil, Counts{})
			publishStateEvent(name, StateDisabled, nil, Counts{})
			lease.Unlock()
		}
		return
	}
	if !selectedExists || mcpCfg.Disabled {
		return
	}
	if err := o.reconcileUncertainty(ctx, cfg, name); err != nil {
		slog.Debug("Failed to reconcile MCP fallback config", "name", name, "err", err)
		return
	}
	lease := serverLeaseFor(name)
	if !lease.lockContext(ctx, true) {
		return
	}
	var admission serverAdmission
	var resolver config.VariableResolver
	var startErr error
	var startingEvent Event
	var publishStarting bool
	publicationErr := cfg.WithCurrentMCPMutation(result, func() error {
		snapshot := cfg.SnapshotMCPAdmission(name)
		if !snapshot.Exists || snapshot.MCPConfig.Disabled || !reflect.DeepEqual(snapshot.MCPConfig, mcpCfg) {
			return config.ErrMCPMutationStale
		}
		resolver = snapshot.Resolver
		admission, startErr = o.admitServerForConfig(ctx, cfg, name, snapshot.MCPConfig, true)
		if startErr != nil {
			return startErr
		}
		admission.mcpRevision = snapshot.MCPRevision
		admission.resolverRevision = snapshot.ResolverRevision
		admission.mcpAdmission = snapshot
		admission.mutationResult = &result
		startingEvent, publishStarting = admissionStateEventUnpinned(&admission, StateStarting, nil, nil, Counts{})
		return nil
	})
	lease.Unlock()
	if publicationErr == nil && publishStarting {
		publishEvent(pubsub.UpdatedEvent, startingEvent)
	}
	if publicationErr != nil {
		if startErr != nil {
			cleanupFailedAdmission(&admission, startErr)
		}
		return
	}
	go func() {
		if err := initClientAdmittedWithState(ctx, cfg, name, mcpCfg, resolver, &admission, false); err != nil {
			cleanupFailedAdmission(&admission, err)
			slog.Error("Failed to initialize revealed MCP server", "name", name, "err", err)
		}
	}()
}

func fallbackDefinition(result config.MCPMutationResult) (string, config.MCPConfig, bool) {
	if result.Operation == "replace" && result.OldName != result.NewName {
		return result.OldName, result.FallbackConfig, result.FallbackExists
	}
	return result.NewName, result.NewConfig, result.NewExists
}

func clearAdvertised(name string) {
	allTools.Del(name)
	allPrompts.Del(name)
	allResources.Del(name)
}

// Trusted-UI entry points.
//
// Every TrustedUI function below runs the exact same lifecycle machinery as
// its non-trusted counterpart: the same Owner identity and ConfigStore
// binding, leases, admission, epoch fencing, pending-add handling, uncertainty
// checks, and rollback semantics. The only difference is that the durable
// persistence call carries config.SettingsAuthorityTrustedUI, which lifts only
// the settings-lock veto. A failed persistence still preserves the runtime
// exactly as before (persist-before-invalidate).

// enableMCPConfigWithAuthority is enableMCPConfig with an explicit write
// authority for its durable persisters.
func enableMCPConfigWithAuthority(cfg *config.ConfigStore, scope config.Scope, name string, pending *config.MCPConfig, authority config.SettingsWriteAuthority) (config.MCPMutationResult, error) {
	if pending != nil {
		return cfg.PersistMCPConfigResultWithAuthority(scope, name, *pending, authority)
	}
	return cfg.PersistMCPDisabledOverrideResultWithAuthority(scope, name, false, authority)
}

// enableMCPConfigTrustedUI persists an enable with trusted-UI write
// authority, which lifts only the settings-lock veto.
func enableMCPConfigTrustedUI(cfg *config.ConfigStore, scope config.Scope, name string, pending *config.MCPConfig) (config.MCPMutationResult, error) {
	return enableMCPConfigWithAuthority(cfg, scope, name, pending, config.SettingsAuthorityTrustedUI)
}

// DisableServerTrustedUI disables an MCP server using the same lifecycle
// machinery as Owner.DisableServer; only the durable persistence carries the
// trusted-UI write authority, which lifts only the settings-lock veto. A
// failed persistence still preserves the runtime exactly as before
// (persist-before-invalidate).
func DisableServerTrustedUI(ctx context.Context, cfg *config.ConfigStore, name string) error {
	o, err := ensureOwner()
	if err != nil {
		return err
	}
	return disableServerWithResultPersistenceForOwner(o, ctx, cfg, name,
		func(cfg *config.ConfigStore, scope config.Scope, name string, pending *config.MCPConfig) (config.MCPMutationResult, error) {
			if pending != nil {
				return cfg.PersistMCPConfigResultWithAuthority(scope, name, *pending, config.SettingsAuthorityTrustedUI)
			}
			return cfg.PersistMCPDisabledOverrideResultWithAuthority(scope, name, true, config.SettingsAuthorityTrustedUI)
		})
}

// DisableServerTrustedUI disables an MCP server using the same lifecycle
// machinery as the non-trusted DisableServer; only the durable persistence
// carries the trusted-UI write authority, which lifts only the settings-lock
// veto. A failed persistence still preserves the runtime exactly as before
// (persist-before-invalidate). A nil receiver resolves the process-current
// owner exactly like the package-level DisableServerTrustedUI function, so
// callers holding an optional owner can call the method unconditionally.
func (o *Owner) DisableServerTrustedUI(ctx context.Context, cfg *config.ConfigStore, name string) error {
	if o == nil {
		return DisableServerTrustedUI(ctx, cfg, name)
	}
	return disableServerWithResultPersistenceForOwner(o, ctx, cfg, name,
		func(cfg *config.ConfigStore, scope config.Scope, name string, pending *config.MCPConfig) (config.MCPMutationResult, error) {
			if pending != nil {
				return cfg.PersistMCPConfigResultWithAuthority(scope, name, *pending, config.SettingsAuthorityTrustedUI)
			}
			return cfg.PersistMCPDisabledOverrideResultWithAuthority(scope, name, true, config.SettingsAuthorityTrustedUI)
		})
}

// EnableServerTrustedUI re-enables a disabled MCP server using the same
// lifecycle machinery as Owner.EnableServer, including the token-conditional
// enable rollback; only the durable persistence carries the trusted-UI write
// authority, which lifts only the settings-lock veto. A failed persistence
// still preserves the runtime exactly as before (persist-before-invalidate).
func EnableServerTrustedUI(ctx context.Context, cfg *config.ConfigStore, name string) error {
	o, err := ensureOwner()
	if err != nil {
		return err
	}
	return enableServerWithPersistenceAndInitializerAndRollbackForOwner(o, ctx, cfg, name,
		func(cfg *config.ConfigStore, scope config.Scope, name string, pending *config.MCPConfig) (config.MCPMutationResult, error) {
			return enableMCPConfigTrustedUI(cfg, scope, name, pending)
		}, initClientAdmitted, nil, config.SettingsAuthorityTrustedUI)
}

// EnableServerTrustedUI re-enables a disabled MCP server using the same
// lifecycle machinery as the non-trusted EnableServer, including the
// token-conditional enable rollback; only the durable persistence carries the
// trusted-UI write authority, which lifts only the settings-lock veto. A
// failed persistence still preserves the runtime exactly as before
// (persist-before-invalidate). A nil receiver resolves the process-current
// owner exactly like the package-level EnableServerTrustedUI function, so
// callers holding an optional owner can call the method unconditionally.
func (o *Owner) EnableServerTrustedUI(ctx context.Context, cfg *config.ConfigStore, name string) error {
	if o == nil {
		return EnableServerTrustedUI(ctx, cfg, name)
	}
	return enableServerWithPersistenceAndInitializerAndRollbackForOwner(o, ctx, cfg, name,
		func(cfg *config.ConfigStore, scope config.Scope, name string, pending *config.MCPConfig) (config.MCPMutationResult, error) {
			return enableMCPConfigTrustedUI(cfg, scope, name, pending)
		}, initClientAdmitted, nil, config.SettingsAuthorityTrustedUI)
}

// AddServerTrustedUI validates and adds a new MCP server using the same
// lifecycle machinery as Owner.AddServer; only the durable persistence
// carries the trusted-UI write authority, which lifts only the settings-lock
// veto. A failed persistence still preserves the runtime exactly as before
// (persist-before-invalidate).
func AddServerTrustedUI(ctx context.Context, cfg *config.ConfigStore, name string, mcpCfg config.MCPConfig) error {
	o, err := ensureOwner()
	if err != nil {
		return err
	}
	return addServerWithPreparationAndPersistenceForOwner(o, ctx, cfg, name, mcpCfg, prepareClient,
		func(cfg *config.ConfigStore, scope config.Scope, name string, mcpCfg config.MCPConfig) (config.MCPMutationResult, error) {
			return cfg.PersistMCPConfigResultWithAuthority(scope, name, mcpCfg, config.SettingsAuthorityTrustedUI)
		})
}

// AddServerTrustedUI validates and adds a new MCP server using the same
// lifecycle machinery as the non-trusted AddServer; only the durable
// persistence carries the trusted-UI write authority, which lifts only the
// settings-lock veto. A failed persistence still preserves the runtime
// exactly as before (persist-before-invalidate). A nil receiver resolves the
// process-current owner exactly like the package-level AddServerTrustedUI
// function, so callers holding an optional owner can call the method
// unconditionally.
func (o *Owner) AddServerTrustedUI(ctx context.Context, cfg *config.ConfigStore, name string, mcpCfg config.MCPConfig) error {
	if o == nil {
		return AddServerTrustedUI(ctx, cfg, name, mcpCfg)
	}
	return addServerWithPreparationAndPersistenceForOwner(o, ctx, cfg, name, mcpCfg, prepareClient,
		func(cfg *config.ConfigStore, scope config.Scope, name string, mcpCfg config.MCPConfig) (config.MCPMutationResult, error) {
			return cfg.PersistMCPConfigResultWithAuthority(scope, name, mcpCfg, config.SettingsAuthorityTrustedUI)
		})
}

// ReplaceServerTrustedUI prepares a new MCP session completely before changing
// the configured server, using the same lifecycle machinery as
// Owner.ReplaceServer; only the durable persistence carries the trusted-UI
// write authority, which lifts only the settings-lock veto. A failed
// persistence still preserves the runtime exactly as before
// (persist-before-invalidate).
func ReplaceServerTrustedUI(ctx context.Context, cfg *config.ConfigStore, oldName, newName string, mcpCfg config.MCPConfig) error {
	o, err := ensureOwner()
	if err != nil {
		return err
	}
	return replaceServerWithResultPersistenceAndPreparationForOwner(o, ctx, cfg, oldName, newName, mcpCfg,
		func(cfg *config.ConfigStore, scope config.Scope, oldName, newName string, mcpCfg config.MCPConfig) (config.MCPMutationResult, error) {
			return cfg.PersistReplaceMCPResultWithAuthority(scope, oldName, newName, mcpCfg, config.SettingsAuthorityTrustedUI)
		}, prepareClient)
}

// ReplaceServerTrustedUI prepares a new MCP session completely before changing
// the configured server, using the same lifecycle machinery as the
// non-trusted ReplaceServer; only the durable persistence carries the
// trusted-UI write authority, which lifts only the settings-lock veto. A
// failed persistence still preserves the runtime exactly as before
// (persist-before-invalidate). A nil receiver resolves the process-current
// owner exactly like the package-level ReplaceServerTrustedUI function, so
// callers holding an optional owner can call the method unconditionally.
func (o *Owner) ReplaceServerTrustedUI(ctx context.Context, cfg *config.ConfigStore, oldName, newName string, mcpCfg config.MCPConfig) error {
	if o == nil {
		return ReplaceServerTrustedUI(ctx, cfg, oldName, newName, mcpCfg)
	}
	return replaceServerWithResultPersistenceAndPreparationForOwner(o, ctx, cfg, oldName, newName, mcpCfg,
		func(cfg *config.ConfigStore, scope config.Scope, oldName, newName string, mcpCfg config.MCPConfig) (config.MCPMutationResult, error) {
			return cfg.PersistReplaceMCPResultWithAuthority(scope, oldName, newName, mcpCfg, config.SettingsAuthorityTrustedUI)
		}, prepareClient)
}

// RemoveServerTrustedUI removes an MCP server using the same lifecycle
// machinery as Owner.RemoveServer, including the pending-add branch; only the
// durable persistence carries the trusted-UI write authority, which lifts
// only the settings-lock veto. A failed persistence still preserves the
// runtime exactly as before (persist-before-invalidate).
func RemoveServerTrustedUI(cfg *config.ConfigStore, name string) error {
	o, err := ensureOwner()
	if err != nil {
		return err
	}
	return removeServerWithResultPersistenceForOwner(o, cfg, name,
		func(cfg *config.ConfigStore, scope config.Scope, name string) (config.MCPMutationResult, error) {
			if pending := pendingGlobalAddFor(cfg, name); pending != nil {
				return cfg.PersistRemovePendingMCPConfigResultWithAuthority(scope, name, config.SettingsAuthorityTrustedUI)
			}
			return cfg.PersistRemoveMCPConfigResultWithAuthority(scope, name, config.SettingsAuthorityTrustedUI)
		})
}

// RemoveServerTrustedUI removes an MCP server using the same lifecycle
// machinery as the non-trusted RemoveServer, including the pending-add
// branch; only the durable persistence carries the trusted-UI write
// authority, which lifts only the settings-lock veto. A failed persistence
// still preserves the runtime exactly as before (persist-before-invalidate).
// A nil receiver resolves the process-current owner exactly like the
// package-level RemoveServerTrustedUI function, so callers holding an
// optional owner can call the method unconditionally.
func (o *Owner) RemoveServerTrustedUI(cfg *config.ConfigStore, name string) error {
	if o == nil {
		return RemoveServerTrustedUI(cfg, name)
	}
	return removeServerWithResultPersistenceForOwner(o, cfg, name,
		func(cfg *config.ConfigStore, scope config.Scope, name string) (config.MCPMutationResult, error) {
			if pending := pendingGlobalAddFor(cfg, name); pending != nil {
				return cfg.PersistRemovePendingMCPConfigResultWithAuthority(scope, name, config.SettingsAuthorityTrustedUI)
			}
			return cfg.PersistRemoveMCPConfigResultWithAuthority(scope, name, config.SettingsAuthorityTrustedUI)
		})
}
