package config

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"charm.land/catwalk/pkg/catwalk"
	"github.com/PHPCraftdream/rush/internal/config/io/docread"
	"github.com/PHPCraftdream/rush/internal/config/io/slotmigrate"
	cfgmodel "github.com/PHPCraftdream/rush/internal/config/model"
	"github.com/PHPCraftdream/rush/internal/config/providers/catalog"
	"github.com/PHPCraftdream/rush/internal/config/providers/provresolve"
	"github.com/PHPCraftdream/rush/internal/config/store/cfgstore"
	"github.com/PHPCraftdream/rush/internal/kit/sys/env"
)

var loadAfterProviderConfigTestHook struct {
	sync.RWMutex
	fn func(string)
}

func runLoadAfterProviderConfigTestHook(workingDir string) {
	loadAfterProviderConfigTestHook.RLock()
	hook := loadAfterProviderConfigTestHook.fn
	loadAfterProviderConfigTestHook.RUnlock()
	if hook != nil {
		hook(workingDir)
	}
}

// Load loads the configuration from the default paths and returns a
// ConfigStore that owns both the pure-data Config and all runtime state.
//
// Everything that belongs to one generation (config, workspacePath,
// resolver, knownProviders, loadedPaths) is prepared entirely on local
// variables and only published to the store's snapshot once, at the very
// end, after every step that can mutate the config (setDefaults, workspace
// merge, provider/model configuration, SetupAgents) has already run to
// completion. This mirrors reloadFromDiskLocked's "build fully, then swap
// once" shape so the store never has a window where a reader could observe
// a half-configured config (e.g. providers set but SetupAgents not yet
// run).
// loadOptions carries the optional construction-time inputs of Load.
type loadOptions struct {
	cliModels func() []catalog.LocalCLIModel

	// discoveryProviders restricts network model-catalog discovery (Codex
	// account catalog, stepfun/zai live catalogs, Z.AI effort docs) to the
	// named provider ids. Nil means every provider, exactly as before.
	discoveryProviders map[string]bool
}

// LoadOption customizes Load. Options are applied once, before any disk
// or network work starts.
type LoadOption func(*loadOptions)

// WithCLIModels supplies the locally-available CLI model descriptors used
// to synthesize the built-in local-cli provider during configureProviders.
// Composition roots pass the agent-side detection function here (today
// cliprovider.AvailableCLIModels); passing nil, or not passing the option
// at all, behaves exactly like a machine with no CLI installed. The value
// is stored on the returned ConfigStore and reused by every later reload.
func WithCLIModels(fn func() []catalog.LocalCLIModel) LoadOption {
	return func(o *loadOptions) { o.cliModels = fn }
}

// WithDiscoveryProviders scopes network model-catalog discovery to the
// listed provider ids; a reload of the returned store reuses the same
// scope. Without this option every enabled provider is discovered, as
// before. Calling it with no ids disables network discovery entirely.
func WithDiscoveryProviders(ids ...string) LoadOption {
	return func(o *loadOptions) {
		if o.discoveryProviders == nil {
			o.discoveryProviders = make(map[string]bool, len(ids))
		}
		for _, id := range ids {
			o.discoveryProviders[id] = true
		}
	}
}

func Load(workingDir, dataDir string, debug bool, opts ...LoadOption) (*ConfigStore, error) {
	var options loadOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&options)
		}
	}
	var lastErr error
	// ONE shared migration deadline for every slot and every load attempt.
	ktavCtx, ktavCancel := context.WithTimeout(context.Background(), slotmigrate.KtavMigrationBudget())
	defer ktavCancel()
	for attempt := 0; attempt < reloadMaxAttempts; attempt++ {
		store, err := loadOnce(ktavCtx, workingDir, dataDir, debug, options.cliModels, options.discoveryProviders)
		if !errors.Is(err, errReloadDiskChanged) && !errors.Is(err, errStableReadUnstable) {
			if err == nil {
				store.RecoverOAuthJournalsAtLoad()
			}
			return store, err
		}
		lastErr = err
	}
	return nil, fmt.Errorf("%w after %d attempts: %v", docread.ErrConfigReloadUnstable, reloadMaxAttempts, lastErr)
}

