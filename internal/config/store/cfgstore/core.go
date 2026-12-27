// Package cfgstore: the config store engine (snapshots, reload, disk sync,
// MCP/OAuth write paths, settings staleness). Formed by a pure byte-preserving
// merge of the original 16 leaf files; see docs/plans/2026-11-26-cfgstore-ledger.tsv.

package cfgstore

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"

	"charm.land/catwalk/pkg/catwalk"
	"github.com/PHPCraftdream/rush/internal/config/io/docread"
	"github.com/PHPCraftdream/rush/internal/config/providers/catalog"
	"github.com/PHPCraftdream/rush/internal/config/store/mcpstore"
	"github.com/PHPCraftdream/rush/internal/config/store/oauthcred"
	"github.com/PHPCraftdream/rush/internal/config/store/oauthjournal"
	"github.com/PHPCraftdream/rush/internal/config/store/settings"
)

// RuntimeOverrides holds per-session settings that are never persisted to
// disk. They are applied on top of the loaded Config and survive only for
// the lifetime of the process (or workspace).
type RuntimeOverrides struct {
	SkipPermissionRequests bool
}

// storeSnapshot is an immutable point-in-time view of everything that
// ReloadFromDisk (or a copy-on-write mutator) replaces as one unit. A
// reader that loads a *storeSnapshot via ConfigStore.snap always sees a
// single, internally-consistent generation: config/resolver/knownProviders/
// etc. all came from the same load or the same mutation, never a mix of an
// old and a new generation torn across separate fields.
//
// Fields NOT here (workingDir, globalDataPath) are set once when the
// ConfigStore is constructed and never change afterwards, so they don't
// need to be part of the versioned snapshot.
type storeSnapshot struct {
	config              *Config
	resolver            VariableResolver
	mcpRevisions        map[string]uint64
	mcpInputs           map[string][32]byte
	resolverRevision    uint64
	resolverFingerprint [32]byte
	// resolverDynamic marks command substitutions in MCP fields.
	resolverDynamic    bool
	knownProviders     []catwalk.Provider
	loadedPaths        []string // config files that were successfully loaded
	trackedConfigPaths []string // unique, normalized config file paths
	snapshots          map[string]docread.FileSnapshot
	workspacePath      string // .rush/rush.json (recomputed on every reload)
	overrides          RuntimeOverrides
	// projectDocs are the project documents this generation was built from.
	projectDocs map[string]any
	// unsignedSections are the providers/mcp blocks, per file, of the files
	// Rush does not sign.
	unsignedSections map[string]map[string]any
	// mcpOff names the MCP servers last seen disabled.
	mcpOff map[string]bool
	// consent is the artefact captured at load; the initial publish re-verifies its epoch and grants against the ledger first.
	consent *consentArtefact
	// globalBaseline is the fallback config a failed strict reload published;
	// globalBaselineInputs are the standby inputs it is built from.
	globalBaseline       *Config
	globalBaselineInputs *globalBaselineInputs
	// generation is a monotonically increasing counter assigned at publish
	// time (see ConfigStore.publishLocked). It exists so a long-running
	// candidate build in reloadFromDiskUnlocked (which runs WITHOUT
	// publishMu — see reloadMu) can detect, at publish time, whether some
	// other writer already published a newer generation while the build
	// was in flight, and rebase instead of silently clobbering it with a
	// candidate built from a now-stale base. Never read by anything
	// outside this CAS check; it is not part of the store's public API.
	generation uint64
}

// clone returns a shallow copy of the snapshot. Callers that need to
// change one field (e.g. workspacePath, overrides) can clone then
// mutate the copy before publishing it — the original snapshot, still
// visible to any reader that loaded it earlier, is never touched.
func (sn *storeSnapshot) clone() *storeSnapshot {
	if sn == nil {
		return &storeSnapshot{}
	}
	c := *sn
	return &c
}

