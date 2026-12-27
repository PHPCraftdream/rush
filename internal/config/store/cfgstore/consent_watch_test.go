// REVERT-CHECKS (orchestrator runs the mutants); one line per test.
// TestConsentReconciliationRetriesPinnedDenial -> return after check(ctx) in the loop (the unchanged second tick cannot retry).
// TestConsentWatcherStopJoinsAndNilGuards -> delete <-w.done in Stop (Stop returns while the action is blocked).
// TestConsentWatcherStopReturnsBehindAStuckAction -> wait on w.done without the timer.

// The watcher tests are in-package on purpose: they drive startLoop and read
// the watcher's done channel, both unexported.
package cfgstore

import (
	"context"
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
}

// newWatcherProject approves keys through the production approve path.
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
	}
	require.NoError(t, os.MkdirAll(p.root, 0o700))
	require.NoError(t, approveCommands(p.root, p.dataDir, keys))
	artefact, err := readConsentArtefact(p.root)
	require.NoError(t, err)
	require.NotEmpty(t, artefact.grants, "the fixture grant must reach the ledger")
	return p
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
