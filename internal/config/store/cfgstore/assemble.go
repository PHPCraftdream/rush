// The config candidate assembly that Load and a reload share.

package cfgstore

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"charm.land/catwalk/pkg/catwalk"
	"github.com/PHPCraftdream/rush/internal/config/domains/datadir"
	"github.com/PHPCraftdream/rush/internal/config/io/docread"
	cfgmodel "github.com/PHPCraftdream/rush/internal/config/model"
	cfgmerge "github.com/PHPCraftdream/rush/internal/config/model/merge"
	"github.com/PHPCraftdream/rush/internal/config/providers/catalog"
	"github.com/PHPCraftdream/rush/internal/config/providers/provresolve"
	"github.com/PHPCraftdream/rush/internal/kit/sys/env"
)

// CandidateSpec is what differs between Load and a reload.
type CandidateSpec struct {
	WorkingDir     string
	GlobalDataPath string
	Debug          bool
	// Screen keeps back what project files may not apply; nil-safe.
	Screen *ConsentScreen
	// DataDirectory picks the data directory, given the one the files name.
	DataDirectory func(configured string) string
	// BeforeWorkspace runs once the data directory is known; optional.
	BeforeWorkspace func(dataDirectory string) error
	// AfterWorkspace and AfterExternal are optional.
	AfterWorkspace func(*Candidate) error
	AfterExternal  func()
}

// Candidate is an assembled config with its inputs; providers are not yet
// configured (ConfigureCandidate).
type Candidate struct {
	Config         *cfgmodel.Config
	ConfigPaths    []string
	ExternalPaths  []string
	LoadedPaths    []string
	WorkspacePath  string
	Fingerprints   map[string]docread.Fingerprint
	Documents      []docread.StableConfigDocument
	External       []docread.StableConfigDocument
	KnownProviders []catwalk.Provider
}

// AssembleCandidate reads, merges and validates every config input.
func AssembleCandidate(spec CandidateSpec) (*Candidate, error) {
	if err := docread.CheckAuthoritativeBackupOnly(spec.WorkingDir); err != nil {
		return nil, err
	}
	// Every deterministic candidate, absent paths included: this closes the
	// create-after-discovery gap.
	groups := docread.LookupConfigCandidateGroups(spec.WorkingDir)
	c := &Candidate{ConfigPaths: append(groups.Global, groups.Project...)}

	_, loadedPaths, fingerprints, documents, err := loadConfigCandidateStableForWorkingDir(c.ConfigPaths, spec.WorkingDir)
	if err != nil {
		return nil, fmt.Errorf("failed to load config from paths %v: %w", c.ConfigPaths, err)
	}
	c.LoadedPaths, c.Fingerprints, c.Documents = loadedPaths, fingerprints, documents

	screenedDocs := spec.Screen.Documents(documents)
	screened, _, _ := docread.ConfigDocumentBytes(screenedDocs)
	cfg, err := loadFromBytes(screened)
	if err != nil {
		return nil, fmt.Errorf("failed to load config from paths %v: %w", c.ConfigPaths, err)
	}
	c.Config = cfg

	configured := ""
	if cfg.Options != nil {
		configured = cfg.Options.DataDirectory
	}
	setDefaults(cfg, spec.WorkingDir, spec.DataDirectory(configured))
	if err := validateLimits(cfg.Options); err != nil {
		return nil, err
	}
	if err := docread.CheckBackupOnlySlot(filepath.Join(cfg.Options.DataDirectory, appName+".json")); err != nil {
		return nil, err
	}
	if spec.BeforeWorkspace != nil {
		if err := spec.BeforeWorkspace(cfg.Options.DataDirectory); err != nil {
			return nil, err
		}
	}
	if err := c.mergeWorkspace(spec); err != nil {
		return nil, err
	}
	// After every file: the flag wins.
	if spec.Debug {
		cfg.Options.Debug = true
	}
	if spec.AfterWorkspace != nil {
		if err := spec.AfterWorkspace(c); err != nil {
			return nil, err
		}
	}
	// After the workspace merge, which may set these too.
	if err := cfg.Options.Store.Validate(); err != nil {
		return nil, err
	}
	if err := cfgmodel.ValidateWorktreePublishOptions(cfg.Options); err != nil {
		return nil, err
	}
	trust := &ConfigStore{globalDataPath: spec.GlobalDataPath}
	if err := trust.rejectNonGlobalWorktreePublish(c.Documents); err != nil {
		return nil, err
	}

	// .mcp.json servers (Claude Code format); rush config takes precedence.
	c.ExternalPaths = docread.McpJSONCandidatePaths(spec.WorkingDir)
	c.External, _, err = docread.LoadExternalMCPDocumentsStableForWorkingDir(c.ExternalPaths, c.Fingerprints, spec.WorkingDir)
	if err != nil {
		return nil, fmt.Errorf("failed to load external MCP config: %w", err)
	}
	docread.MergeExternalMCPServersFromDocuments(cfg, c.Documents, spec.Screen.Documents(c.External))
	if spec.AfterExternal != nil {
		spec.AfterExternal()
	}
	// Content, not mtime: this also rejects an ABA edit.
	if candidateInputsChanged(spec.WorkingDir, c.ConfigPaths, c.ExternalPaths, c.Fingerprints) {
		return nil, errReloadDiskChanged
	}

	// Hooks of every source get their matchers compiled here.
	if err := cfg.ValidateHooks(); err != nil {
		return nil, fmt.Errorf("invalid hook configuration: %w", err)
	}
	// Screened: a settings lock holds the options the floor is read from.
	global, project := trust.splitDocuments(screenedDocs)
	if err := cfgmerge.ApplyGlobalFloor(cfg, global, project); err != nil {
		return nil, fmt.Errorf("failed to apply global restrictions: %w", err)
	}
	if err := cfgmodel.ValidateRunWriteScope(cfg.Permissions); err != nil {
		return nil, fmt.Errorf("invalid permissions.run write scope: %w", err)
	}
	if cfg.Options.Worktree != nil {
		if err := cfg.Options.Worktree.Validate(); err != nil {
			return nil, err
		}
	}
	applyEnvironmentDefaults(cfg, spec.WorkingDir)

	if c.KnownProviders, err = Providers(cfg); err != nil {
		return nil, fmt.Errorf("failed to load providers: %w", err)
	}
	return c, nil
}