// ConfigStore is the single entry point for all config access. It owns the
// pure-data Config, runtime state (working directory, resolver, known
// providers), and persistence to both global and workspace config files.
//
// Thread-safety model: all state that changes together as one logical
// generation (config, resolver, knownProviders, loadedPaths, overrides,
// workspacePath, staleness tracking) lives in an immutable *storeSnapshot
// published through the snap atomic.Pointer. Readers call snap.Load() once
// and read every field from the same snapshot — lock-free, and always a
// single consistent generation. Writers (both ReloadFromDisk and the
// copy-on-write setters like SetCompactMode) serialize against each other
// via publishMu, build a brand new snapshot from a shallow copy of
// the config plus freshly cloned nested collections, and publish it with a
// single snap.Store — the old snapshot, and anything still holding a
// reference to it, is left completely untouched.
type ConfigStore struct {
	snap atomic.Pointer[storeSnapshot]

	// workingDir and globalDataPath are set once at construction time
	// (Load / NewTestStore) and never mutated afterwards, so they are
	// safe to read without synchronization.
	workingDir string
	// dataDirSource records why Load picked the data directory (WS-3:
	// computed once, never changed by reload). The empty value behaves
	// as DataDirSourceDefault -- see DataDirSource().
	dataDirSource DataDirSource
	// sharedDataDir records that the resolved data directory IS the
	// shared directory of a linked worktree even when an explicit
	// source (flag/config) picked it: shared-from-linked is defined by
	// the directory (SD-D #1143). The zero value stays home.
	sharedDataDir  bool
	debug          bool   // --debug, reapplied by reloads
	globalDataPath string // ~/.local/share/rush/rush.json
	// modelsIntegrity records the one-time startup check result. Written
	// once during Load; never recomputed by reload.
	modelsIntegrity     error
	workingDirOwnerOnce sync.Once
	workingDirOwner     int
	workingDirOwnerErr  error
	// substAllowed holds the project commands present at Load or written by an
	// operator since; guarded by trustMu, nil for stores not built by Load.
	substAllowed map[string]struct{}
	trustMu      sync.RWMutex
	// strict is the consent gate as it was at construction; approved is set
	// only on a ConsentScreen's store.
	strict   bool
	approved map[string]struct{}
	// systemConfigPathOverride is a white-box test seam for platforms such as
	// Windows that have no native system config path.
	systemConfigPathOverride string
	// statFile is a test seam for the config-file guard; nil means os.Stat.
	statFile func(string) (os.FileInfo, error)
	// cliModels supplies the locally-available CLI model descriptors that
	// configureProviders synthesizes the built-in local-cli provider from.
	// It is the seam that keeps config free of imports on the agent
	// provider packages: the composition root passes the agent-side
	// detection function at Load time via WithCLIModels. Set once during
	// Load and never mutated afterwards, so reloads read it without
	// synchronization. Nil means no CLI provider is synthesized (the same
	// behavior as today when no CLI binary is available).
	cliModels func() []catalog.LocalCLIModel

	// discoveryProviders is the discovery scope given at Load time via
	// WithDiscoveryProviders; nil discovers every provider. Read-only after
	// Load, so reloads use it without synchronization.
	discoveryProviders map[string]bool

	// publishMu is the single mutex that serialises ALL snapshot
	// publications — both ReloadFromDisk (which rebuilds the entire
	// config from disk) and the copy-on-write mutators (updateConfig,
	// RefreshStalenessSnapshot, CaptureStalenessSnapshot). Every
	// read-current-generation → build-new → snap.Store cycle takes this
	// lock for its full duration, so a writer can never publish a clone
	// built from a stale generation on top of a reload that already
	// published a newer one (the lost-update race that existed when
	// reloadMu and writeMu were separate locks).
	//
	// autoReload's redundant-reload dedup is reloadMu.TryLock() (see
	// reloadMu below), NOT publishMu — Load holds ONLY publishMu for its
	// whole body, never reloadMu, so a re-entrant autoReload call from
	// inside configureProviders (running under Load or a reload) would
	// find reloadMu free, succeed its TryLock, and proceed into
	// buildAndPublishReload, which acquires publishMu itself — on the
	// SAME goroutine already holding it. sync.Mutex is not reentrant in
	// Go, so that self-deadlocks and hangs forever. This is exactly why
	// configureProviders must only ever call removeConfigFieldBestEffort
	// (which never calls autoReload at all) and must NEVER call the full
	// RemoveConfigField/SetConfigFields (which do call autoReload) from a
	// path that runs under a held publishMu.
	publishMu sync.Mutex

	// OAuth workers and the pending-rotation outbox live in the oauthjournal
	// component; pending rotations, credential write serialization and the
	// disk-sync started flag live in the oauthcred component (X4).
	oauthJournalOnce sync.Once
	oauthjournal     *oauthjournal.Store
	oauthCred        *oauthcred.Store

	// Config disk sync worker (role-model hot reload poller). Kept separate
	// from the OAuth worker block so its lifecycle stays independent.
	configSyncMu      sync.Mutex
	configSyncCtx     context.Context
	configSyncCancel  context.CancelFunc
	configSyncWG      sync.WaitGroup
	configSyncStarted bool // Guarded by configSyncMu.
	// configSyncStopped is the terminal stop state: set unconditionally by
	// StopConfigDiskSync (even with nothing started), so a later Start can
	// never resurrect a stopped store. Guarded by configSyncMu.
	configSyncStopped bool
	configSyncOpts    ConfigDiskSyncOptions

	// Credential write serialization moved to the oauthcred component (X4);
	// the root keeps no credential-specific mutex.

	// diskWriteMu serialises the on-disk read-modify-write cycle
	// (os.ReadFile → sjson.Set/Delete → atomicWriteFile) in
	// SetConfigFields, RemoveConfigField, and MCP lifecycle transactions.
	// Without it, two concurrent
	// callers writing to the same rush.json path could each read the
	// pre-write file, apply only their own key, and have the second
	// atomicWriteFile clobber the first — a classic lost-update on the
	// file itself, independent of the in-memory snapshot race that
	// publishMu fixes. It is deliberately separate from publishMu so
	// that disk I/O does not block lock-free snapshot readers, and so
	// that the autoReload call at the end of each disk write (which
	// acquires publishMu via ReloadFromDisk) cannot deadlock against a
	// publishMu already held by the same goroutine. Lock ordering is
	// always publishMu → diskWriteMu (when both are held), and
	// diskWriteMu is always released before autoReload is called.
	diskWriteMu sync.Mutex
	// diskWriteGeneration changes under diskWriteMu after each committed
	// config write, fencing reloads that verified disk before that write.
	diskWriteGeneration uint64

	// reloadMu serialises the CANDIDATE-BUILD phase of a disk reload
	// (loadFromConfigPaths, workspace merge, configureProviders — which
	// includes every shell-substitution ResolveValue call for provider
	// keys/headers — and configureSelectedModels) against other
	// concurrent reload attempts, WITHOUT holding publishMu. This is the
	// fix for the lock-convoy where a single hung "$(...)" in a config
	// value used to block publishMu — and therefore every reader,
	// including unrelated runtime mutators like SetSkipPermissionRequests
	// or SetProviderRuntimeConfig — for as long as the shell substitution
	// ran (up to resolveTimeout).
	//
	// reloadFromDiskUnlocked takes reloadMu, builds a full candidate snapshot
	// from local variables ONLY (no store mutation), verifies fingerprints
	// without publication locks, then briefly takes publishMu and diskWriteMu
	// to validate generations and publish. autoReload uses TryLock on reloadMu (not publishMu) to
	// preserve the original "skip a redundant reload when one is already
	// in progress" behaviour without reintroducing the publishMu hold
	// during the expensive candidate-build phase.
	//
	// Lock ordering when both are held: reloadMu is acquired first and
	// held THROUGH the publishMu acquisition (nested, not sequential —
	// reloadMu is NOT released before publishMu is taken). The global
	// order is always reloadMu → publishMu → diskWriteMu → the
	// inter-process config file lock, consistently in every call path
	// that touches more than one of these; there is no path that
	// acquires them in the reverse order. It is this consistent nesting
	// order — not any claim that the two locks are never held together —
	// that rules out a deadlock here.
	reloadMu reloadMutex

	// reloadPending is set by a disk writer that finishes while reloadMu is
	// held. A queued writer owns the successor handoff; reloadPendingMu closes
	// the hand-off gap when the reloader releases reloadMu.
	reloadPendingMu     sync.Mutex
	reloadPending       bool
	reloadPendingWaiter bool
	// initializing is true only during Load's private setup. Writes made by
	// that setup must not wait for reloadMu held by the same goroutine.
	initializing atomic.Bool
	// initialLoadFingerprints points at Load's private expected-input map while
	// provider/model setup is allowed to perform self-healing writes. It is
	// read and updated only while diskWriteMu is held.
	initialLoadFingerprints map[string]docread.Fingerprint

	// reloadAfterDiskRead is a white-box test seam. It is called after the
	// candidate has read the rush config files and before it is published.
	reloadAfterDiskRead func()

	// Test-only notification after a disk writer queues a successor reload.
	reloadAfterWriteQueued func()

	// reloadAfterExternalRead is a white-box test seam. It is called after
	// the candidate has loaded its stable .mcp.json path set.
	reloadAfterExternalRead func()

	// reloadResolverExpander is a white-box test seam for cancellation during
	// candidate construction. It is nil on production stores.
	reloadResolverExpander Expander

	// reloadBeforePublish is a white-box seam between final input verification
	// and publication.
	reloadBeforePublish func()

	// settings is the settings facade over this store. Constructors install
	// it eagerly; zero-value stores fall back to an ephemeral instance
	// built on demand (see settingsStore).
	settings *settings.Store

	// mcp is the MCP persistence component over this store (X2). Constructors
	// install it eagerly; zero-value stores fall back to an ephemeral
	// instance built on demand (see mcpStore).
	mcp *mcpstore.Store

	// reloadBeforeFinalInputCheck is a white-box seam before final disk I/O.
	reloadBeforeFinalInputCheck func()
}