func loadOnce(ktavCtx context.Context, workingDir, dataDir string, debug bool, cliModels func() []catalog.LocalCLIModel, discoveryProviders map[string]bool) (*ConfigStore, error) {
	// Checked before the migration too, so that nothing is converted first.
	if err := docread.CheckAuthoritativeBackupOnly(workingDir); err != nil {
		return nil, err
	}
	// Migrate initial discovery sources before constructing the candidate
	// snapshot. Gated by ktavAutoMigrate (false in this change).
	if err := slotmigrate.KtavMigrateStartupSlots(ktavCtx, workingDir); err != nil {
		return nil, err
	}

	consent := cfgstore.NewConsentScreen(workingDir)
	globalDataPath := docread.NormalizeReloadPath(docread.SelectConfigSlot(GlobalConfigData()))
	var dataDirResolved string
	var dataDirSource DataDirSource
	assembled, err := cfgstore.AssembleCandidate(cfgstore.CandidateSpec{
		WorkingDir:     workingDir,
		GlobalDataPath: globalDataPath,
		Debug:          debug,
		Screen:         consent,
		// Data-directory selection (SD-D #1143, WS-3) runs only here, never
		// on reload.
		DataDirectory: func(configured string) (string, error) {
			resolved, source, err := resolveDataDirectory(workingDir, dataDir, configured)
			if err == nil {
				dataDirResolved, dataDirSource = resolved, source
			}
			return resolved, err
		},
		BeforeWorkspace: func(dataDirectory string) error {
			if err := slotmigrate.KtavMigrateWorkspaceIfNeeded(ktavCtx, workingDir, dataDirectory); err != nil {
				return err
			}
			// KTAV-4b (plan 4.2): convert legacy OAuth recovery journals
			// BEFORE any recovery worker starts, under the same startup
			// deadline. Failures defer and the JSON journal stays active.
			slotmigrate.KtavMigrateOAuthJournalsAtStartup(ktavCtx, []string{
				GlobalConfigData(),
				filepath.Join(dataDirectory, appName+".json"),
			}, workingDir)
			return nil
		},
	})
	if err != nil {
		return nil, err
	}
	cfg, loadedPaths, fingerprints := assembled.Config, assembled.LoadedPaths, assembled.Fingerprints
	configPaths, externalPaths := assembled.ConfigPaths, assembled.ExternalPaths
	configDocuments, externalDocuments := assembled.Documents, assembled.External
	workspacePath, knownProviders := assembled.WorkspacePath, assembled.KnownProviders
	sharedDataDir := dataDirIsSharedOfLinkedWorktree(workingDir, dataDirResolved, dataDirSource)

	// store is constructed with a placeholder snapshot only because
	// configureProviders needs a *ConfigStore to call scope-aware helpers
	// (RemoveConfigField, HasConfigField) that read/write disk paths, not the
	// in-memory config. Its real snapshot is published in one shot inside
	// InitialLoad's build callback below.
	store := NewStore(workingDir, globalDataPath, dataDirSource, sharedDataDir, cliModels, discoveryProviders, &InitialSnapshot{
		Config:        cfg,
		MCPRevisions:  initialMCPRevisions(cfg),
		WorkspacePath: workspacePath,
		LoadedPaths:   loadedPaths,
		Debug:         debug,
	})

	env := env.New()
	// The published runtime resolver stays unguarded: post-reload runtime
	// expansions (global included) must never deny on project consent.
	// Use-time admission is field/provider scoped: the consent-aware
	// candidate resolver below is used ONLY while building this candidate,
	// and published project providers are gated per provider at dispatch via
	// (*Config).ProviderAdmission.
	valueResolver := NewShellVariableResolver(env)
	candidateResolver := NewShellVariableResolver(env, cfgstore.ConsentResolverOption(consent, cfgstore.ProjectScopedProviders(assembled), cfgstore.ProjectScopedFields(assembled)))

	if err := store.InitialLoad(fingerprints, func(publish func(*InitialSnapshot) error) error {
		publishSnapshot := func() *InitialSnapshot {
			return &InitialSnapshot{
				Config:              cfg,
				Resolver:            valueResolver,
				MCPRevisions:        initialMCPRevisions(cfg),
				MCPInputs:           mcpInputFingerprints(configDocuments, externalDocuments),
				ResolverFingerprint: resolverInputFingerprint(env.Env()),
				ResolverDynamic:     configHasDynamicMCPResolution(cfg),
				KnownProviders:      knownProviders,
				LoadedPaths:         loadedPaths,
				WorkspacePath:       workspacePath,
				ConfigPaths:         configPaths,
				ExternalPaths:       externalPaths,
				Documents:           consent.Documents(slices.Concat(configDocuments, externalDocuments)),
				Consent:             consent,
			}
		}

		if err := cfgstore.ConfigureCandidate(context.Background(), assembled, env, candidateResolver, store.RemoveConfigFieldBestEffort, cliModels, discoveryProviders, consent, nil); err != nil {
			return err
		}

		// Verify and publish the fully-prepared generation together with the
		// exact-byte staleness snapshot. publish holds diskWriteMu across the
		// final verification and swap.
		runLoadAfterProviderConfigTestHook(workingDir)
		if err := publish(publishSnapshot()); err != nil {
			return err
		}
		store.VerifyModelsIntegrityAtLoad()
		return nil
	}); err != nil {
		return nil, err
	}
	store.SealUnsignedSections()
	return store, nil
}

