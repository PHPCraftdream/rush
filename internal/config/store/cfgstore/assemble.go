// The config candidate assembly that Load and a reload share.

package cfgstore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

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
	DataDirectory func(configured string) (string, error)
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
	// Tag the per-entry PreToolUse consent provenance into EPHEMERAL copies
	// of the screened documents BEFORE the real merge: true in project-tier
	// documents, explicitly false in global ones, so provenance rides the
	// authoritative merge stages and wire ordering. Candidate.Screened
	// Documents stays clean (untagged); a tagging error fails the candidate.
	tagged := slices.Clone(screenedDocs)
	if err := tagHookConsentDocuments(tagged, spec.WorkingDir, spec.GlobalDataPath); err != nil {
		return nil, err
	}
	c.ScreenedDocuments = screenedDocs
	screened, _, _ := docread.ConfigDocumentBytes(tagged)
	cfg, err := loadFromBytes(screened)
	if err != nil {
		return nil, fmt.Errorf("failed to load config from paths %v: %w", c.ConfigPaths, err)
	}
	c.Config = cfg

	configured := ""
	if cfg.Options != nil {
		configured = cfg.Options.DataDirectory
	}
	dataDirectory, err := spec.DataDirectory(configured)
	if err != nil {
		return nil, err
	}
	setDefaults(cfg, spec.WorkingDir, dataDirectory)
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
	c.pinMCPLaunchAdmissions(spec.Screen.LaunchAdmission())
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
	admission := spec.Screen.LaunchAdmission()
	mcpTrust := &ConfigStore{workingDir: spec.WorkingDir, globalDataPath: spec.GlobalDataPath}
	c.ExternalPaths = docread.McpJSONCandidatePaths(spec.WorkingDir)
	c.External, _, err = docread.LoadExternalMCPDocumentsStableForWorkingDir(c.ExternalPaths, c.Fingerprints, spec.WorkingDir)
	if err != nil {
		return nil, fmt.Errorf("failed to load external MCP config: %w", err)
	}
	docread.MergeExternalMCPServersFromDocuments(cfg, c.Documents, spec.Screen.Documents(c.External), func(documentPath, name string) {
		// Exact precedence: only the actually assigned (winning) external
		// entry is bound; global external files stay exempt.
		if mcpTrust.globalConfigFile(documentPath) {
			return
		}
		cfg.MCP[name] = cfg.MCP[name].WithLaunchAdmission(admission)
	})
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
	// Pin the per-entry use-time consent admission right after the hooks are
	// normalized and BEFORE a locked reload's keepLockedPolicy may overwrite
	// Hooks with the previous generation (whose entries keep their own
	// pinned admission funcs, so provenance carries with the carry).
	pinHookConsentAdmission(cfg, spec.Screen.HookAdmission())
	// Screened: a settings lock holds the options the floor is read from.
	global, project := trust.splitDocuments(screenedDocs)
	if err := cfgmerge.ApplyGlobalFloor(cfg, global, project); err != nil {
		return nil, fmt.Errorf("failed to apply global restrictions: %w", err)
	}
	// After the floor: an ignored project value must not fail the load.
	if err := cfgmodel.ValidateMaxConcurrentRequests(cfg.Options.MaxConcurrentRequests); err != nil {
		return nil, err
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
	// The tagged workspace bytes the workspace merge consumes; clean bytes
	// stay on c.WorkspaceDocument.
	var workspaceMergeInput []byte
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
		// A present but empty or whitespace-only workspace config carries no
		// configuration: normalize the decoded content to nil so it behaves
		// exactly like an empty file (the merge below is skipped) while the
		// fingerprint and the document registration keep the raw identity.
		if blankConfigBytes(data) {
			data = nil
		}
		// Provenance follows the bytes the candidate actually APPLIES (the
		// consent-screened ones, screened once here); the raw bytes stay on
		// c.Documents for the integrity checks, which must always see the
		// real file. The workspace merge consumes an EPHEMERAL tagged copy;
		// Candidate.WorkspaceDocument stays clean (untagged).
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
	// Guard prior to the tag decoder: a blank workspace config has no
	// members to tag. The tag runs BEFORE the json.Valid gate so that, if
	// the len arm above is mutated away, the tagger's EOF error is the
	// oracle proving a blank workspace config never reaches the merge
	// untagged.
	if !blankConfigBytes(c.WorkspaceDocument) {
		taggedWorkspace, tagErr := tagHookConsentEntryMarkers(c.WorkspaceDocument, true)
		if tagErr != nil {
			return fmt.Errorf("tag the workspace hook consent provenance: %w", tagErr)
		}
		workspaceMergeInput = taggedWorkspace
	}
	if !json.Valid(data) {
		return fmt.Errorf("invalid JSON in config file %s", c.WorkspacePath)
	}
	merged, err := loadFromBytes([][]byte{mustMarshalConfig(cfg), workspaceMergeInput})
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

// pinMCPLaunchAdmissions pins the screen's captured launch admission onto
// exactly the cfg.MCP entries the project-tier documents the candidate
// actually applied define: the consent-screened rush documents plus the
// merged workspace config (participating only when actually merged, judged
// by the workspace path's global classification). Disabled-only overlays
// and JSON null do not authorize a launch. A nil admission pins nothing.
func (c *Candidate) pinMCPLaunchAdmissions(admission cfgmodel.MCPLaunchAdmission) {
	if admission == nil || c.Config == nil || len(c.Config.MCP) == 0 {
		return
	}
	trust := &ConfigStore{workingDir: c.WorkingDir, globalDataPath: c.GlobalDataPath}
	defined := map[string]struct{}{}
	for _, document := range c.ScreenedDocuments {
		if !document.Present || len(document.Data) == 0 || trust.globalConfigFile(document.Path) {
			continue
		}
		for _, name := range docread.MCPLaunchEntries(document.Data) {
			defined[name] = struct{}{}
		}
	}
	if len(c.WorkspaceDocument) > 0 && !trust.globalConfigFile(c.WorkspacePath) {
		for _, name := range docread.MCPLaunchEntries(c.WorkspaceDocument) {
			defined[name] = struct{}{}
		}
	}
	for name := range c.Config.MCP {
		if _, ok := defined[name]; !ok {
			continue
		}
		c.Config.MCP[name] = c.Config.MCP[name].WithLaunchAdmission(admission)
	}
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

// pinHookConsentAdmission assigns the pinned use-time consent admission to
// exactly the PreToolUse entries the tagged REAL merge marked project-tier
// (per concrete entry, never by tuple or command text, so a genuine global
// entry with an identical tuple stays exempt) and strips the ephemeral
// marker from every entry before publication. A nil admission (non-strict
// or non-consent-gated candidate) pins nothing and only strips.
func pinHookConsentAdmission(cfg *cfgmodel.Config, admission func(context.Context) error) {
	for event, entries := range cfg.Hooks {
		gate := admission != nil && cfgmodel.NormalizeHookEvent(event) == "PreToolUse"
		for i := range entries {
			if gate && entries[i].ConsentProvenance {
				entries[i].SetHookConsentAdmission(admission)
			}
			entries[i].ConsentProvenance = false
		}
	}
}

// hookConsentMarker is the EPHEMERAL JSON member the store injects into
// every PreToolUse hook entry of ephemeral merge inputs (true for project
// tiers, explicitly false for global ones) so per-entry provenance rides
// the authoritative merge stages and wire ordering. pinHookConsentAdmission
// removes it from the typed entries before publication.
const hookConsentMarker = "__rush_consent_project"

// blankConfigBytes reports whether decoded document content carries no
// configuration at all: the bytes are empty or whitespace-only. A present
// blank config file must load like an empty one; its fingerprint still
// records the raw file so staleness tracking keeps seeing it.
func blankConfigBytes(data []byte) bool {
	return len(bytes.TrimSpace(data)) == 0
}

// tagHookConsentDocuments tags every present document in place (the slice
// must be an ephemeral clone); a transformation error fails the candidate —
// an untagged supported project hook must never reach the merge.
func tagHookConsentDocuments(docs []stableConfigDocument, workingDir, globalDataPath string) error {
	trust := &ConfigStore{workingDir: workingDir, globalDataPath: globalDataPath}
	for i := range docs {
		// Guard prior to the tag decoder: a blank document has no members
		// to tag and must not fail the candidate (the raw fingerprint and
		// registration are untouched).
		if !docs[i].Present || blankConfigBytes(docs[i].Data) {
			continue
		}
		tagged, err := tagHookConsentEntryMarkers(docs[i].Data, !trust.globalConfigFile(docs[i].Path))
		if err != nil {
			return fmt.Errorf("tag the hook consent provenance of %s: %w", docs[i].Path, err)
		}
		docs[i].Data = tagged
	}
	return nil
}

// tagHookConsentEntryMarkers rewrites EVERY case-equivalent hooks member of
// one document, preserving the document's member order and each event's
// element order via raw spans. Hooks/event values that are JSON null pass
// through exactly (valid config); null/malformed ENTRY objects pass through
// for ValidateHooks to report. Every valid PreToolUse entry object has all
// its case-fold marker ALIASES dropped (encoding/json falls back to
// case-insensitive member matching, so "__RUSH_CONSENT_PROJECT" would
// otherwise decode into the typed field and spoof provenance) and the
// authoritative marker appended. A non-null non-array event value is an
// error: it fails the candidate instead of silently untagging.
func tagHookConsentEntryMarkers(data []byte, project bool) ([]byte, error) {
	return rewriteJSONObjectMembers(data, func(name string, value json.RawMessage) (json.RawMessage, bool, error) {
		if !strings.EqualFold(name, "hooks") {
			return value, true, nil
		}
		if isJSONNull(value) {
			return value, true, nil
		}
		taggedEvents, err := rewriteJSONObjectMembers(value, func(event string, elements json.RawMessage) (json.RawMessage, bool, error) {
			if cfgmodel.NormalizeHookEvent(event) != "PreToolUse" {
				return elements, true, nil
			}
			if isJSONNull(elements) {
				return elements, true, nil
			}
			rewritten, err := rewriteJSONArrayElements(elements, func(entry json.RawMessage) (json.RawMessage, bool, error) {
				if isJSONNull(entry) {
					return entry, true, nil
				}
				entry, err := rewriteJSONObjectMembers(entry, func(field string, fieldValue json.RawMessage) (json.RawMessage, bool, error) {
					if strings.EqualFold(field, hookConsentMarker) {
						return nil, false, nil
					}
					return fieldValue, true, nil
				})
				if err != nil {
					return nil, false, err
				}
				taggedEntry, err := appendJSONMember(entry, hookConsentMarker, project)
				return taggedEntry, err == nil, err
			})
			return rewritten, err == nil, err
		})
		if err != nil {
			return nil, false, err
		}
		return taggedEvents, true, nil
	})
}

// isJSONNull reports whether raw is exactly JSON null.
func isJSONNull(raw json.RawMessage) bool {
	return string(bytes.TrimSpace(raw)) == "null"
}

// appendJSONMember appends one member to a raw JSON object's last byte '}'.
func appendJSONMember(object []byte, name string, value any) ([]byte, error) {
	var out bytes.Buffer
	out.Write(object[:len(object)-1])
	if !bytes.Equal(bytes.TrimSpace(object), []byte("{}")) {
		out.WriteByte(',')
	}
	key, err := json.Marshal(name)
	if err != nil {
		return nil, err
	}
	memberValue, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	out.Write(key)
	out.WriteByte(':')
	out.Write(memberValue)
	out.WriteByte('}')
	return out.Bytes(), nil
}

// errHookConsentShape marks a value the tagger needed as object/array but
// found otherwise; it fails the candidate instead of silently untagging.
var errHookConsentShape = errors.New("unexpected JSON shape while tagging hook consent provenance")

// rewriteJSONObjectMembers walks a raw JSON object with json.Decoder
// tokens + raw spans, emitting kept members in their original order with
// each value passed through rewrite; keep false omits the member entirely.
func rewriteJSONObjectMembers(data []byte, rewrite func(name string, value json.RawMessage) (json.RawMessage, bool, error)) ([]byte, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if tok, err := decoder.Token(); err != nil {
		return nil, err
	} else if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return nil, fmt.Errorf("%w: want an object", errHookConsentShape)
	}
	var out bytes.Buffer
	out.WriteByte('{')
	emitted := false
	for decoder.More() {
		keyTok, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		name, _ := keyTok.(string)
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, err
		}
		rewritten, keep, err := rewrite(name, value)
		if err != nil {
			return nil, err
		}
		if !keep {
			continue
		}
		if emitted {
			out.WriteByte(',')
		}
		emitted = true
		key, err := json.Marshal(name)
		if err != nil {
			return nil, err
		}
		out.Write(key)
		out.WriteByte(':')
		out.Write(rewritten)
	}
	if _, err := decoder.Token(); err != nil {
		return nil, err
	}
	out.WriteByte('}')
	return out.Bytes(), nil
}