// loadSnapshot returns the current published snapshot. It never returns
// nil: the store is always constructed with an initial snapshot.
func (s *ConfigStore) loadSnapshot() *storeSnapshot {
	sn := s.snap.Load()
	if sn == nil {
		// Defensive: should not happen for a store built via Load or
		// NewTestStore, but avoids a nil-pointer panic for any
		// zero-value ConfigStore{} a test might construct directly.
		return &storeSnapshot{}
	}
	return sn
}

// publishLocked assigns the next generation number to next and publishes
// it. The caller MUST already hold publishMu — generation is only ever
// assigned/read while holding that lock, so incrementing it here is not
// itself a race even though the field is also readable lock-free via
// loadSnapshot() (readers only ever compare it back against a value they
// captured under publishMu; see reloadFromDiskUnlocked's CAS check).
func (s *ConfigStore) publishLocked(next *storeSnapshot) {
	next.generation = s.loadSnapshot().generation + 1
	s.snap.Store(next)
}

// InitialSnapshot carries everything the initial load publishes as the
// store's first real generation, plus the exact candidate inputs publish
// must re-verify before swapping it in. publishInitialSnapshot derives the
// staleness state (trackedConfigPaths, snapshots) from those inputs under
// diskWriteMu and fixes resolverRevision and generation at 1 — the same
// snapshot composition the pre-seam publish closure in load.go built.
type InitialSnapshot struct {
	Config              *Config
	Resolver            VariableResolver
	MCPRevisions        map[string]uint64
	MCPInputs           map[string][32]byte
	ResolverFingerprint [32]byte
	ResolverDynamic     bool
	KnownProviders      []catwalk.Provider
	LoadedPaths         []string
	WorkspacePath       string
	// configPaths and externalPaths are the candidate input path sets
	// (docread.LookupConfigCandidateGroups / mcpJSONCandidatePaths results) captured by
	// the caller; publish re-verifies them against initialLoadFingerprints.
	ConfigPaths   []string
	ExternalPaths []string
	// Debug is the --debug flag, kept for reloads; read from the NewStore seed.
	Debug bool
	// Documents are the parsed config and .mcp.json inputs.
	Documents []stableConfigDocument
	// Consent screens the documents; nil when consent is not required.
	Consent *ConsentScreen
}

