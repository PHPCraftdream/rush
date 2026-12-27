// REVERT-CHECKS (orchestrator runs the mutants); one line per test.
// TestConsentWatcherRevokeEdgeFiresOnceGrantDoesNot -> remove the grant-growth check (the grant fires) or the same-artefact check (the edge repeats).
// TestConsentWatcherAdvisoryOnReadFailure -> return true instead of false after the read error log.
// TestConsentWatcherFiresAfterSuccessfulReload -> read w.store.loadSnapshot().consent instead of w.baseline.
// TestConsentReconciliationRetriesPinnedDenial -> return after check(ctx) in the loop (the unchanged second tick cannot retry).
// TestConsentWatcherStopJoinsAndNilGuards -> delete <-w.done in Stop (Stop returns while the action is blocked).

// The watcher tests are in-package on purpose: they drive poll directly and
// read the watcher's done channel, both unexported. The cfgstore_test
// fixture helpers (newConsentProject, consentRecordPath) live in the
// external test package and cannot be reached from here without an import
// cycle through the config facade, so this file keeps a leaf-local fixture
// that routes the ledger through the production writers instead.
package cfgstore

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// watcherProject is the leaf-local consent fixture for the watcher tests:
// an isolated global data dir, a ledger maintained through the production
// approve/revoke writers, and a strict store whose published snapshot
// carries the captured artefact (storeSnapshot.consent) exactly the way
// publishInitialSnapshot publishes it for Load.
type watcherProject struct {
	root, dataDir string
	keys          []string
	store         *ConfigStore
	baseline      *consentArtefact
}

// newWatcherProject approves keys through the production approve path and
// captures the baseline artefact with readConsentArtefact, the same capture
// NewConsentScreen performs at Load.
func newWatcherProject(t *testing.T, keys ...string) watcherProject {
	t.Helper()
	base := t.TempDir()
	dataGlobal := filepath.Join(base, "global-data")
	configGlobal := filepath.Join(base, "global-config")
	t.Setenv("RUSH_GLOBAL_CONFIG", configGlobal)
	t.Setenv("XDG_CONFIG_HOME", configGlobal)
	t.Setenv("RUSH_GLOBAL_DATA", dataGlobal)
	t.Setenv("XDG_DATA_HOME", dataGlobal)
	t.Setenv("HOME", base)
	t.Setenv("USERPROFILE", base)
	p := watcherProject{
		root:    filepath.Join(base, "project"),
		dataDir: filepath.Join(base, "project", ".rush"),
		keys:    keys,
	}
	require.NoError(t, os.MkdirAll(p.root, 0o700))
	require.NoError(t, approveCommands(p.root, p.dataDir, keys))
	artefact, err := readConsentArtefact(p.root)
	require.NoError(t, err)
	require.NotEmpty(t, artefact.grants, "the fixture grant must reach the ledger")
	p.baseline = artefact
	p.store = &ConfigStore{workingDir: p.root, strict: true}
	p.store.snap.Store(&storeSnapshot{config: &Config{}, consent: artefact, generation: 1})
	return p
}

// rewriteLedgerDroppingLastGrant rewrites the ledger file the way a manual
// edit would: it keeps every epoch and drops this project's newest grant,
// so the epoch is unchanged while the grants no longer match the captured
// artefact (admit would deny the difference).
func (p watcherProject) rewriteLedgerDroppingLastGrant(t *testing.T) {
	t.Helper()
	key := consentProject(p.root)
	live, err := readConsentArtefactAt(consentFile(), key)
	require.NoError(t, err)
	require.Len(t, live.grants, 2, "fixture state: the grant step grew the set to two")
	doc := map[string]any{
		"projects": map[string]any{key: []string{commandHash(p.keys[0])}},
		"epochs":   map[string]any{key: live.epoch},
	}
	data, err := json.Marshal(doc)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(consentFile(), data, 0o600))
}