// mergeWorkspace folds the workspace config in with the highest priority.
func (c *Candidate) mergeWorkspace(spec CandidateSpec) error {
	cfg := c.Config
	discovery := docread.NormalizeDiscoveryPath(docread.WorkspaceConfigPath(cfg.Options.DataDirectory))
	c.WorkspacePath = docread.NormalizeReloadPath(discovery)
	if docread.PathAlreadyLoaded(c.LoadedPaths, c.WorkspacePath) || spec.WorkingDir == "" {
		return nil
	}
	owner, enforce, err := docread.ConfigOwnerForWorkingDir(spec.WorkingDir)
	if err != nil {
		return fmt.Errorf("failed to determine workspace config owner: %w", err)
	}
	data, fingerprint, readErr := docread.ReadStableConfigFileOwned(discovery, owner, enforce)
	switch {
	case readErr == nil:
		if data, err = docread.DecodeConfigDocument(discovery, data); err != nil {
			return fmt.Errorf("failed to decode workspace config %s: %w", c.WorkspacePath, err)
		}
	case !os.IsNotExist(readErr):
		return fmt.Errorf("failed to read workspace config %s: %w", c.WorkspacePath, readErr)
	}
	c.Fingerprints[discovery] = fingerprint
	document := docread.StableConfigDocument{
		Path:    discovery,
		Aliases: []docread.StableConfigAlias{{Path: discovery, Fingerprint: fingerprint}},
	}
	if readErr == nil {
		document.Data, document.Fingerprint, document.Present = data, fingerprint, fingerprint.Exists
	}
	c.Documents = append(c.Documents, document)
	if readErr != nil || len(data) == 0 {
		return nil
	}
	if !json.Valid(data) {
		return fmt.Errorf("invalid JSON in config file %s", c.WorkspacePath)
	}
	merged, err := loadFromBytes([][]byte{mustMarshalConfig(cfg), spec.Screen.Document(discovery, data)})
	if err != nil {
		return fmt.Errorf("failed to merge workspace config %s: %w", c.WorkspacePath, err)
	}
	// Keep the defaults already applied.
	dataDirectory := cfg.Options.DataDirectory
	*cfg = *merged
	setDefaults(cfg, spec.WorkingDir, dataDirectory)
	if err := validateLimits(cfg.Options); err != nil {
		return err
	}
	c.LoadedPaths = append(c.LoadedPaths, c.WorkspacePath)
	return nil
}