// NewStore constructs a ConfigStore with its construction-time identity —
// the fields that never change after Load (workingDir, globalDataPath,
// dataDirSource, sharedDataDir, cliModels, discoveryProviders) — and
// publishes seed as the
// placeholder snapshot that makes scope-aware helpers usable before the
// real generation exists. Only the placeholder-relevant fields of seed are
// published (config, mcpRevisions, workspacePath, loadedPaths,
// resolverRevision 1). Load is the only production caller, and the store is
// not visible to any other goroutine until loadOnce returns, so the
// placeholder publish needs no synchronization.
func NewStore(workingDir, globalDataPath string, dataDirSource DataDirSource, sharedDataDir bool, cliModels func() []catalog.LocalCLIModel, discoveryProviders map[string]bool, seed *InitialSnapshot) *ConfigStore {
	s := &ConfigStore{
		strict:             ProjectConsentRequired(),
		workingDir:         workingDir,
		globalDataPath:     globalDataPath,
		dataDirSource:      dataDirSource,
		sharedDataDir:      sharedDataDir,
		cliModels:          cliModels,
		discoveryProviders: discoveryProviders,
	}
	s.settings = s.settingsStore()
	s.mcp = s.mcpStore()
	s.oauthCred = s.oauthCredStore()
	if seed != nil {
		s.debug = seed.Debug
		s.snap.Store(&storeSnapshot{
			config:           seed.Config,
			mcpRevisions:     seed.MCPRevisions,
			resolverRevision: 1,
			workspacePath:    seed.WorkspacePath,
			loadedPaths:      seed.LoadedPaths,
		})
	}
	return s
}

// Hold reloadMu AND publishMu during the initial load (same acquisition
// order as buildAndPublishReload: reloadMu -> publishMu), so that
// auto-reload triggered by config-modifying operations inside
// configureProviders (e.g. RemoveConfigField) is skipped instead of
// recursing.
//
// autoReload's redundant-reload dedup is reloadMu.TryLock(), not
// publishMu (see reloadMu's field doc) — holding only publishMu here,
// as this function did before, no longer makes a re-entrant autoReload
// call a safe no-op: it would find reloadMu free, succeed the TryLock,
// and hang forever trying to re-acquire publishMu on this same
// goroutine (sync.Mutex is not reentrant). This was a real,
// 100%-reproducible deadlock on any Load() call where a model role has
// no configured selection yet (confirmed via
// TestModelsBump_NonAtomModel_ReportsCleanly hanging past both a 600s
// and an isolated 30s test timeout with an identical stuck stack).
//
// Acquiring reloadMu here is safe with no other goroutine to race
// against: the *ConfigStore value doesn't exist (and so cannot be
// referenced by anything else) until NewStore constructed it inside
// loadOnce and loadOnce returns it, so nothing outside this call can
// possibly be reloading THIS store concurrently while both locks are
// held.
func (s *ConfigStore) InitialLoad(fingerprints map[string]docread.Fingerprint, build func(publish func(*InitialSnapshot) error) error) error {
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()
	s.publishMu.Lock()
	defer s.publishMu.Unlock()
	s.initializing.Store(true)
	defer s.initializing.Store(false)
	s.initialLoadFingerprints = fingerprints
	defer func() { s.initialLoadFingerprints = nil }()
	return build(s.publishInitialSnapshot)
}

