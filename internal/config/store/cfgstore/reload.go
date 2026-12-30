// Package cfgstore: the config store engine (snapshots, reload, disk sync,
// MCP/OAuth write paths, settings staleness). Formed by a pure byte-preserving
// merge of the original 16 leaf files; see docs/plans/2026-11-26-cfgstore-ledger.tsv.

package cfgstore

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"charm.land/catwalk/pkg/catwalk"
	"github.com/PHPCraftdream/rush/internal/config/domains/datadir"
	"github.com/PHPCraftdream/rush/internal/config/io/docread"
	"github.com/PHPCraftdream/rush/internal/config/io/fsx/fileid"
	"github.com/PHPCraftdream/rush/internal/config/io/slotmigrate"
	cfgmodel "github.com/PHPCraftdream/rush/internal/config/model"
	envresolve "github.com/PHPCraftdream/rush/internal/config/model/envresolve"
	cfgmerge "github.com/PHPCraftdream/rush/internal/config/model/merge"
	"github.com/PHPCraftdream/rush/internal/config/providers/catalogsrc"
	"github.com/PHPCraftdream/rush/internal/config/providers/provresolve"
	"github.com/PHPCraftdream/rush/internal/config/store/settings"
	"github.com/PHPCraftdream/rush/internal/kit/sys/env"
)

const reloadMaxAttempts = 4

// ReloadFromDisk re-runs the config load/merge flow and updates the
// in-memory config atomically.
//
// The heavy candidate-build work (disk I/O, JSON parsing, and — the
// expensive part — configureProviders' shell-substitution ResolveValue
// calls for every provider's API key/headers, each bounded by
// resolveTimeout) deliberately runs WITHOUT holding publishMu; see
// reloadFromDiskUnlocked. A single hung "$(...)" in a config value used to
// hold publishMu for the resolver's full timeout, which serialises every
// reader/writer of the store — including unrelated runtime mutators like
// SetSkipPermissionRequests — behind it. Only the final fingerprint check
// and pointer swap take publishMu now; shell subprocess and candidate-build
// work never run under it.
func (s *ConfigStore) ReloadFromDisk(ctx context.Context) error {
	if s.workingDir == "" {
		return fmt.Errorf("cannot reload: working directory not set")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, slotmigrate.KtavMigrationBudget())
		defer cancel()
	}
	return s.reloadFromDiskUnlocked(ctx)
}

// reloadFromDiskUnlocked builds a full candidate storeSnapshot from local
// variables only — no store field is touched until the very end — then
// publishes it under a short publishMu critical section.
//
// Candidate construction and final input verification run without publishMu.
// Publication briefly nests publishMu and diskWriteMu to validate the
// snapshot and disk-write generations:
//
//   - reloadMu serialises the candidate-build phase against other
//     concurrent reload attempts (autoReload's TryLock on reloadMu skips a
//     redundant reload the same way it used to skip on publishMu). This
//     is purely about not wasting work building N candidates in parallel
//     when one would do — it is NOT required for correctness, since the
//     publish step below is itself safe against concurrent publishers.
//   - publishMu guards final generation validation + swap. diskWriteMu is
//     nested only for generation validation, never during filesystem I/O.
//
// A candidate is based on the snapshot loaded before its build. If either
// that snapshot or the disk-write generation changes before publication,
// the candidate is rejected and rebuilt from the current state.
func (s *ConfigStore) reloadFromDiskUnlocked(ctx context.Context) error {
	if err := s.reloadMu.LockContext(ctx); err != nil {
		return err
	}
	return s.runReloadLocked(ctx)
}