func validateLimits(options *cfgmodel.Options) error {
	if err := cfgmodel.ValidateAutoPurgeOptions(options); err != nil {
		return err
	}
	return cfgmodel.ValidateRunLimits(options)
}

// rejectNonGlobalWorktreePublish refuses options.worktree.publish in any
// non-global document: the key is global-only.
func (s *ConfigStore) rejectNonGlobalWorktreePublish(documents []stableConfigDocument) error {
	for _, doc := range documents {
		if !doc.Present || len(doc.Data) == 0 || s.globalConfigFile(doc.Path) {
			continue
		}
		var probe struct {
			Options struct {
				Worktree *struct {
					Publish json.RawMessage `json:"publish"`
				} `json:"worktree"`
			} `json:"options"`
		}
		if err := json.Unmarshal(doc.Data, &probe); err != nil {
			continue
		}
		if probe.Options.Worktree != nil && len(probe.Options.Worktree.Publish) > 0 && string(bytes.TrimSpace(probe.Options.Worktree.Publish)) != "null" {
			return fmt.Errorf("options.worktree.publish is global-only: remove it from %s (only the global rush config can enable publish commands)", doc.Path)
		}
	}
	return nil
}

// applyEnvironmentDefaults fills the defaults that depend on the machine.
func applyEnvironmentDefaults(cfg *cfgmodel.Config, workingDir string) {
	// Keyed on workingDir, not the process CWD: an SDK host runs elsewhere.
	if datadir.WorktreeRoot(workingDir) == "" {
		const depth, items = 2, 100
		LogStartupNotice(cfg.Options.Debug, "No git repository detected in working directory, will limit file walk operations", "depth", depth, "items", items)
		assignIfNil(&cfg.Tools.Ls.MaxDepth, depth)
		assignIfNil(&cfg.Tools.Ls.MaxItems, items)
		assignIfNil(&cfg.Options.TUI.Completions.MaxDepth, depth)
		assignIfNil(&cfg.Options.TUI.Completions.MaxItems, items)
	}
	if os.Getenv("TERM_PROGRAM") == "Apple_Terminal" {
		LogStartupNotice(cfg.Options.Debug, "Detected Apple Terminal, enabling transparent mode")
		assignIfNil(&cfg.Options.TUI.Transparent, true)
	}
}

func assignIfNil[T any](ptr **T, val T) {
	if *ptr == nil {
		*ptr = &val
	}
}

// LogStartupNotice logs an environment-derived default only under debug, so
// that scripted output stays quiet.
func LogStartupNotice(debug bool, msg string, args ...any) {
	if !debug {
		return
	}
	slog.Warn(msg, args...)
}

// ConfigureCandidate configures the providers, the selected models and the
// agents. admit, when set, may refuse the configured providers.
func ConfigureCandidate(
	ctx context.Context,
	c *Candidate,
	baseEnv env.Env,
	resolver VariableResolver,
	dropField func(Scope, string),
	cliModels func() []catalog.LocalCLIModel,
	discoveryProviders map[string]bool,
	screen *ConsentScreen,
	admit func() error,
) error {
	cfg := c.Config
	if err := provresolve.ConfigureProvidersWithScope(ctx, cfg, baseEnv, resolver, c.KnownProviders, dropField, cliModels, discoveryProviders); err != nil && !screen.Tolerates(err) {
		return fmt.Errorf("failed to configure providers: %w", err)
	}
	if admit != nil {
		if err := admit(); err != nil {
			return fmt.Errorf("failed to configure providers: %w", err)
		}
	}
	if !cfg.IsConfigured() {
		slog.Warn("No providers configured")
		return nil
	}
	if err := ConfigureSelectedModels(cfg, c.KnownProviders); err != nil {
		return fmt.Errorf("failed to configure selected models: %w", err)
	}
	cfg.SetupAgents()
	return nil
}