// ResolveDataDirectory resolves the effective data directory (honoring
// --data-dir / the project's configured data_directory, defaulting to
// <workingDir>/.rush) WITHOUT the network/provider-fetch/persist side
// effects Load performs — safe for rescue commands (sessions kill/reset
// --force) that must keep working even when the network or DB is
// unreachable.
//
// This intentionally stops after the same pure, local, filesystem-only
// steps Load itself performs before its first network call (Providers):
// load the config files, then setDefaults, which fully resolves
// cfg.Options.DataDirectory. Everything after that in Load — Providers
// (network fetch under a 45s timeout), configureProviders,
// configureSelectedModels (which can persist a corrected model selection
// to the operator's real global config) — never runs here.
//
// Does NOT apply Load's workspace-config-merge step (Load's "Load
// workspace config last" block) — but this is not actually a gap:
// Load's own merge snapshots cfg.Options.DataDirectory BEFORE merging in
// the workspace file, then re-runs setDefaults with that pre-merge value
// afterward (see the "Preserve defaults that setDefaults already
// applied" comment above), which unconditionally restores the pre-merge
// DataDirectory. Load itself can never honor a workspace-scoped
// data_directory override either — the two resolutions are equivalent
// for this field, not an approximation.
func ResolveDataDirectory(workingDir, dataDir string) (string, error) {
	groups := docread.LookupConfigCandidateGroups(workingDir)
	configPaths := append(groups.Global, groups.Project...)

	cfg, _, err := loadFromConfigPaths(configPaths)
	if err != nil {
		return "", fmt.Errorf("failed to load config from paths %v: %w", configPaths, err)
	}

	// Same ordered resolution Load performs (SD-D #1143 WS-3 parity), so
	// rescue commands always land on the data directory Load would pick.
	configuredDataDir := ""
	if cfg.Options != nil {
		configuredDataDir = cfg.Options.DataDirectory
	}
	dataDirResolved, _, err := resolveDataDirectory(workingDir, dataDir, configuredDataDir)
	if err != nil {
		return "", err
	}
	return dataDirResolved, nil
}

// ResolveWorktreeDefaultBase resolves options.worktree.default_base by
// replaying the pure, local, pre-network part of Load: the global and
// project/local candidates, then the workspace config merged last with
// the same precedence. No provider discovery, no network, no ktav
// migration, no disk writes. Empty string means the default: the main
// checkout's HEAD.
func ResolveWorktreeDefaultBase(workingDir, dataDir string) (string, error) {
	wo, err := ResolveWorktreeOptions(workingDir, dataDir)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(wo.DefaultBase), nil
}