// runReloadLocked retries a candidate if any config file changed during its
// build. The pending flag closes the small hand-off window where a disk
// writer finishes after the candidate was published but before reloadMu is
// released.
func (s *ConfigStore) runReloadLocked(ctx context.Context) (reloadErr error) {
	defer func() {
		if reloadErr != nil {
			s.fallbackToGlobalBaseline()
		}
	}()
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, slotmigrate.KtavMigrationBudget())
		defer cancel()
	}
	if err := slotmigrate.KtavMigrateStartupSlots(ctx, s.workingDir); err != nil {
		s.releaseReloadLock()
		return err
	}
	prev := s.loadSnapshot()
	dataDir := ""
	if prev.config != nil && prev.config.Options != nil {
		dataDir = prev.config.Options.DataDirectory
	}
	if dataDir != "" {
		if err := slotmigrate.KtavMigrateWorkspaceIfNeeded(ctx, s.workingDir, dataDir); err != nil {
			s.releaseReloadLock()
			return err
		}
	}
	expectedUncertainty := s.MCPUncertaintyVersions()
	for attempt := 1; attempt <= reloadMaxAttempts; attempt++ {
		err := s.buildAndPublishReload(ctx, expectedUncertainty)
		if err != nil && !errors.Is(err, errReloadDiskChanged) && !errors.Is(err, errStableReadUnstable) {
			s.releaseReloadLock()
			return err
		}
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				s.releaseReloadLock()
				return ctxErr
			}
			if attempt == reloadMaxAttempts {
				s.releaseReloadLock()
				return fmt.Errorf("%w after %d attempts: %w", ErrConfigReloadUnstable, attempt, err)
			}
			continue
		}

		s.reloadPendingMu.Lock()
		if s.reloadPending {
			if attempt == reloadMaxAttempts {
				// Leave the pending bit set. A later stable reload must consume it;
				// clearing it here would lose the writer that exhausted our budget.
				s.reloadMu.Unlock()
				s.reloadPendingMu.Unlock()
				return fmt.Errorf("%w after %d attempts: %w", ErrConfigReloadUnstable, attempt, errReloadDiskChanged)
			}
			s.reloadPending = false
			s.reloadPendingWaiter = false
			s.reloadPendingMu.Unlock()
			continue
		}
		// Keep the pending flag and reloadMu handshake atomic. A writer that
		// arrives after this point will observe an unlocked reloadMu and can
		// run its own queued reload.
		s.reloadMu.Unlock()
		s.reloadPendingMu.Unlock()
		return nil
	}
	panic("unreachable")
}

func (s *ConfigStore) releaseReloadLock() {
	s.reloadPendingMu.Lock()
	if s.reloadPendingWaiter {
		s.reloadPending = false
		s.reloadPendingWaiter = false
	}
	s.reloadMu.Unlock()
	s.reloadPendingMu.Unlock()
}

// fallbackToGlobalBaseline builds and publishes the global standby after a
// failed strict reload: the failed candidate never replaced the published
// config, so the store falls back to the consent-gated global-only
// generation. Building runs shell substitutions, so it happens OUTSIDE
// publishMu; the artefact and generation are re-checked under the lock
// before publishing.
func (s *ConfigStore) fallbackToGlobalBaseline() {
	s.publishMu.Lock()
	cur := s.loadSnapshot()
	if !s.strict || cur.globalBaselineInputs == nil || (cur.globalBaseline != nil && cur.config == cur.globalBaseline) {
		s.publishMu.Unlock()
		return
	}
	live, err := readConsentArtefact(s.workingDir)
	if err == nil && sameArtefact(cur.consent, live) {
		s.publishMu.Unlock()
		return
	}
	generation, inputs := cur.generation, cur.globalBaselineInputs
	s.publishMu.Unlock()

	// Bounded like a reload: a hanging substitution must not keep reloadMu.
	ctx, cancel := context.WithTimeout(context.Background(), slotmigrate.KtavMigrationBudget())
	defer cancel()
	baseline, err := PrepareGlobalBaseline(ctx, inputs)
	if err != nil {
		// Keep the failed generation published: its use-time consent gates
		// (ProviderAdmission, hook admission, expansion admission) already
		// deny every project-derived effect, and the next reload retries.
		slog.Warn("Cannot build the global fallback config; keeping the consent-gated generation", "error", err)
		return
	}

	s.publishMu.Lock()
	defer s.publishMu.Unlock()
	cur = s.loadSnapshot()
	if cur.generation != generation {
		return // a newer publication won; nothing to fall back from
	}
	if live, err := readConsentArtefact(s.workingDir); err == nil && sameArtefact(cur.consent, live) {
		return
	}
	next := cur.clone()
	next.config = baseline
	next.globalBaseline = baseline
	next.projectDocs = nil
	next.unsignedSections = maps.Clone(cur.unsignedSections)
	maps.DeleteFunc(next.unsignedSections, func(path string, _ map[string]any) bool {
		return !s.globalConfigFile(path)
	})
	next.mcpOff = nil
	next.mcpInputs = nil
	next.mcpRevisions = mcpRevisionDiff(cur.mcpRevisions, cur.config, next.config, cur.mcpInputs, next.mcpInputs)
	next.resolverRevision++
	next.resolverDynamic = configHasDynamicMCPResolution(next.config)
	s.publishLocked(next)
}

