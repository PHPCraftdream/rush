package agent

import (
	"context"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/session"
	"github.com/PHPCraftdream/rush/internal/session/jobbatch"
	"github.com/stretchr/testify/require"
)

// TestFinalizationBatchRootHoldsProviderCountsExactlyByRegistryFacts proves
// the provider counts exactly the LIVE root-kind capability owners whose
// lease-ledger entry names the requested owner session, ignoring the stale
// ledger entry a release-without-forget leaves behind, and never mixing
// another session's holds.
//
// Revert-check: a provider that counts ledger entries instead of live
// capability owners resurrects released roots and blocks sealing forever;
// one that mixes owners seals or refuses on another session's holds.
func TestFinalizationBatchRootHoldsProviderCountsExactlyByRegistryFacts(t *testing.T) {
	caps := NewDiskProviderRegistry()
	binding := registerTestBinding(t, caps, "holds-root")
	store, _, releaseConstruction := newRootLeaseTestManager(t, caps, "holds-root-reg")
	defer releaseConstruction()
	provider := NewFinalizationBatchRootHoldsProvider(store, caps)

	// Empty registries: a sound empty observation for every owner.
	n, err := provider(t.Context(), "A")
	require.NoError(t, err)
	require.Equal(t, 0, n)
	n, err = provider(t.Context(), "B")
	require.NoError(t, err)
	require.Equal(t, 0, n)

	root1 := jobbatch.ID("holds-root-a")
	require.NoError(t, store.acquire(root1, "A", binding, "holds-root-reg"))
	n, err = provider(t.Context(), "A")
	require.NoError(t, err)
	require.Equal(t, 1, n)
	n, err = provider(t.Context(), "B")
	require.NoError(t, err)
	require.Equal(t, 0, n) // Foreign owner not mixed.

	root2 := jobbatch.ID("holds-root-b")
	require.NoError(t, store.acquire(root2, "B", binding, "holds-root-reg"))
	n, err = provider(t.Context(), "A")
	require.NoError(t, err)
	require.Equal(t, 1, n)
	n, err = provider(t.Context(), "B")
	require.NoError(t, err)
	require.Equal(t, 1, n)

	// Release without forget leaves a stale ledger entry; the live caps
	// owner is gone, so A's count must fall to exactly zero.
	store.Release(root1, binding, "holds-root-reg")
	n, err = provider(t.Context(), "A")
	require.NoError(t, err)
	require.Equal(t, 0, n)
	n, err = provider(t.Context(), "B")
	require.NoError(t, err)
	require.Equal(t, 1, n)
}

// TestFinalizationBatchRootHoldsProviderFailsClosedOnRootOutsideLeaseLedger
// proves a root-kind capability owner that no lease acquired, so with no
// session, fails the provider closed.
//
// Revert-check: silently skipping it would miss a real hold.
func TestFinalizationBatchRootHoldsProviderFailsClosedOnRootOutsideLeaseLedger(t *testing.T) {
	caps := NewDiskProviderRegistry()
	store, _, releaseConstruction := newRootLeaseTestManager(t, caps, "holds-root-reg")
	defer releaseConstruction()
	require.NoError(t, caps.acquire(diskOwnerKey{
		kind: diskOwnerRoot, instance: "holds-ghost", registryID: "holds-root-reg",
	}))

	provider := NewFinalizationBatchRootHoldsProvider(store, caps)
	n, err := provider(t.Context(), "A")
	require.ErrorIs(t, err, ErrFinalizationHoldsUnattributable)
	require.Equal(t, 0, n)
}