// A revoke another process commits through the production writer fires the
// watcher's action exactly once and the edge latches on the observed state;
// a grant that strictly grows the set revokes nothing; a manual
// epoch-preserving ledger edit that shrinks the grants is revoke-shaped and
// fires again.
func TestConsentWatcherRevokeEdgeFiresOnceGrantDoesNot(t *testing.T) {
	p := newWatcherProject(t, "echo first")
	ctx := t.Context()
	calls := 0
	w := &ConsentWatcher{store: p.store, baseline: p.baseline, onRevoke: func() { calls++ }}

	require.False(t, w.poll(ctx), "an unchanged record stays silent")

	// Another process revokes through the production writer.
	removed, err := RevokeProjectCommands(p.root, p.dataDir)
	require.NoError(t, err)
	require.Equal(t, 1, removed)

	require.True(t, w.poll(ctx), "a revoke-shaped change fires once")
	require.Equal(t, 1, calls)
	require.False(t, w.poll(ctx), "the fired edge stays latched")
	require.Equal(t, 1, calls)

	// Grant again through the production approve path, strictly growing
	// the set: a grant revokes nothing.
	require.NoError(t, approveCommands(p.root, p.dataDir, []string{"echo first", "echo second"}))
	require.False(t, w.poll(ctx), "a well-formed grant must not fire")
	require.Equal(t, 1, calls)

	p.rewriteLedgerDroppingLastGrant(t)
	require.True(t, w.poll(ctx), "an epoch-preserving manual edit is revoke-shaped")
	require.Equal(t, 2, calls)
	require.False(t, w.poll(ctx), "the manual-edit edge stays latched")
	require.Equal(t, 2, calls)

	// The next observed grant changes the edge baseline. Revoke and re-grant
	// between polls: the result still grows startup grants but has lost later ones.
	require.NoError(t, approveCommands(p.root, p.dataDir, []string{"echo second", "echo third"}))
	require.False(t, w.poll(ctx))
	removed, err = RevokeProjectCommands(p.root, p.dataDir)
	require.NoError(t, err)
	require.Equal(t, 3, removed)
	require.NoError(t, approveCommands(p.root, p.dataDir, []string{"echo first", "echo replacement"}))
	require.True(t, w.poll(ctx), "a strict startup superset can still revoke later grants")
	require.Equal(t, 3, calls)
}

// A ledger the watcher cannot read is advisory: the poll stays silent and
// never fires the action; admission at use time remains the guarantee.
func TestConsentWatcherAdvisoryOnReadFailure(t *testing.T) {
	p := newWatcherProject(t, "echo first")
	calls := 0
	w := &ConsentWatcher{store: p.store, baseline: p.baseline, onRevoke: func() { calls++ }}

	// Corrupt the ledger file directly: readConsentRecord then fails
	// json.Unmarshal.
	require.NoError(t, os.WriteFile(consentFile(), []byte("{damaged"), 0o600))
	require.False(t, w.poll(t.Context()), "a read failure is skipped, never a revoke")
	require.Zero(t, calls)
}

// A successful reload drops the revoked hook from config, but does not
// re-admit work that was already running under the prior consent artefact.
func TestConsentWatcherFiresAfterSuccessfulReload(t *testing.T) {
	dir, configPath, globalPath := configSyncIsolate(t)
	t.Cleanup(SetProjectConsentRequired(true))
	require.NoError(t, os.WriteFile(configPath, []byte(
		`{"hooks":{"PreToolUse":[{"command":"echo first"}]}}`), 0o600))
	dataDir := filepath.Join(dir, "data")
	require.NoError(t, os.MkdirAll(dataDir, 0o755))
	require.NoError(t, approveCommands(dir, "", []string{substitutionKey([]string{"hooks", "PreToolUse", "[]", "command"}, "echo first")}))
	seed, err := readConsentArtefact(dir)
	require.NoError(t, err)

	s := &ConfigStore{
		workingDir:     dir,
		globalDataPath: globalPath,
		strict:         true,
		substAllowed:   map[string]struct{}{},
	}
	s.settings = s.settingsStore()
	s.snap.Store(&storeSnapshot{
		config:     &Config{Options: &Options{DataDirectory: dataDir}},
		consent:    seed,
		generation: 1,
	})

	ctx := t.Context()
	calls := 0
	w := &ConsentWatcher{store: s, baseline: seed, onRevoke: func() { calls++ }}
	require.False(t, w.poll(ctx), "an unchanged record stays silent")
	removed, err := RevokeProjectCommands(dir, "")
	require.NoError(t, err)
	require.Equal(t, 1, removed)

	require.NoError(t, s.ReloadFromDisk(ctx))
	sn := s.loadSnapshot()
	require.Equal(t, uint64(2), sn.generation)
	live, err := readConsentArtefact(dir)
	require.NoError(t, err)
	require.Empty(t, live.grants)
	require.True(t, sameArtefact(sn.consent, live), "reload published the post-revoke artefact")

	// MUTATION ORACLE: following the latest published snapshot as the baseline
	// (reading loadSnapshot().consent per poll, the round-1 design) makes this
	// test's post-reload poll silent and the fire-count assertion fails.
	require.True(t, w.poll(ctx), "reload must not hide the revoke from admitted work")
	require.Equal(t, 1, calls)
	require.False(t, w.poll(ctx), "the fired edge stays latched")
	require.Equal(t, 1, calls)
}