// publishInitialSnapshot re-verifies the candidate inputs under diskWriteMu
// (rejecting with errReloadDiskChanged when any input changed), rebuilds the
// exact-byte staleness snapshot from Load's fingerprint map, and publishes
// the fully-prepared first generation with resolverRevision and generation
// fixed at 1.
func (s *ConfigStore) publishInitialSnapshot(initial *InitialSnapshot) error {
	s.diskWriteMu.Lock()
	defer s.diskWriteMu.Unlock()
	// publishMu is already held (InitialLoad), so publishMu → diskWriteMu →
	// the consent ledger lock preserves the store's global lock order.
	var artefact *consentArtefact
	if initial.Consent != nil {
		if initial.Consent.captureErr != nil {
			return fmt.Errorf("read the project consent record: %w: %w", initial.Consent.captureErr, ErrConsentEpochChanged)
		}
		artefact = initial.Consent.artefact
	}
	if candidateInputsChanged(s.workingDir, initial.ConfigPaths, initial.ExternalPaths, s.initialLoadFingerprints) {
		return errReloadDiskChanged
	}
	configCandidateGroups := docread.LookupConfigCandidateGroups(s.workingDir)
	stalenessPaths := docread.ConfigAndMCPStalenessPaths(append(configCandidateGroups.Global, configCandidateGroups.Project...), s.workingDir)
	stalenessPaths = append(stalenessPaths, initial.WorkspacePath, s.globalDataPath)
	trackedPaths, snapshots := docread.ReloadStalenessState(stalenessPaths, s.initialLoadFingerprints)
	next := &storeSnapshot{
		config:               initial.Config,
		resolver:             initial.Resolver,
		mcpRevisions:         initial.MCPRevisions,
		mcpInputs:            initial.MCPInputs,
		resolverRevision:     1,
		resolverFingerprint:  initial.ResolverFingerprint,
		resolverDynamic:      initial.ResolverDynamic,
		knownProviders:       initial.KnownProviders,
		loadedPaths:          initial.LoadedPaths,
		trackedConfigPaths:   trackedPaths,
		snapshots:            snapshots,
		workspacePath:        initial.WorkspacePath,
		projectDocs:          s.startSubstitutions(initial.Documents),
		unsignedSections:     s.startUnsignedSections(initial.Documents, initial.WorkspacePath),
		consent:              artefact,
		globalBaselineInputs: s.initialGlobalBaselineInputs(initial),
		generation:           1,
	}
	// Only snap.Store runs under the artefact's ledger lock (held through the callback).
	return artefact.publish(context.Background(), func() error {
		s.snap.Store(next)
		return nil
	})
}

// Config returns the pure-data config struct (read-only after load).
func (s *ConfigStore) Config() *Config {
	return s.loadSnapshot().config
}

// Generation returns the current generation number of the config snapshot.
// The generation is incremented on every config mutation (reload, set operations, etc.).
// Callers can use this to detect when config has changed and invalidate caches.
func (s *ConfigStore) Generation() uint64 {
	return s.loadSnapshot().generation
}

// Snapshot returns both the config and its generation atomically from a single
// storeSnapshot. This prevents reading config and generation separately and
// getting inconsistent results if a reload occurs between the two reads
// (task #341, P1-3).
func (s *ConfigStore) Snapshot() (*Config, uint64) {
	sn := s.loadSnapshot()
	return sn.config, sn.generation
}

// SnapshotWithResolver returns the config, resolver, and generation from one
// immutable store snapshot.
func (s *ConfigStore) SnapshotWithResolver() (*Config, VariableResolver, uint64) {
	sn := s.loadSnapshot()
	return sn.config, sn.resolver, sn.generation
}

// SnapshotWithResolverAndMCPRevisions returns the config, a copy of the MCP
// revision map, and the resolver revision from one immutable store snapshot.
func (s *ConfigStore) SnapshotWithResolverAndMCPRevisions() (*Config, VariableResolver, map[string]uint64, uint64) {
	sn := s.loadSnapshot()
	return sn.config, sn.resolver, maps.Clone(sn.mcpRevisions), sn.resolverRevision
}

// WorkingDir returns the current working directory.
func (s *ConfigStore) WorkingDir() string {
	return s.workingDir
}

// DataDirSource returns why Load picked Options.DataDirectory (SD-D
// #1143): flag, config, legacy-local, shared, dev-isolated, or default.
// Reload never changes it (WS-3).
func (s *ConfigStore) DataDirSource() DataDirSource {
	if s.dataDirSource == "" {
		return DataDirSourceDefault
	}
	return s.dataDirSource
}

// WorkspaceHome reports whether this store's client owns its own data
// directory: false only when Load resolved the shared directory of a linked
// worktree, by redirection or by an explicit flag/config value pointing at it
// (WS-1: legacy unbound session rows belong to home clients only). Reload
// never changes it (WS-3).
func (s *ConfigStore) WorkspaceHome() bool {
	return !(s.sharedDataDir || s.DataDirSource() == DataDirSourceShared)
}