// TestFinalizationBatchRootHoldsProviderFailsClosedOnUnattributedRoot
// proves one live root-kind capability owner whose ledger entry was
// FORGOTTEN (a state the adopt watcher can reach by racing a settlement)
// poisons the whole count instead of being skipped — exactly the state the
// ledger-membership and owner checks exist for, since acquire now refuses
// an empty owner and a live root always has an entry otherwise.
//
// Revert-check: a provider that skips forgotten-entry roots returns a
// silent under-count and seals while the owner's root may still be live —
// exactly the silent zero the lane forbids.
func TestFinalizationBatchRootHoldsProviderFailsClosedOnUnattributedRoot(t *testing.T) {
	caps := NewDiskProviderRegistry()
	binding := registerTestBinding(t, caps, "holds-root")
	store, _, releaseConstruction := newRootLeaseTestManager(t, caps, "holds-root-reg")
	defer releaseConstruction()
	root := jobbatch.ID("holds-root-c")
	require.NoError(t, store.acquire(root, "A", binding, "holds-root-reg"))
	// Deterministic settlement: an already-closed Done runs the adopt
	// watcher's release+forget before the release callback fires — the
	// forgotten-entry state a racing settlement can reach.
	done := make(chan struct{})
	close(done)
	settled := make(chan struct{})
	require.NoError(t, store.Adopt(root, done, binding, "holds-root-reg",
		func(context.Context, jobbatch.ID) error {
			close(settled)
			return nil
		}))
	select {
	case <-settled:
	case <-time.After(2 * time.Second):
		t.Fatal("settlement callback did not run within 2s")
	}
	// Re-add a live root-kind caps owner for the now-forgotten root. The
	// release pruned the binding (the fixture's Construction owner names no
	// binding), so the ghost key uses an EMPTY binding against the registry
	// whose construction record stays pinned by the fixture's Construction
	// owner — reproducing owner-live-but-entry-forgotten; the provider must
	// refuse, not skip.
	require.NoError(t, caps.acquire(diskOwnerKey{
		kind: diskOwnerRoot, instance: string(root),
		registryID: "holds-root-reg",
	}))

	provider := NewFinalizationBatchRootHoldsProvider(store, caps)
	n, err := provider(t.Context(), "A")
	require.ErrorIs(t, err, ErrFinalizationHoldsUnattributable)
	require.Equal(t, 0, n)
}

// TestFinalizationBatchRootHoldsProviderAttributesExecutionsBySession proves
// an execution owner whose attribution names session A counts exactly for A
// and never for B, drops back to zero once the execution owner releases, and
// that a live execution-kind owner with NO attribution fails the provider
// closed instead of over-counting.
//
// Revert-check: the old conservative over-count made one live execution of
// ANY owner a hold of the queried owner; a provider that resurrects that
// over-count (or silently skips an unattributed execution) either deadlocks
// every other session's seal or seals under a hold it never attributed.
func TestFinalizationBatchRootHoldsProviderAttributesExecutionsBySession(t *testing.T) {
	caps := NewDiskProviderRegistry()
	binding := registerTestBinding(t, caps, "holds-root")
	store, _, releaseConstruction := newRootLeaseTestManager(t, caps, "holds-root-reg")
	defer releaseConstruction()
	execKey := diskOwnerKey{
		kind: diskOwnerExecution, instance: "holds-exec-a",
		bindingID: binding, registryID: "holds-root-reg",
	}
	require.NoError(t, caps.acquireWithSession(execKey, "A", ""))

	provider := NewFinalizationBatchRootHoldsProvider(store, caps)
	n, err := provider(t.Context(), "A")
	require.NoError(t, err)
	require.Equal(t, 1, n)
	n, err = provider(t.Context(), "B")
	require.NoError(t, err)
	require.Equal(t, 0, n)

	caps.release(execKey)
	n, err = provider(t.Context(), "A")
	require.NoError(t, err)
	require.Equal(t, 0, n)

	// A raw execution owner with no attribution: fail closed, never a zero.
	require.NoError(t, caps.acquire(diskOwnerKey{
		kind: diskOwnerExecution, instance: "holds-exec-ghost",
		registryID: "holds-root-reg",
	}))
	n, err = provider(t.Context(), "A")
	require.ErrorIs(t, err, ErrFinalizationHoldsUnattributable)
	require.Equal(t, 0, n)
}