// A skipped grant/revoke/re-grant can leave a strict superset of startup
// grants while dropping a grant from the artefact that actually admitted
// the live effect. Reconciliation must check that pin on every tick, even
// after an unsuccessful retirement and with no further ledger changes.
func TestConsentReconciliationRetriesPinnedDenial(t *testing.T) {
	p := newWatcherProject(t, "echo first")
	require.NoError(t, approveCommands(p.root, p.dataDir, []string{"echo dropped"}))
	pin, err := readConsentArtefact(p.root)
	require.NoError(t, err)
	removed, err := RevokeProjectCommands(p.root, p.dataDir)
	require.NoError(t, err)
	require.Equal(t, 2, removed)
	require.NoError(t, approveCommands(p.root, p.dataDir, []string{"echo first", "echo replacement"}))
	live, err := readConsentArtefact(p.root)
	require.NoError(t, err)
	require.True(t, consentGrantGrew(p.baseline, live), "startup edge would miss the revoke")

	ticks := make(chan time.Time, 1)
	checks := make(chan error, 2)
	w := (&ConsentWatcher{}).startLoop(ticks, func() {}, func(ctx context.Context) {
		checks <- pin.AuthorizeMCPLaunch(ctx)
	})
	t.Cleanup(w.Stop)
	for range 2 {
		ticks <- time.Time{}
		select {
		case err := <-checks:
			require.ErrorIs(t, err, ErrConsentEpochChanged)
		case <-time.After(5 * time.Second):
			t.Fatal("worker did not retry the pinned check")
		}
	}
}

func TestConsentWatcherStopJoinsAndNilGuards(t *testing.T) {
	ticks := make(chan time.Time, 1)
	started := make(chan struct{})
	canceled := make(chan struct{})
	release := make(chan struct{})
	w := (&ConsentWatcher{}).startLoop(ticks, func() {}, func(ctx context.Context) {
		close(started)
		<-ctx.Done()
		close(canceled)
		<-release
	})
	t.Cleanup(w.Stop)
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	ticks <- time.Time{}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("reconciliation did not start")
	}

	stopReturned := make(chan struct{})
	go func() {
		w.Stop()
		close(stopReturned)
	}()
	select {
	case <-canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not cancel the reconciliation context")
	}
	select {
	case <-stopReturned:
		t.Fatal("Stop returned while the revoke action was still running")
	case <-time.After(150 * time.Millisecond):
	}
	close(release)
	select {
	case <-stopReturned:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not return after the action was released")
	}
	select {
	case <-w.done:
	default:
		t.Fatal("Stop must wait for the poll goroutine: done is not closed")
	}
	w.Stop()

	ungated := NewTestStore(&Config{})
	require.Nil(t, StartConsentWatcher(nil, ConsentWatchInterval, nil))
	require.Nil(t, StartConsentWatcher(ungated, ConsentWatchInterval, nil))
	require.Nil(t, ungated.StartConsentReconciliation(ConsentWatchInterval, func(context.Context) {}))
	var missing *ConsentWatcher
	missing.Stop()
}

// TestConsentWatcherStopReturnsBehindAStuckAction: shutdown is bounded even
// when the action ignores its canceled context.
//
// MUTATION: replacing Stop's bounded select with a bare <-w.done hangs it.
func TestConsentWatcherStopReturnsBehindAStuckAction(t *testing.T) {
	ticks := make(chan time.Time, 1)
	started := make(chan struct{})
	release := make(chan struct{})
	w := (&ConsentWatcher{}).startLoop(ticks, func() {}, func(context.Context) {
		close(started)
		<-release
	})
	w.stopWait = 50 * time.Millisecond
	t.Cleanup(func() {
		close(release)
		<-w.done
	})
	ticks <- time.Time{}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("reconciliation did not start")
	}
	returned := make(chan struct{})
	go func() {
		w.Stop()
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop waited for the stuck action")
	}
}