// buildAndPublishReload is reloadFromDiskUnlocked's body, factored out so
// autoReload can call it directly after its own TryLock(reloadMu) without
// double-locking reloadMu (sync.Mutex is not reentrant).
func (s *ConfigStore) buildAndPublishReload(ctx context.Context, expectedUncertainty map[string]uint64) error {
	// prev is read WITHOUT publishMu: it is only used to seed the candidate
	// and for the rebase-on-publish below. A published storeSnapshot is
	// immutable, so this is never a torn view.
	prev := s.loadSnapshot()

	var dataDir string
	if prev.config != nil && prev.config.Options != nil {
		dataDir = prev.config.Options.DataDirectory
	}
	// Consent capture (strict stores only) runs before assembly so a broken
	// or changed consent record fails the reload before any candidate work.
	// The artefact is carried on the candidate and re-verified under its own
	// file lock around the actual publish below; there is no generic retry
	// of consent drift — the operator must re-consent.
	var consent *consentArtefact
	var hold *substitutionHold
	if s.strict {
		artefact, err := readConsentArtefact(s.workingDir)
		if err != nil {
			return fmt.Errorf("read the project consent record: %w: %w", err, ErrConsentEpochChanged)
		}
		consent = artefact
		hold, err = s.newConsentReloadHold(prev, artefact)
		if err != nil {
			return err
		}
	} else {
		hold = s.newReloadHold(prev)
	}
	// strict mirrors the store: a strict (consent-gated) store's reload
	// screen gates candidate expansions and pins ProviderAdmission on the
	// published cfg, exactly like the Load path; a non-strict screen never
	// gates (AdmissionCheck/ProviderAdmission return nil).
	screen := &ConsentScreen{hold: hold, artefact: consent, strict: s.strict}
	var baselineInputs *globalBaselineInputs
	assembled, err := AssembleCandidate(CandidateSpec{
		WorkingDir:     s.workingDir,
		GlobalDataPath: s.globalDataPath,
		Debug:          s.debug,
		Screen:         screen,
		// Selected once by Load.
		DataDirectory: func(string) (string, error) { return dataDir, nil },
		AfterWorkspace: func(c *Candidate) error {
			if hook := s.reloadAfterDiskRead; hook != nil {
				hook()
			}
			// On a models-integrity mismatch (operator decision D4) the
			// candidate keeps the previous role models.
			if reloadModelsIntegrityMismatch(s, c.Documents) {
				c.Config.Models = prevModelsSelections(prev)
			}
			// Refused whole, before any provider value is expanded by the shell.
			if reloadSectionsMismatch(s, c.Documents) {
				return cfgmodel.ErrProvidersEditedDirectly
			}
			return nil
		},
		AfterExternal: func() {
			if hook := s.reloadAfterExternalRead; hook != nil {
				hook()
			}
		},
	})
	if err != nil {
		return err
	}
	cfg, providers, fingerprints := assembled.Config, assembled.KnownProviders, assembled.Fingerprints
	configPaths, externalPaths := assembled.ConfigPaths, assembled.ExternalPaths
	configDocuments, externalDocuments := assembled.Documents, assembled.External
	loadedPaths, workspacePath := assembled.LoadedPaths, assembled.WorkspacePath
	carried, err := s.keepLockedPolicy(cfg, prev.config, !s.strict || sameArtefact(prev.consent, consent))
	if err != nil {
		return err
	}
	assembled.CarriedProjectNetwork = carried
	mcpOff := s.holdEnables(cfg, prev, slices.Concat(configDocuments, externalDocuments))

	// env/resolvers are built fresh from the real process environment on
	// every reload. The candidate resolver carries ctx so cancellation can
	// abort an in-flight shell substitution, while the resolver published
	// below must remain usable after this reload returns.
	baseEnv := env.New()
	// The candidate resolver carries the consent admission check: every
	// project-derived expansion re-admits against the captured artefact,
	// including after a RUSH_ overlay rebase (the option survives rebasing).
	candidateResolverOpts := []ShellResolverOption{WithContext(ctx), ConsentResolverOption(screen, projectScopedProviders(assembled), projectScopedFields(assembled))}
	if s.reloadResolverExpander != nil {
		candidateResolverOpts = append(candidateResolverOpts, WithExpander(s.reloadResolverExpander))
	}
	candidateResolver := NewShellVariableResolver(baseEnv, candidateResolverOpts...)
	runtimeResolver := NewShellVariableResolver(baseEnv)

	// Capture the standby inputs for the lazy global fallback only while the
	// consent epoch is unchanged: on a revoke the previous generation's
	// locked sections were admitted under consent that no longer holds.
	if s.strict {
		var previousLocked *Config
		if prev.globalBaseline != nil && s.settings != nil && s.settings.AnyLockExists() {
			previousLocked = prev.globalBaseline
		}
		baselineInputs = s.captureGlobalBaselineInputs(assembled.ScreenedDocuments, assembled.External, assembled.KnownProviders, baseEnv, previousLocked)
	}

	// The expensive step (shell substitutions, discovery) runs under
	// reloadMu but NOT publishMu. A candidate that would silently drop a
	// live custom provider is refused here; the initial Load only skips it.
	if err := ConfigureCandidate(ctx, assembled, baseEnv, candidateResolver, s.removeConfigFieldBestEffort, s.cliModels, s.discoveryProviders, screen, func() error {
		return rejectLiveProviderEndpointDrops(prev.config, cfg, providers)
	}); err != nil {
		return err
	}
	// Every fallible step has succeeded. Build the candidate snapshot from
	// what this build started with (prev) — see the rebase step below for
	// why this is safe even if a concurrent writer published a newer
	// generation while the above ran unlocked.
	candidate := &storeSnapshot{
		config:               cfg,
		resolver:             runtimeResolver,
		resolverFingerprint:  resolverInputFingerprint(baseEnv.Env()),
		resolverDynamic:      configHasDynamicMCPResolution(cfg),
		mcpInputs:            mcpInputFingerprints(configDocuments, externalDocuments),
		knownProviders:       providers,
		loadedPaths:          loadedPaths,
		workspacePath:        workspacePath,
		overrides:            prev.overrides,
		projectDocs:          hold.next,
		unsignedSections:     hold.sections,
		mcpOff:               mcpOff,
		consent:              consent,
		globalBaselineInputs: baselineInputs,
	}
	stalenessPaths := docread.ConfigAndMCPStalenessPaths(docread.LookupConfigCandidates(s.workingDir), s.workingDir)
	stalenessPaths = append(stalenessPaths, workspacePath, s.globalDataPath)
	candidate.trackedConfigPaths, candidate.snapshots = docread.ReloadStalenessState(stalenessPaths, fingerprints)

	s.diskWriteMu.Lock()
	diskWriteGeneration := s.diskWriteGeneration
	s.diskWriteMu.Unlock()

	if hook := s.reloadBeforeFinalInputCheck; hook != nil {
		hook()
	}
	if candidateInputsChanged(s.workingDir, configPaths, externalPaths, fingerprints) {
		return errReloadDiskChanged
	}
	if hook := s.reloadBeforePublish; hook != nil {
		hook()
	}

	if publishErr := func() error {
		s.publishMu.Lock()
		defer s.publishMu.Unlock()
		s.diskWriteMu.Lock()
		defer s.diskWriteMu.Unlock()

		cur := s.loadSnapshot()
		if s.diskWriteGeneration != diskWriteGeneration || cur.generation != prev.generation {
			return errReloadDiskChanged
		}
		candidate.mcpRevisions = mcpRevisionDiff(cur.mcpRevisions, cur.config, candidate.config, cur.mcpInputs, candidate.mcpInputs)
		// Command substitutions can change without environment changes.
		if candidate.resolverFingerprint != cur.resolverFingerprint || candidate.resolverDynamic || cur.resolverDynamic {
			candidate.resolverRevision = cur.resolverRevision + 1
		} else {
			candidate.resolverRevision = cur.resolverRevision
		}
		s.overlayPendingOAuthLocked(candidate)
		// publishLocked stays the only mutated step inside the consent gate:
		// the artefact's bounded record lock is held through it and the epoch
		// is re-checked first, so a consent change between capture and now
		// refuses the swap with ErrConsentEpochChanged. Calculations above
		// stay outside the gate.
		return candidate.consent.publish(ctx, func() error {
			s.publishLocked(candidate)
			return nil
		})
	}(); publishErr != nil {
		return publishErr
	}
	s.mcpStore().ClearUncertainty(expectedUncertainty)

	return nil
}