// rewriteJSONArrayElements walks a raw JSON array with json.Decoder tokens
// + raw spans, emitting the elements in their original order with each
// element passed through rewrite.
func rewriteJSONArrayElements(data []byte, rewrite func(json.RawMessage) (json.RawMessage, bool, error)) ([]byte, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if tok, err := decoder.Token(); err != nil {
		return nil, err
	} else if delim, ok := tok.(json.Delim); !ok || delim != '[' {
		return nil, fmt.Errorf("%w: want an array", errHookConsentShape)
	}
	var out bytes.Buffer
	out.WriteByte('[')
	first := true
	for decoder.More() {
		var element json.RawMessage
		if err := decoder.Decode(&element); err != nil {
			return nil, err
		}
		rewritten, keep, err := rewrite(element)
		if err != nil {
			return nil, err
		}
		if !keep {
			continue
		}
		if !first {
			out.WriteByte(',')
		}
		first = false
		out.Write(rewritten)
	}
	if _, err := decoder.Token(); err != nil {
		return nil, err
	}
	out.WriteByte(']')
	return out.Bytes(), nil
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

// PrepareGlobalBaseline lazily builds the healthy strict-config global
// standby generation from the standby inputs captured while the store was
// healthy (see globalBaselineInputs): a Config assembled from ONLY the
// captured global documents (project origin can never taint it), with the
// same floors, environment defaults and hook validation a full candidate
// goes through. It re-reads nothing from disk: the captured bytes are the
// input. previousLocked, when set, carries the previous generation's locked
// policy sections conservatively.
func PrepareGlobalBaseline(ctx context.Context, inputs *globalBaselineInputs) (*Config, error) {
	if inputs == nil {
		return nil, fmt.Errorf("no global standby inputs captured")
	}
	global, _, _ := docread.ConfigDocumentBytes(inputs.documents)

	cfg, err := loadFromBytes(global)
	if err != nil {
		return nil, fmt.Errorf("failed to load global standby config: %w", err)
	}
	// Empty data dir, never the merged project data directory: the standby
	// is global-tier and owns no workspace.
	setDefaults(cfg, inputs.workingDir, "")

	// Only global external (.mcp.json) documents merge in; the rush side is
	// the same global-only document list, so no project origin can leak.
	docread.MergeExternalMCPServersFromDocuments(cfg, inputs.documents, inputs.external)

	if err := cfg.ValidateHooks(); err != nil {
		return nil, fmt.Errorf("invalid hook configuration: %w", err)
	}
	if err := cfgmerge.ApplyGlobalFloor(cfg, global, nil); err != nil {
		return nil, fmt.Errorf("failed to apply global restrictions: %w", err)
	}
	applyEnvironmentDefaults(cfg, inputs.workingDir)

	if inputs.previousLocked != nil {
		cfg.Hooks = inputs.previousLocked.Hooks
		cfg.Permissions = inputs.previousLocked.Permissions
		cfg.Options.Network = inputs.previousLocked.Options.Network
		cfg.Options.MaxConcurrentRequests = maps.Clone(inputs.previousLocked.Options.MaxConcurrentRequests)
	}

	// Configure with a NEW candidate carrying only Config and the same known
	// providers (no catalog re-init): a fresh real resolver with ctx, an
	// empty discovery scope, an unconditional no-op dropField
	// and no admission screen — global origin needs none.
	standby := &Candidate{Config: cfg, KnownProviders: inputs.knownProviders}
	resolver := NewShellVariableResolver(inputs.env, WithContext(ctx))
	err = ConfigureCandidate(ctx, standby, inputs.env, resolver, func(Scope, string) {}, inputs.cliModels, map[string]bool{}, nil, nil)
	if err != nil && !errors.Is(err, provresolve.ErrNoProviders) {
		return nil, err
	}
	return cfg, nil
}

// globalBaselineInputs are the standby inputs captured while the store was
// healthy: already-read global document bytes, the candidate's known
// providers, the environment and the previously accepted locked sections.
// Building from them never re-reads a config file.
type globalBaselineInputs struct {
	documents, external []stableConfigDocument
	knownProviders      []catwalk.Provider
	cliModels           func() []catalog.LocalCLIModel
	env                 env.Env
	workingDir          string
	previousLocked      *Config
}

// initialGlobalBaselineInputs captures the initial load's global-only inputs.
func (s *ConfigStore) initialGlobalBaselineInputs(initial *InitialSnapshot) *globalBaselineInputs {
	if !s.strict || initial == nil {
		return nil
	}
	return s.captureGlobalBaselineInputs(initial.Documents, nil, initial.KnownProviders, env.New(), nil)
}

// captureGlobalBaselineInputs filters docs and external to global files only.
func (s *ConfigStore) captureGlobalBaselineInputs(docs, external []stableConfigDocument, knownProviders []catwalk.Provider, baseEnv env.Env, previousLocked *Config) *globalBaselineInputs {
	var globalDocs, globalExternal []stableConfigDocument
	for _, document := range docs {
		if document.Present && s.globalConfigFile(document.Path) {
			globalDocs = append(globalDocs, document)
		}
	}
	for _, document := range external {
		if document.Present && s.globalConfigFile(document.Path) {
			globalExternal = append(globalExternal, document)
		}
	}
	return &globalBaselineInputs{documents: globalDocs, external: globalExternal, knownProviders: knownProviders, cliModels: s.cliModels, env: baseEnv, workingDir: s.workingDir, previousLocked: previousLocked}
}