// MayMigrateData reports whether this process may apply pending schema
// migrations to the data directory's database (SD-D #1143 section 2):
// only a DEV build running against the SHARED directory of a linked
// worktree -- reached by redirection or by an explicit source -- is
// barred -- branch builds must never migrate the shared DB,
// while deployed binaries migrate from anywhere and dev builds on their
// own (dev-isolated / home) directories migrate as always.
func (s *ConfigStore) MayMigrateData() bool {
	return !(s.sharedDataDir || s.DataDirSource() == DataDirSourceShared) || !isDevBuild()
}

// Resolver returns the variable resolver.
func (s *ConfigStore) Resolver() VariableResolver {
	return s.loadSnapshot().resolver
}

// Resolve resolves a variable reference using the configured resolver.
func (s *ConfigStore) Resolve(key string) (string, error) {
	resolver := s.loadSnapshot().resolver
	if resolver == nil {
		return "", fmt.Errorf("no variable resolver configured")
	}
	return resolver.ResolveValue(key)
}

// KnownProviders returns the list of known providers. The returned slice
// is not copied: reload/mutation always replaces the whole slice (never
// mutates an existing one in place), so a snapshot's backing array is
// never written to after publication and it's safe to hand it out
// directly.
func (s *ConfigStore) KnownProviders() []catwalk.Provider {
	return s.loadSnapshot().knownProviders
}

// SetupAgents (re)configures the coder and task agents on the CURRENT
// generation, through the copy-on-write updateConfig path — it does NOT
// mutate the currently-published *Config in place (that was the P2.1 bug
// this method used to have before being briefly removed as dead code; it
// turned out to still be a real, load-bearing test helper — see
// coordinator_test.go's newRoleModelTestCoordinator/newWorkerToolTestCoordinator/
// TestBuildTools_CoderHasAskQuestion, which call this on a from-scratch
// config where IsConfigured() is false, so config.Load's own
// configureSelectedModels/SetupAgents call never ran and Agents would
// otherwise stay empty). Config.SetupAgents itself only reads
// Options/DisabledTools and assigns a fresh Agents map, so running it on a
// clone and publishing that clone is a correct, race-free way to expose the
// same behavior at the ConfigStore level.
func (s *ConfigStore) SetupAgents() {
	s.updateConfig(func(cfgCopy *Config) {
		cfgCopy.SetupAgents()
	})
}

// Overrides returns the runtime overrides as a value copy. Callers cannot
// mutate the store's internal snapshot state through the returned value —
// use SetSkipPermissionRequests for writes, which goes through the
// copy-on-write publish path (publishMu + clone + atomic Store) so the
// change is visible as a new generation and survives subsequent reloads
// (reloadFromDiskLocked carries overrides forward from prev.overrides).
func (s *ConfigStore) Overrides() RuntimeOverrides {
	return s.loadSnapshot().overrides
}

// SetSkipPermissionRequests sets the SkipPermissionRequests runtime override
// through the copy-on-write path (publishMu + snapshot clone + atomic Store),
// so the change is visible as a new generation and survives subsequent
// reloads (reloadFromDiskLocked carries overrides forward from prev.overrides).
// Unlike the old Overrides() pointer-return pattern, this cannot lose the
// write to a concurrent reload that publishes a new snapshot between the
// caller's read and write.
func (s *ConfigStore) SetSkipPermissionRequests(v bool) {
	s.publishMu.Lock()
	defer s.publishMu.Unlock()
	cur := s.loadSnapshot()
	next := cur.clone()
	next.overrides.SkipPermissionRequests = v
	s.publishLocked(next)
}

// LoadedPaths returns the config file paths that were successfully loaded.
// Returns a copy so callers can't mutate the snapshot's backing array.
func (s *ConfigStore) LoadedPaths() []string {
	return slices.Clone(s.loadSnapshot().loadedPaths)
}

// MCPConfig returns a copy of one MCP server configuration and whether it
// exists. The returned value is detached from the published snapshot.
func (s *ConfigStore) MCPConfig(name string) (MCPConfig, bool) {
	config := s.loadSnapshot().config
	if config == nil {
		return MCPConfig{}, false
	}
	mcpConfig, ok := config.MCP[name]
	if !ok {
		return MCPConfig{}, false
	}
	return cloneMCPConfig(mcpConfig), true
}

// cloneMCPConfig returns a deep-enough copy of one MCP definition: every
// nested map/slice is cloned so a detached value never aliases the
// published snapshot.
func cloneMCPConfig(m MCPConfig) MCPConfig {
	m.Env = maps.Clone(m.Env)
	m.Args = slices.Clone(m.Args)
	m.DisabledTools = slices.Clone(m.DisabledTools)
	m.EnabledTools = slices.Clone(m.EnabledTools)
	m.Headers = maps.Clone(m.Headers)
	return m
}