// ResolveWorktreeOptions resolves the whole options.worktree block by
// replaying the pure, local, pre-network part of Load (see
// ResolveWorktreeDefaultBase).
func ResolveWorktreeOptions(workingDir, dataDir string) (cfgmodel.WorktreeOptions, error) {
	cfg, err := loadLocalConfig(workingDir, dataDir)
	if err != nil {
		return cfgmodel.WorktreeOptions{}, err
	}
	if cfg.Options == nil || cfg.Options.Worktree == nil {
		return cfgmodel.WorktreeOptions{}, nil
	}
	if err := cfg.Options.Worktree.Validate(); err != nil {
		return cfgmodel.WorktreeOptions{}, err
	}
	return *cfg.Options.Worktree, nil
}

// ReviewerModelConfigured reports whether models.reviewer names a model in
// the resolved config (global + project candidates plus the workspace
// config merge). It replays the pure, local, pre-network part of Load: no
// provider discovery, no network, no ktav migration, no disk writes. Used
// by `rush run --until-review-pass` and `rush queue add --until-review-pass`
// to refuse before anything runs when no reviewer is configured.
func ReviewerModelConfigured(workingDir, dataDir string) (bool, error) {
	cfg, err := loadLocalConfig(workingDir, dataDir)
	if err != nil {
		return false, err
	}
	reviewer, ok := cfg.Models[SelectedModelTypeReviewer]
	return ok && reviewer.Model != "", nil
}

// loadLocalConfig loads the global + project config candidates, applies
// setDefaults and merges the workspace config, without any network or
// persist side effect. Shared by the pure resolvers above; it contains
// exactly the loading logic ResolveWorktreeOptions used to inline.
func loadLocalConfig(workingDir, dataDir string) (*Config, error) {
	groups := docread.LookupConfigCandidateGroups(workingDir)
	configPaths := append(groups.Global, groups.Project...)

	cfg, loadedPaths, _, _, err := loadConfigCandidateStableForWorkingDir(configPaths, workingDir)
	if err != nil {
		return nil, fmt.Errorf("failed to load config from paths %v: %w", configPaths, err)
	}

	// Same ordered data-directory resolution Load performs, so the
	// workspace file we merge below is the one Load would pick.
	configuredDataDir := ""
	if cfg.Options != nil {
		configuredDataDir = cfg.Options.DataDirectory
	}
	dataDirResolved, _, err := resolveDataDirectory(workingDir, dataDir, configuredDataDir)
	if err != nil {
		return nil, err
	}
	setDefaults(cfg, workingDir, dataDirResolved)

	workspaceDiscoveryPath := docread.NormalizeDiscoveryPath(docread.WorkspaceConfigPath(cfg.Options.DataDirectory))
	workspacePath := docread.NormalizeReloadPath(workspaceDiscoveryPath)
	if !docread.PathAlreadyLoaded(loadedPaths, workspacePath) && workingDir != "" {
		expectedOwner, enforceOwner, ownerErr := docread.ConfigOwnerForWorkingDir(workingDir)
		if ownerErr != nil {
			return nil, fmt.Errorf("failed to determine workspace config owner: %w", ownerErr)
		}
		wsData, _, readErr := docread.ReadStableConfigFileOwned(workspaceDiscoveryPath, expectedOwner, enforceOwner)
		if readErr == nil {
			wsData, err = docread.DecodeConfigDocument(workspaceDiscoveryPath, wsData)
			if err != nil {
				return nil, fmt.Errorf("failed to decode workspace config %s: %w", workspacePath, err)
			}
		}
		if readErr == nil && len(wsData) > 0 {
			if !json.Valid(wsData) {
				return nil, fmt.Errorf("invalid JSON in config file %s", workspacePath)
			}
			merged, mergeErr := loadFromBytes(append([][]byte{mustMarshalConfig(cfg)}, wsData))
			if mergeErr != nil {
				return nil, fmt.Errorf("failed to merge workspace config %s: %w", workspacePath, mergeErr)
			}
			// Preserve defaults that setDefaults already applied.
			setDefaults(merged, workingDir, cfg.Options.DataDirectory)
			cfg = merged
		}
	}

	return cfg, nil
}