// TestFinalizationBatchRootHoldsProviderForInstallWiresLeaseLedger proves
// the install wiring attributes from the LEASE LEDGER (the runner adapter's
// owner map is left empty to prove it is no longer consulted) and guards a
// nil install with the unreadable-registry sentinel instead of panicking.
//
// Revert-check: ForInstall wiring that reads any index other than the lease
// ledger, or that panics on a nil/dormant install, breaks W1's only
// production wiring path.
func TestFinalizationBatchRootHoldsProviderForInstallWiresLeaseLedger(t *testing.T) {
	caps := NewDiskProviderRegistry()
	binding := registerTestBinding(t, caps, "holds-root")
	store, _, releaseConstruction := newRootLeaseTestManager(t, caps, "holds-root-reg")
	defer releaseConstruction()
	root := jobbatch.ID("holds-root-install")
	require.NoError(t, store.acquire(root, "cli-owner", binding, "holds-root-reg"))

	// The adapter owners map stays empty: attribution must come from the
	// ledger, never from the runner adapter.
	install := &BatchInstall{RunnerHandle: &batchRunnerAdapter{}, RootLeases: store, DiskBindings: caps}
	provider := NewFinalizationBatchRootHoldsProviderForInstall(install)
	n, err := provider(t.Context(), "cli-owner")
	require.NoError(t, err)
	require.Equal(t, 1, n)
	n, err = provider(t.Context(), "other")
	require.NoError(t, err)
	require.Equal(t, 0, n)

	// An owner-only CLI-style entry (no caps owner) adds nothing to the
	// count: the provider stays at 1.
	root2 := jobbatch.ID("holds-root-cli")
	require.NoError(t, store.acquire(root2, "cli-owner", "", ""))
	n, err = provider(t.Context(), "cli-owner")
	require.NoError(t, err)
	require.Equal(t, 1, n)

	nilProvider := NewFinalizationBatchRootHoldsProviderForInstall(nil)
	n, err = nilProvider(t.Context(), "x")
	require.ErrorIs(t, err, ErrFinalizationHoldsRegistryUnreadable)
	require.Equal(t, 0, n)
}

// TestFinalizationTrackedProcessHoldsProviderFailsClosed proves the tracked
// process provider returns zero for an empty owner and returns exactly the
// process-level tracked-tree count for a named owner (no spawning), and
// honours a cancelled context.
//
// Revert-check: a provider that refuses a named owner (or invents any other
// number than session.CountFinalizationTrackedProcessHolds) breaks the
// conservative process-level over-approximation W1 wires into the assembly.
func TestFinalizationTrackedProcessHoldsProviderFailsClosed(t *testing.T) {
	provider := NewFinalizationTrackedProcessHoldsProvider()
	n, err := provider(t.Context(), "")
	require.NoError(t, err)
	require.Equal(t, 0, n)

	baseline := session.CountFinalizationTrackedProcessHolds()
	n, err = provider(t.Context(), "owner")
	require.NoError(t, err)
	require.Equal(t, baseline, n)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	n, err = provider(ctx, "owner")
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 0, n)
}

// TestFinalizationBatchRootHoldsProviderSurvivesASettlingRoot: a root whose
// lease entry is already forgotten while its owner is still in the snapshot
// counts for its own session and fails no other.
//
// Revert-check: attributing roots through a second read of the lease ledger
// turns this into ErrFinalizationHoldsUnattributable for B.
func TestFinalizationBatchRootHoldsProviderSurvivesASettlingRoot(t *testing.T) {
	caps := NewDiskProviderRegistry()
	store, _, releaseConstruction := newRootLeaseTestManager(t, caps, "holds-root-reg")
	defer releaseConstruction()
	require.NoError(t, caps.acquireWithSession(diskOwnerKey{
		kind: diskOwnerRoot, instance: "holds-settling", registryID: "holds-root-reg",
	}, "A", ""))

	provider := NewFinalizationBatchRootHoldsProvider(store, caps)
	n, err := provider(t.Context(), "B")
	require.NoError(t, err)
	require.Zero(t, n)
	n, err = provider(t.Context(), "A")
	require.NoError(t, err)
	require.Equal(t, 1, n)
}