// updateConfig applies a targeted, copy-on-write mutation to the store's
// config and publishes it as a new generation.
//
// It takes publishMu (serialising all copy-on-write mutators AND reloads
// against each other — without it, two concurrent callers could both read
// the same starting snapshot, apply their own change to independent copies,
// and have the second Store() silently discard the first writer's change;
// worse, a concurrent reload's fresh-from-disk generation could be
// silently overwritten by a writer publishing a clone of the pre-reload
// generation),
// shallow-copies the top-level *Config (cfgCopy := *cur.config), and hands
// the mutate callback a pointer to that copy. mutate is responsible for
// cloning any nested map/pointer it intends to change (e.g. Options, a
// map[K]V field) before writing through it — updateConfig only guarantees
// the top-level struct is a fresh copy, not anything it points to. Once
// mutate returns, the new *Config is published as part of a new
// storeSnapshot (resolver/knownProviders/etc. carried over unchanged from
// the snapshot the mutation started from) via a single atomic Store.
//
// This is intentionally synchronous and always publishes — callers that
// also persist to disk (the common case: every setter below writes through
// SetConfigField/SetConfigFields right after) will shortly see their
// change superseded by autoReload's own fresh-from-disk snapshot; that's
// fine and matches pre-refactor semantics, where the in-memory mutation
// was always a best-effort "make the change visible immediately" step
// ahead of the disk-round-trip reload. When autoReload is skipped (no
// workingDir configured, e.g. in unit tests), this in-memory mutation is
// the only durable change, exactly as before.
func (s *ConfigStore) updateConfig(mutate func(cfgCopy *Config)) {
	s.publishMu.Lock()
	defer s.publishMu.Unlock()
	s.updateConfigLocked(mutate)
}

// updateConfigLocked applies the same copy-on-write mutation as
// updateConfig but WITHOUT acquiring publishMu. The caller MUST already
// hold publishMu.
//
// It exists for re-entrant in-memory mutators that already hold
// publishMu: updateConfigLocked applies the mutation without
// re-acquiring the lock. Without this separation, updateConfig would
// deadlock on the Lock call because the calling goroutine already holds
// publishMu.
func (s *ConfigStore) updateConfigLocked(mutate func(cfgCopy *Config)) {
	cur := s.loadSnapshot()
	next := cur.clone()

	var cfgCopy Config
	if cur.config != nil {
		cfgCopy = *cur.config
	}
	mutate(&cfgCopy)
	next.config = &cfgCopy
	next.mcpRevisions = mcpRevisionDiff(cur.mcpRevisions, cur.config, next.config, cur.mcpInputs, next.mcpInputs)
	next.resolverDynamic = configHasDynamicMCPResolution(next.config)

	s.publishLocked(next)
}

// NewTestStore creates a ConfigStore for testing purposes.
func NewTestStore(cfg *Config, loadedPaths ...string) *ConfigStore {
	return NewTestStoreWithResolver(cfg, nil, loadedPaths...)
}

// NewTestStoreWithResolver creates a ConfigStore for tests with an explicit
// resolver, allowing callers to exercise the same resolver boundary as an
// application-loaded store without disk I/O.
func NewTestStoreWithResolver(cfg *Config, resolver VariableResolver, loadedPaths ...string) *ConfigStore {
	s := &ConfigStore{}
	s.settings = s.settingsStore()
	s.mcp = s.mcpStore()
	s.oauthCred = s.oauthCredStore()
	s.snap.Store(&storeSnapshot{
		config:           cfg,
		resolver:         resolver,
		mcpRevisions:     initialMCPRevisions(cfg),
		resolverRevision: 1,
		resolverDynamic:  configHasDynamicMCPResolution(cfg),
		loadedPaths:      loadedPaths,
	})
	return s
}

// NewLibraryStore builds a ConfigStore for the embeddable SDK's library
// mode: the given fully-explicit Config is published as the store's sole
// snapshot generation with no disk I/O of any kind. workingDir (possibly
// empty for an ephemeral session) is recorded as the store's working
// directory, and an identity resolver is installed so literal API keys
// and base URLs pass through unchanged (buildProvider resolves provider
// settings through the store; a nil resolver would silently blank them).
// This deliberately is not NewTestStore: that constructor is test-scoped
// by name and leaves workingDir and the resolver unset, both of which
// library mode needs (tools and prompt building root every path at
// store.WorkingDir()).
func NewLibraryStore(cfg *Config, workingDir string) *ConfigStore {
	s := &ConfigStore{workingDir: workingDir}
	s.settings = s.settingsStore()
	s.mcp = s.mcpStore()
	s.oauthCred = s.oauthCredStore()
	s.snap.Store(&storeSnapshot{
		config:           cfg,
		resolver:         IdentityResolver(),
		mcpRevisions:     initialMCPRevisions(cfg),
		resolverRevision: 1,
		resolverDynamic:  configHasDynamicMCPResolution(cfg),
	})
	return s
}

// testStoreOpts configures the fields newTestConfigStore should set on the
// snapshot/store it builds. Only used by this package's own white-box
// tests, which used to build ConfigStore{config: ..., globalDataPath: ...}
// literals directly — that stopped compiling once config/workspacePath
// moved behind the snap atomic.Pointer, so tests now go through this
// helper instead.
type testStoreOpts struct {
	config         *Config
	globalDataPath string
	workspacePath  string
	resolver       VariableResolver
	loadedPaths    []string
}