// mustMarshalConfig marshals the config to JSON bytes, returning empty JSON on
// error.
func mustMarshalConfig(cfg *Config) []byte {
	data, err := json.Marshal(cfg)
	if err != nil {
		return []byte("{}")
	}
	return data
}

// logStartupNotice emits a non-actionable startup diagnostic at Warn
// level only when debug mode is enabled. These notices describe an
// environment-derived default the user cannot act on from a scripted
// invocation ("no git repo means limited walk depth", "Apple Terminal
// means transparent mode"); the config adjustment itself still applies.
// They fired unconditionally on every invocation, including `rush run
// --json` and the `logs`/`sessions`/`mcp` scripting commands,
// polluting stderr that orchestrators capture.
//
// Fork patch (orchestrator UX): callers pass cfg.Options.Debug (which
// folds in both the --debug flag and options.debug from the config
// file), so the verbose path — `rush --debug`, `rush run --debug`,
// OR `"options": {"debug": true}` — still surfaces them while default
// and scripted paths stay quiet. Real provider/config/auth warnings
// elsewhere in Load are unaffected.
func logStartupNotice(debug bool, msg string, args ...any) {
	cfgstore.LogStartupNotice(debug, msg, args...)
}

func configureProviders(ctx context.Context, cfg *Config, baseEnv env.Env, resolver VariableResolver, knownProviders []catwalk.Provider, dropField func(Scope, string), cliModels func() []catalog.LocalCLIModel) error {
	return provresolve.ConfigureProvidersWithScope(ctx, cfg, baseEnv, resolver, knownProviders, dropField, cliModels, nil)
}

func validateAutoPurgeOptions(options *Options) error {
	return cfgmodel.ValidateAutoPurgeOptions(options)
}

// validateMaxConcurrentRuns checks the numeric run and stream limits.
func validateMaxConcurrentRuns(options *Options) error {
	return cfgmodel.ValidateRunLimits(options)
}

const maxConcurrentRunsEnv = "RUSH_MAX_RUNS"

// ParseMaxConcurrentRunsEnv parses one RUSH_MAX_RUNS value. Invalid values
// are a clear error, never silently unlimited.
func ParseMaxConcurrentRunsEnv(raw string) (int, error) {
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%s: invalid value %q: must be a non-negative integer", maxConcurrentRunsEnv, raw)
	}
	return n, nil
}

// ResolveMaxConcurrentRuns resolves the machine-wide run ceiling: the
// global config slots only (the key is global-only, so a workspace config
// can never raise or lower the ceiling), then the RUSH_MAX_RUNS override.
// Unset everywhere resolves to 0 = unlimited.
func ResolveMaxConcurrentRuns() (int, error) {
	groups := docread.LookupConfigCandidateGroups("")
	cfg, _, _, _, err := loadConfigCandidateStableForWorkingDir(groups.Global, "")
	if err != nil {
		return 0, fmt.Errorf("failed to load global config for options.max_concurrent_runs: %w", err)
	}
	value := 0
	if cfg.Options != nil {
		if err := validateMaxConcurrentRuns(cfg.Options); err != nil {
			return 0, err
		}
		value = cfg.Options.MaxConcurrentRuns
	}
	if raw := strings.TrimSpace(os.Getenv(maxConcurrentRunsEnv)); raw != "" {
		return ParseMaxConcurrentRunsEnv(raw)
	}
	return value, nil
}

// GlobalMaxConcurrentRuns reads the raw global-only key: the configured
// value and a validation error for an invalid one. Set reports a non-zero
// configured value; an explicit 0 and an absent key are indistinguishable
// after decoding and both mean unlimited.
func GlobalMaxConcurrentRuns() (value int, set bool, err error) {
	groups := docread.LookupConfigCandidateGroups("")
	cfg, _, _, _, err := loadConfigCandidateStableForWorkingDir(groups.Global, "")
	if err != nil {
		return 0, false, fmt.Errorf("failed to load global config for options.max_concurrent_runs: %w", err)
	}
	if cfg.Options == nil {
		return 0, false, nil
	}
	if err := validateMaxConcurrentRuns(cfg.Options); err != nil {
		return 0, true, err
	}
	return cfg.Options.MaxConcurrentRuns, cfg.Options.MaxConcurrentRuns != 0, nil
}

