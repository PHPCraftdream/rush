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
	// WorkingDir and GlobalDataPath mirror the spec; projectScopedProviders
	// uses them to classify documents by trust level.
	WorkingDir     string
	GlobalDataPath string
	// ScreenedDocuments are the documents the candidate actually applied
	// (after the consent screen, including any carry-forward sections);
	// WorkspaceDocument is the decoded workspace config, also project-tier.
	// projectScopedProviders reads project-tier provenance from these.
	ScreenedDocuments []docread.StableConfigDocument
	WorkspaceDocument []byte
	// CarriedProjectNetwork: the locked-policy carry replaced the candidate's
	// options.network with the previous generation's value, whose provenance
	// is the previous generation's, not the candidate documents'. Tri-state:
	// nil means no carry fired (documents govern); non-nil is the carried
	// value's provenance.
	CarriedProjectNetwork *bool
}

// AssembleCandidate reads, merges and validates every config input.
func AssembleCandidate(spec CandidateSpec) (*Candidate, error) {
	if err := docread.CheckAuthoritativeBackupOnly(spec.WorkingDir); err != nil {
		return nil, err
	}
	// Every deterministic candidate, absent paths included: this closes the
	// create-after-discovery gap.
	groups := docread.LookupConfigCandidateGroups(spec.WorkingDir)
	c := &Candidate{ConfigPaths: append(groups.Global, groups.Project...), WorkingDir: spec.WorkingDir, GlobalDataPath: spec.GlobalDataPath}

	_, loadedPaths, fingerprints, documents, err := loadConfigCandidateStableForWorkingDir(c.ConfigPaths, spec.WorkingDir)
	if err != nil {
		return nil, fmt.Errorf("failed to load config from paths %v: %w", c.ConfigPaths, err)
	}
	c.LoadedPaths, c.Fingerprints, c.Documents = loadedPaths, fingerprints, documents

	screenedDocs := spec.Screen.Documents(documents)
	c.ScreenedDocuments = screenedDocs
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
		// Provenance follows the bytes the candidate actually APPLIES (the
		// consent-screened ones, screened once here); the raw bytes stay on
		// c.Documents for the integrity checks, which must always see the
		// real file.
		c.WorkspaceDocument = spec.Screen.Document(discovery, data)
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
	merged, err := loadFromBytes([][]byte{mustMarshalConfig(cfg), c.WorkspaceDocument})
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

// projectScopedProviders derives the project-tier provenance of the merged
// candidate from the documents it actually applied: the consent-screened
// documents (which include any carry-forward sections) plus the workspace
// config. Classification is structural, per encoding/json member semantics
// (case-insensitive member matching, never a comparison of resolved or raw
// field values):
//
//   - a provider id under any non-global document's providers object tags
//     that whole merged provider entry;
//   - the candidate's options.network tags "" (the empty provider id the
//     dispatch side consumes), but ONLY when the locked-policy carry did not
//     replace it: a carried network keeps the previous generation's
//     provenance (Candidate.CarriedProjectNetwork), so a carried global
//     proxy is never denied and a carried project network is never laundered;
//   - a project-tier options.responses_transport (never carried) tags every
//     configured provider id.
func projectScopedProviders(c *Candidate) map[string]bool {
	trust := &ConfigStore{workingDir: c.WorkingDir, globalDataPath: c.GlobalDataPath}
	scoped := map[string]bool{}
	if c.CarriedProjectNetwork != nil && *c.CarriedProjectNetwork {
		scoped[""] = true
	}
	tagProviders := func() {
		if c.Config == nil || c.Config.Providers == nil {
			return
		}
		for id := range c.Config.Providers.Seq2() {
			scoped[id] = true
		}
	}
	docs := candidateProjectDocs(c, trust)
	for _, data := range docs {
		var probe struct {
			Providers map[string]json.RawMessage `json:"providers"`
			Options   struct {
				Network            json.RawMessage `json:"network"`
				ResponsesTransport string          `json:"responses_transport"`
			} `json:"options"`
		}
		if err := json.Unmarshal(data, &probe); err != nil {
			continue
		}
		for id := range probe.Providers {
			scoped[id] = true
		}
		if (c.CarriedProjectNetwork == nil) && len(probe.Options.Network) > 0 && string(probe.Options.Network) != "null" {
			scoped[""] = true
		}
		if probe.Options.ResponsesTransport != "" {
			tagProviders()
		}
	}
	return scoped
}

// candidateProjectDocs collects the non-global documents the candidate
// actually applied (consent-screened, carry-forward included) plus the
// workspace config — project-tier by construction (it lives under the
// project's data directory).
func candidateProjectDocs(c *Candidate, trust *ConfigStore) [][]byte {
	docs := make([][]byte, 0, len(c.ScreenedDocuments)+1)
	for _, document := range c.ScreenedDocuments {
		if !document.Present || trust.globalConfigFile(document.Path) {
			continue
		}
		docs = append(docs, document.Data)
	}
	if len(c.WorkspaceDocument) > 0 {
		docs = append(docs, c.WorkspaceDocument)
	}
	return docs
}

// projectScopedFields derives per-provider FIELD provenance from the same
// project-tier documents: which fields of a mixed id (present in global AND
// project documents) actually came from a project document. Direct fields
// are exact — api_key, base_url, each extra_headers key as "header.<k>" — so
// a project doc that only sets base_url never gates an inherited global
// api_key. Discover/composed values have no doc-level field and stay on the
// provider-level wildcard.
func projectScopedFields(c *Candidate) map[string]map[string]bool {
	trust := &ConfigStore{workingDir: c.WorkingDir, globalDataPath: c.GlobalDataPath}
	fields := map[string]map[string]bool{}
	for _, data := range candidateProjectDocs(c, trust) {
		var probe struct {
			Providers map[string]struct {
				APIKey       *json.RawMessage           `json:"api_key"`
				BaseURL      *json.RawMessage           `json:"base_url"`
				ExtraHeaders map[string]json.RawMessage `json:"extra_headers"`
			} `json:"providers"`
		}
		if json.Unmarshal(data, &probe) != nil {
			continue
		}
		for id, entry := range probe.Providers {
			set := fields[id]
			if set == nil {
				set = map[string]bool{}
				fields[id] = set
			}
			if entry.APIKey != nil {
				set["api_key"] = true
			}
			if entry.BaseURL != nil {
				set["base_url"] = true
			}
			for k := range entry.ExtraHeaders {
				set["header."+k] = true
			}
		}
	}
	return fields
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
	// Pin the use-time consent admission to the candidate: the gate closes
	// over the artefact captured BEFORE assembly and is never re-stamped, so
	// a published Config exposes exactly what its build was consented for.
	cfg.SetProviderConsentGate(screen.ProviderAdmission(), projectScopedProviders(c))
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