// newTestConfigStore builds a *ConfigStore for this package's white-box
// tests from the given options, publishing them as a single snapshot the
// same way production code does. globalDataPath is stored directly on the
// ConfigStore (it's the one config-related field that isn't part of the
// snapshot), everything else goes into the initial storeSnapshot.
func newTestConfigStore(opts testStoreOpts) *ConfigStore {
	s := &ConfigStore{globalDataPath: opts.globalDataPath}
	s.settings = s.settingsStore()
	s.mcp = s.mcpStore()
	s.oauthCred = s.oauthCredStore()
	s.snap.Store(&storeSnapshot{
		config:           opts.config,
		workspacePath:    opts.workspacePath,
		resolver:         opts.resolver,
		mcpRevisions:     initialMCPRevisions(opts.config),
		resolverRevision: 1,
		resolverDynamic:  configHasDynamicMCPResolution(opts.config),
		loadedPaths:      opts.loadedPaths,
	})
	return s
}

// LogPath returns the path to the log file.
func (s *ConfigStore) LogPath() string {
	opts := s.loadSnapshot().config.Options
	if opts == nil || opts.DataDirectory == "" {
		return ""
	}
	return filepath.Join(opts.DataDirectory, "logs", "rush.log")
}

// SetCompactMode sets the compact mode setting and persists it.
func (s *ConfigStore) SetCompactMode(scope Scope, enabled bool) error {
	s.updateConfig(func(cfgCopy *Config) {
		optsCopy := cloneOptions(cfgCopy.Options)
		tuiCopy := cloneTUIOptions(optsCopy.TUI)
		tuiCopy.CompactMode = enabled
		optsCopy.TUI = tuiCopy
		cfgCopy.Options = optsCopy
	})
	return s.SetConfigField(scope, "options.tui.compact_mode", enabled)
}

// SetTransparentBackground sets the transparent background setting and persists it.
func (s *ConfigStore) SetTransparentBackground(scope Scope, enabled bool) error {
	s.updateConfig(func(cfgCopy *Config) {
		optsCopy := cloneOptions(cfgCopy.Options)
		tuiCopy := cloneTUIOptions(optsCopy.TUI)
		tuiCopy.Transparent = &enabled
		optsCopy.TUI = tuiCopy
		cfgCopy.Options = optsCopy
	})
	return s.SetConfigField(scope, "options.tui.transparent", enabled)
}

// cloneOptions returns a fresh *Options copy suitable for copy-on-write
// mutation: a nil input yields a fresh zero-value Options (matching the
// historical "if s.config.Options == nil { s.config.Options = &Options{} }"
// lazy-init behaviour), and a non-nil input is shallow-copied so the
// caller can freely reassign its own fields (like TUI) without touching
// the Options struct any other snapshot might still be reading.
func cloneOptions(o *Options) *Options {
	if o == nil {
		return &Options{}
	}
	c := *o
	return &c
}

// cloneTUIOptions mirrors cloneOptions for the nested *TUIOptions pointer.
func cloneTUIOptions(t *TUIOptions) *TUIOptions {
	if t == nil {
		return &TUIOptions{}
	}
	c := *t
	return &c
}

// SetTheme sets the TUI theme and persists it.
func (s *ConfigStore) SetTheme(scope Scope, theme string) error {
	return s.SetThemeWithAuthority(scope, theme, SettingsAuthorityGuarded)
}

// SetThemeWithAuthority is SetTheme with an explicit per-call write
// authority; see SetConfigFieldsWithAuthority for the trusted-UI exception
// contract. Only the password/settings-lock veto is lifted for this single
// write.
func (s *ConfigStore) SetThemeWithAuthority(scope Scope, theme string, authority SettingsWriteAuthority) error {
	s.updateConfig(func(cfgCopy *Config) {
		optsCopy := cloneOptions(cfgCopy.Options)
		tuiCopy := cloneTUIOptions(optsCopy.TUI)
		tuiCopy.Theme = theme
		optsCopy.TUI = tuiCopy
		cfgCopy.Options = optsCopy
	})
	return s.SetConfigFieldWithAuthority(scope, "options.tui.theme", theme, authority)
}

// SetKeepAliveEnabled persists the WebAudio keep-alive preference.
// Persisted as a literal bool (NOT *bool) so the JSON form is
// `"keep_alive_enabled": true|false` — the in-memory Options carries a
// *bool only to distinguish "not set, use default ON" from an explicit
// choice, and SetConfigField writes the underlying primitive.
func (s *ConfigStore) SetKeepAliveEnabled(scope Scope, enabled bool) error {
	s.updateConfig(func(cfgCopy *Config) {
		optsCopy := cloneOptions(cfgCopy.Options)
		v := enabled
		optsCopy.KeepAliveEnabled = &v
		cfgCopy.Options = optsCopy
	})
	return s.SetConfigField(scope, "options.keep_alive_enabled", enabled)
}