// prevModelsSelections snapshots the previous snapshot's raw role-model
// selections for the integrity-mismatch carry-forward.
func prevModelsSelections(prev *storeSnapshot) map[SelectedModelType]SelectedModel {
	if prev == nil || prev.config == nil {
		return nil
	}
	return maps.Clone(prev.config.Models)
}

// reloadModelsIntegrityMismatch re-verifies the models-integrity rule on
// the candidate's stable bytes for the global-data and workspace paths.
// A warning is logged once per distinct offending fingerprint.
func reloadModelsIntegrityMismatch(s *ConfigStore, docs []stableConfigDocument) bool {
	lockExists := s.settings.AnyLockExists()
	mismatch := false
	for _, doc := range settingsDocumentsOf(s, docs) {
		if modelsIntegrityOf(doc.Data, lockExists) != nil {
			mismatch = true
			warnModelsIntegrityFingerprintOnce(doc.Path, doc.Fingerprint.Digest)
		}
	}
	return mismatch
}

// reloadSectionsMismatch reports a locked settings document whose providers
// or mcp blocks no longer match their signature. A missing signature refuses
// only under a confirmed lock: an unreadable file is not one.
func reloadSectionsMismatch(s *ConfigStore, docs []stableConfigDocument) bool {
	if !s.settings.AnyLockExists() {
		return false
	}
	acceptUnsigned := !s.settings.LockConfirmed()
	return slices.ContainsFunc(settingsDocumentsOf(s, docs), func(doc stableConfigDocument) bool {
		return cfgmodel.SectionsIntegrityOf(doc.Data, acceptUnsigned) != nil
	})
}