func ParseAutoPurgeDuration(value string) (time.Duration, error) {
	return cfgmodel.ParseAutoPurgeDuration(value)
}

// Default-value application: setDefaults fills in every option, path, and
// model-map field that the merged config files left unset.
func setDefaults(c *Config, workingDir, dataDir string) {
	cfgstore.SetDefaults(c, workingDir, dataDir)
}

// Config-file discovery and merging: the bounded upward search for
// rush.json files, duplicate-workspace-config detection, and the JSON
// merge that folds every loaded document into one Config.
// lookupConfigs searches config files starting at cwd and walking up
// through the current project. The upward walk stops at the git
// working tree root when one can be detected, otherwise at cwd itself,
// so an unrelated rush.json placed above the project is never picked
// up. Global user-level config locations are always included
// regardless of the boundary.
func lookupConfigs(cwd string) []string {
	candidates := docread.LookupConfigCandidateGroups(cwd)
	// Keep global provenance separate from project provenance. The old
	// first-three rule silently classified a project file as global whenever a
	// global candidate was rejected by the owner policy.
	result := slices.Clone(candidates.Global)
	for _, path := range candidates.Project {
		if info, err := os.Stat(path); err == nil && !info.IsDir() {
			result = append(result, path)
		}
	}
	return result
}

func loadFromConfigPaths(configPaths []string) (*Config, []string, error) {
	cfg, loaded, _, err := loadFromConfigPathsStable(configPaths)
	return cfg, loaded, err
}

// loadFromConfigPathsStable loads each path from a bounded stable byte read.
// The returned fingerprints describe the exact bytes supplied to the JSON
// merge, rather than a separate stat taken before the read. That distinction
// is what rejects an ABA edit (A -> B -> A) when B was the candidate parsed.
func loadFromConfigPathsStable(configPaths []string) (*Config, []string, map[string]reloadFileFingerprint, error) {
	cfg, loaded, fingerprints, _, err := loadConfigCandidateStableForWorkingDir(configPaths, "")
	return cfg, loaded, fingerprints, err
}

func loadConfigCandidateStable(configPaths []string) (*Config, []string, map[string]reloadFileFingerprint, []stableConfigDocument, error) {
	return loadConfigCandidateStableForWorkingDir(configPaths, "")
}

func loadConfigCandidateStableForWorkingDir(configPaths []string, workingDir string) (*Config, []string, map[string]reloadFileFingerprint, []stableConfigDocument, error) {
	documents, err := docread.ReadStableConfigDocumentsWithOwner(configPaths, func(path string) (int, bool, error) {
		return docread.ConfigOwnerPolicyForPath(path, workingDir)
	})
	if err != nil {
		return nil, nil, nil, nil, err
	}
	for i := range documents {
		// A blank document reads like an empty file here too, or the consent
		// preflight would refuse what the load itself accepts.
		if documents[i].Present && len(bytes.TrimSpace(documents[i].Data)) == 0 {
			documents[i].Data = nil
		}
		document := documents[i]
		if document.Present && len(document.Data) > 0 && !json.Valid(document.Data) {
			return nil, nil, nil, nil, fmt.Errorf("invalid JSON in config file %s", document.Path)
		}
		if document.Present {
			if err := validateMCPDisabledOverlays(document.Data); err != nil {
				return nil, nil, nil, nil, fmt.Errorf("invalid MCP configuration in config file %s: %w", document.Path, err)
			}
		}
	}
	configs, loaded, fingerprints := docread.ConfigDocumentBytes(documents)
	docread.AddDocumentAliasFingerprints(fingerprints, documents)

	cfg, err := loadFromBytes(configs)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	return cfg, loaded, fingerprints, documents, nil
}