// settingsDocumentsOf picks the present global-data and workspace documents.
func settingsDocumentsOf(s *ConfigStore, docs []stableConfigDocument) []stableConfigDocument {
	var found []stableConfigDocument
	for _, path := range []string{s.globalDataPath, s.loadSnapshot().workspacePath} {
		if path == "" {
			continue
		}
		canonical := docread.NormalizeReloadPath(path)
		for i := range docs {
			if docread.NormalizeReloadPath(docs[i].Path) == canonical || docread.MatchesLogicalSlot(docs[i].Path, canonical) {
				if docs[i].Present {
					found = append(found, docs[i])
				}
				break
			}
		}
	}
	return found
}

var (
	modelsIntegrityWarnMu sync.Mutex
	modelsIntegrityWarned = map[[sha256.Size]byte]struct{}{}
)

// warnModelsIntegrityFingerprintOnce logs the unsigned-models warning at
// most once per distinct file fingerprint.
func warnModelsIntegrityFingerprintOnce(path string, digest [sha256.Size]byte) {
	modelsIntegrityWarnMu.Lock()
	defer modelsIntegrityWarnMu.Unlock()
	if _, done := modelsIntegrityWarned[digest]; done {
		return
	}
	modelsIntegrityWarned[digest] = struct{}{}
	slog.Warn("Model settings were changed outside rush; keeping the previous role models", "path", path)
}

func mcpConfig(cfg *Config, name string) (MCPConfig, bool) {
	if cfg == nil {
		return MCPConfig{}, false
	}
	value, ok := cfg.MCP[name]
	return value, ok
}

func (s *ConfigStore) autoReload(ctx context.Context) error {
	if s.workingDir == "" {
		return nil // Expected skip: working directory not set.
	}
	// Skip if a reload is already in progress. This covers both concurrent
	// auto-reloads after parallel writes and the re-entrant call that
	// configureProviders could in principle trigger mid-build. reloadMu
	// (not publishMu) is the guard now: the candidate-build phase this
	// dedups against no longer holds publishMu at all, so TryLock on
	// publishMu would no longer detect "a reload is already in progress"
	// for most of that phase.
	//
	// Note: a write that completes after the in-progress reload has already
	// read the config file won't be reflected in memory until the next
	// reload. That's acceptable — writes are rare and the next user action
	// or file-watch tick picks it up. Callers needing guaranteed freshness
	// after a write should call ReloadFromDisk explicitly.
	if !s.reloadMu.TryLock() {
		return nil
	}
	return s.runReloadLocked(ctx)
}

// autoReloadAfterWrite queues one reload when a disk writer overlaps an
// existing reload. Unlike autoReload, this path must not allow a write to be
// stranded behind reloadMu after the current candidate has been published.
func (s *ConfigStore) autoReloadAfterWrite(ctx context.Context) error {
	if s.workingDir == "" {
		return nil
	}
	if s.initializing.Load() {
		return nil
	}
	if s.reloadMu.TryLock() {
		return s.runReloadLocked(ctx)
	}

	s.reloadPendingMu.Lock()
	s.reloadPending = true
	s.reloadPendingWaiter = true
	s.reloadPendingMu.Unlock()
	if hook := s.reloadAfterWriteQueued; hook != nil {
		hook()
	}
	// Take ownership of a successor instead of returning while the pending bit
	// is merely a promise. This is the writer handoff: if the active reload
	// fails before it reaches its pending check, this writer still performs the
	// queued reload and receives its error.
	for {
		if s.reloadMu.TryLock() {
			s.reloadPendingMu.Lock()
			s.reloadPending = false
			s.reloadPendingMu.Unlock()
			return s.runReloadLocked(ctx)
		}
		select {
		case <-ctx.Done():
			// The active reload may have released between the failed TryLock
			// above and cancellation. Clear our handoff marker if we can take
			// ownership; otherwise releaseReloadLock will clear it on behalf
			// of this canceled waiter.
			if s.reloadMu.TryLock() {
				s.reloadPendingMu.Lock()
				s.reloadPending = false
				s.reloadPendingWaiter = false
				s.reloadPendingMu.Unlock()
				s.reloadMu.Unlock()
			}
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// StalenessResult contains the result of a staleness check.
type StalenessResult struct {
	Dirty   bool
	Changed []string
	Missing []string
	Errors  map[string]error
}

// ConfigStaleness checks whether any tracked config files have changed on disk
// since the last snapshot.
func (s *ConfigStore) ConfigStaleness() StalenessResult {
	var result StalenessResult
	result.Errors = make(map[string]error)

	sn := s.loadSnapshot()

	for _, path := range sn.trackedConfigPaths {
		snapshot, hadSnapshot := sn.snapshots[path]

		// Same accessor the snapshot builder uses: when the captured set
		// has no entry for this tracked path (unselected slot sibling),
		// both take a real on-disk fingerprint, so builder and check agree.
		fingerprint, err := docread.TrackedSlotFingerprint(path, nil)
		if err != nil {
			result.Errors[path] = err
			result.Dirty = true
		}
		exists := fingerprint.Exists

		if !exists {
			if hadSnapshot && snapshot.Exists {
				result.Missing = append(result.Missing, path)
				result.Dirty = true
			} else if hadSnapshot && snapshot.Fingerprint() != (docread.Fingerprint{}) && snapshot.Fingerprint() != fingerprint {
				result.Changed = append(result.Changed, path)
				result.Dirty = true
			}
			continue
		}

		if !hadSnapshot || !snapshot.Exists {
			result.Changed = append(result.Changed, path)
			result.Dirty = true
			continue
		}

		if snapshot.Fingerprint() != (docread.Fingerprint{}) && snapshot.Fingerprint() != fingerprint {
			result.Changed = append(result.Changed, path)
			result.Dirty = true
			continue
		}
		// Keep compatibility with snapshots created by older callers that only
		// populated the public metadata fields.
		if snapshot.Size != fingerprint.Size || snapshot.ModTime != fingerprint.ModTime ||
			snapshot.ContentHash != ([32]byte{}) && snapshot.ContentHash != fingerprint.Digest {
			result.Changed = append(result.Changed, path)
			result.Dirty = true
		}
	}

	slices.Sort(result.Changed)
	slices.Sort(result.Missing)

	return result
}

// RefreshStalenessSnapshot captures fresh snapshots of all tracked config
// files and publishes them as part of a new store generation. It only
// touches the snapshots/trackedConfigPaths pair — config, resolver,
// knownProviders etc. are carried over unchanged from whatever generation
// is current at the time of the swap.
func (s *ConfigStore) RefreshStalenessSnapshot() error {
	s.publishMu.Lock()
	defer s.publishMu.Unlock()
	s.refreshStalenessSnapshotLocked()
	return nil
}

// refreshStalenessSnapshotLocked is the lock-free body of
// RefreshStalenessSnapshot. The caller MUST hold publishMu.
func (s *ConfigStore) refreshStalenessSnapshotLocked() {
	cur := s.loadSnapshot()
	next := cur.clone()
	if next.snapshots == nil {
		next.snapshots = make(map[string]docread.FileSnapshot)
	} else {
		next.snapshots = maps.Clone(next.snapshots)
	}

	for _, path := range next.trackedConfigPaths {
		fingerprint, _ := docread.ReadReloadFingerprint(path)
		snapshot := docread.NewFileSnapshot(path, fingerprint)

		next.snapshots[path] = snapshot
	}

	s.publishLocked(next)
}

// CaptureStalenessSnapshot recomputes the set of tracked config paths (the
// paths passed in, plus the store's own workspace/global paths) and
// refreshes their on-disk snapshots, publishing both as part of a single
// new generation.
func (s *ConfigStore) CaptureStalenessSnapshot(paths []string) {
	s.publishMu.Lock()
	defer s.publishMu.Unlock()
	s.captureStalenessSnapshotLocked(paths)
}

// captureStalenessSnapshotLocked does the work of CaptureStalenessSnapshot
// without taking publishMu. The caller MUST hold publishMu.
func (s *ConfigStore) captureStalenessSnapshotLocked(paths []string) {
	seen := make(map[string]struct{})
	for _, p := range paths {
		if p == "" {
			continue
		}
		abs := docread.NormalizeDiscoveryPath(p)
		seen[abs] = struct{}{}
	}

	cur := s.loadSnapshot()
	workspacePath := cur.workspacePath
	if workspacePath != "" {
		seen[docread.NormalizeDiscoveryPath(workspacePath)] = struct{}{}
	}
	if s.globalDataPath != "" {
		seen[docread.NormalizeDiscoveryPath(s.globalDataPath)] = struct{}{}
	}

	tracked := make([]string, 0, len(seen))
	for p := range seen {
		tracked = append(tracked, p)
	}
	tracked = docread.ExpandConfigSlotSiblings(tracked)
	slices.Sort(tracked)

	next := cur.clone()
	next.trackedConfigPaths = tracked
	s.publishLocked(next)

	s.refreshStalenessSnapshotLocked()
}

// captureStalenessSnapshot is the lock-acquiring entry point for callers
// that do NOT already hold publishMu (primarily white-box tests). Production
// code paths that already hold publishMu (Load, reloadFromDiskLocked) call
// captureStalenessSnapshotLocked directly to avoid a re-entrant deadlock.
func (s *ConfigStore) captureStalenessSnapshot(paths []string) {
	s.publishMu.Lock()
	defer s.publishMu.Unlock()
	s.captureStalenessSnapshotLocked(paths)
}

// errReloadProviderEndpointDropped is wrapped (fmt.Errorf %w) by the
// error ReloadFromDisk returns when a candidate would drop a live custom
// provider for endpoint reasons; callers surface it unchanged.
var errReloadProviderEndpointDropped = errors.New("live custom provider would be dropped because base_url is missing or empty")

// liveCustomProviderIDs returns the enabled custom (non-known) provider
// ids present in cfg, using the same predicate as configureProviders'
// knownProviderNames set. These are the providers a live snapshot relies
// on; dropping one in a candidate must not pass silently.
func liveCustomProviderIDs(cfg *Config, knownProviders []catwalk.Provider) map[string]struct{} {
	live := make(map[string]struct{})
	if cfg == nil || cfg.Providers == nil {
		return live
	}
	known := make(map[string]bool, len(knownProviders))
	for _, p := range knownProviders {
		known[string(p.ID)] = true
	}
	for id, pc := range cfg.Providers.Seq2() {
		if known[id] || pc.Disable {
			continue
		}
		live[id] = struct{}{}
	}
	return live
}

// rejectLiveProviderEndpointDrops returns an error when any provider
// dropped for endpoint reasons during the candidate's configureProviders
// run was a live custom provider in prev (the snapshot being replaced).
// A provider that was never live — absent from prev, or present but
// disabled — is not a regression and still reloads with a warning.
func rejectLiveProviderEndpointDrops(prev *Config, candidate *Config, knownProviders []catwalk.Provider) error {
	if candidate == nil || len(candidate.EndpointDroppedProviders()) == 0 {
		return nil
	}
	live := liveCustomProviderIDs(prev, knownProviders)
	var dropped []string
	for id := range candidate.EndpointDroppedProviders() {
		if _, ok := live[id]; ok {
			dropped = append(dropped, id)
		}
	}
	if len(dropped) == 0 {
		return nil
	}
	slices.Sort(dropped)
	return fmt.Errorf("%w: %s", errReloadProviderEndpointDropped, strings.Join(dropped, ", "))
}

// Types re-exported from cfgmodel / envresolve / datadir / settings / docread.
type (
	Config                 = cfgmodel.Config
	CustomRole             = cfgmodel.CustomRole
	DataDirSource          = datadir.DataDirSource
	Expander               = envresolve.Expander
	MCPConfig              = cfgmodel.MCPConfig
	MCPOrigin              = cfgmodel.MCPOrigin
	MCPs                   = cfgmodel.MCPs
	Options                = cfgmodel.Options
	ProviderConfig         = cfgmodel.ProviderConfig
	Scope                  = cfgmodel.Scope
	SettingsWriteAuthority = cfgmodel.SettingsWriteAuthority
	SelectedModel          = cfgmodel.SelectedModel
	SelectedModelType      = cfgmodel.SelectedModelType
	ShellResolverOption    = envresolve.ShellResolverOption
	TUIOptions             = cfgmodel.TUIOptions
	VariableResolver       = envresolve.VariableResolver

	LockState     = settings.LockState
	SettingsEvent = settings.SettingsEvent

	reloadFileFingerprint = docread.Fingerprint
	fileSnapshot          = docread.FileSnapshot
	stableConfigDocument  = docread.StableConfigDocument
	stableConfigAlias     = docread.StableConfigAlias
)

// Constants re-exported.
const (
	ScopeWorkspace             = cfgmodel.ScopeWorkspace
	SelectedModelTypeSmart     = cfgmodel.SelectedModelTypeSmart
	SelectedModelTypeFast      = cfgmodel.SelectedModelTypeFast
	SelectedModelTypeWorker    = cfgmodel.SelectedModelTypeWorker
	SelectedModelTypeReviewer  = cfgmodel.SelectedModelTypeReviewer
	SettingsAuthorityGuarded   = cfgmodel.SettingsAuthorityGuarded
	SettingsAuthorityTrustedUI = cfgmodel.SettingsAuthorityTrustedUI

	DataDirSourceDefault = datadir.DataDirSourceDefault
	DataDirSourceShared  = datadir.DataDirSourceShared

	MCPOriginExternal  = cfgmodel.MCPOriginExternal
	MCPOriginGlobal    = cfgmodel.MCPOriginGlobal
	MCPOriginProject   = cfgmodel.MCPOriginProject
	MCPOriginSystem    = cfgmodel.MCPOriginSystem
	MCPOriginWorkspace = cfgmodel.MCPOriginWorkspace
)

// Sentinel errors (vars preserve single error identity).
var (
	ErrNoWorkspaceConfig    = cfgmodel.ErrNoWorkspaceConfig
	ErrSettingsLocked       = settings.ErrSettingsLocked
	ErrWrongPassword        = settings.ErrWrongPassword
	ErrConfigReloadUnstable = docread.ErrConfigReloadUnstable
	errStableReadUnstable   = fileid.ErrStableReadUnstable()
	// root io_forwarders.go:24 pattern.
	errConfigCommitVerification = fileid.ErrConfigCommitVerification()
)

// Function values forwarded to the owning packages.
var (
	isDevBuild               = datadir.IsDevBuild
	SystemConfig             = datadir.SystemConfig
	homeConfigOwner          = fileid.HomeConfigOwner
	IdentityResolver         = envresolve.IdentityResolver
	NewShellVariableResolver = envresolve.NewShellVariableResolver
	WithContext              = envresolve.WithContext
	WithExpander             = envresolve.WithExpander
	ConfigureSelectedModels  = provresolve.ConfigureSelectedModels
	Providers                = catalogsrc.Providers

	applyModelsIntegrity            = cfgmodel.ApplyModelsIntegrity
	touchesModelsKey                = cfgmodel.TouchesModelsKey
	modelsIntegrityOf               = cfgmodel.ModelsIntegrityOf
	ValidateCustomRoleName          = cfgmodel.ValidateCustomRoleName
	configHasDynamicMCPResolution   = cfgmodel.ConfigHasDynamicMCPResolution
	validateResponsesTransportWrite = cfgmodel.ValidateResponsesTransportWrite

	stripCustomRoleOverlays     = cfgmerge.StripCustomRoleOverlays
	validateCustomRoleWrite     = cfgmerge.ValidateCustomRoleWrite
	validateMCPDisabledOverlays = cfgmerge.ValidateMCPDisabledOverlays
	loadFromBytes               = cfgmerge.LoadFromBytes
)
