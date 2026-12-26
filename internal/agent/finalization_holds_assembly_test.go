package agent

import (
	"context"
	"io"
	"os"
	"testing"

	"github.com/PHPCraftdream/rush/internal/agent/provider/cliprovider/clipproc"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchinst/gate"
	"github.com/PHPCraftdream/rush/internal/kit/sys/platform"
	"github.com/PHPCraftdream/rush/internal/kit/sys/proctrack"
	"github.com/PHPCraftdream/rush/internal/session/jobbatch"
	"github.com/stretchr/testify/require"
)

// TestFinalizationHoldsAssemblyFailsClosedOnNilInputs proves the assembly
// point returns an error and nil facts for a nil install and for nil host
// facts, never a silent zero and never a panic.
//
// Revert-check: an assembly that passes a nil member through (or panics)
// hands the seal transaction an incomplete composite — the Sum combinator
// would then fail at read time anyway, so the early error is the honest
// construction-time verdict.
func TestFinalizationHoldsAssemblyFailsClosedOnNilInputs(t *testing.T) {
	facts, err := newFinalizationPhysicalHoldsFacts(nil, &finalizationSeamScopeStub{})
	require.Error(t, err)
	require.Nil(t, facts)
	facts, err = newFinalizationPhysicalHoldsFacts(&BatchInstall{}, nil)
	require.Error(t, err)
	require.Nil(t, facts)
}

// TestFinalizationHoldsAssemblySumsRootTrackedAndHostFacts proves the
// assembly sums only the owner-scoped sources per owner — one
// ledger-attributed batch root and the host facts stub — while a live
// foreign child is tracked through proctrack.TrackProcessTree, and that an
// empty owner reads zero without invoking any member.
//
// Revert-check: an assembly that folds the process-global tracked-tree count
// back in makes ANY session's live CLI stream defer EVERY owner's seal
// (task #818 P2-1 regression); with a tracked child alive, per-owner sums
// must stay exactly root + host and never include the tracked count.
func TestFinalizationHoldsAssemblySumsRootTrackedAndHostFacts(t *testing.T) {
	caps := NewDiskProviderRegistry()
	binding := registerTestBinding(t, caps, "holds-assembly")
	store, _, releaseConstruction := newRootLeaseTestManager(t, caps, "holds-assembly-reg")
	defer releaseConstruction()
	require.NoError(t, store.acquire(jobbatch.ID("holds-assembly-root"), "owner", binding, "holds-assembly-reg"))
	install := &BatchInstall{RootLeases: store, DiskBindings: caps}
	hostStub := &finalizationSeamScopeStub{holds: 2}

	// Live foreign child via reexec, blocked reading a stdin pipe we keep open.
	exe, err := os.Executable()
	require.NoError(t, err)
	stdinR, stdinW, err := os.Pipe()
	require.NoError(t, err)
	cmd := platform.Command(context.Background(), exe, "-test.run=^TestFinalizationHoldsAssemblyHelper$")
	cmd.Env = append(os.Environ(), "RUSH_FINALIZATION_HOLDS_ASSEMBLY_HELPER=1")
	cmd.Stdin = stdinR
	clipproc.ConfigureChildProcessGroup(cmd)
	require.NoError(t, cmd.Start())
	require.NoError(t, stdinR.Close()) // child owns the read end now
	t.Cleanup(func() { _ = stdinW.Close() })
	pid := cmd.Process.Pid
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
		proctrack.UntrackProcessTree(pid)
	})

	require.NoError(t, proctrack.TrackProcessTree(pid))
	require.Positive(t, proctrack.TrackedProcessCount())

	facts, err := newFinalizationPhysicalHoldsFacts(install, hostStub)
	require.NoError(t, err)
	require.NotNil(t, facts)

	n, err := facts.FinalizationPhysicalHoldsTx(t.Context(), nil, "owner")
	require.NoError(t, err)
	require.Equal(t, 3, n) // 1 root + 2 host stub; the tracked tree is excluded.

	n, err = facts.FinalizationPhysicalHoldsTx(t.Context(), nil, "other")
	require.NoError(t, err)
	require.Equal(t, 2, n) // Foreign owner: only the host stub holds.

	n, err = facts.FinalizationPhysicalHoldsTx(t.Context(), nil, "")
	require.NoError(t, err)
	require.Equal(t, 0, n)
}

// TestFinalizationHoldsAssemblyLiveRootHoldsGateSeal proves the owner's own
// live batch root, read through newFinalizationPhysicalHoldsFacts with a
// ZERO host stub, holds the real gate seal: the count feeds gate.Facts
// PhysicalHolds so TrySeal answers WaitWork and never publishes, while the
// same composite read for another owner is quiet and seals as Accepted
// exactly once.
//
// Revert-check: an assembly that loses the batch-root provider (or scopes it
// to the wrong owner) lets an owner seal while its own root is still live —
// the quiet-facts seal below would fire for the holding owner too.
func TestFinalizationHoldsAssemblyLiveRootHoldsGateSeal(t *testing.T) {
	caps := NewDiskProviderRegistry()
	binding := registerTestBinding(t, caps, "holds-gate")
	store, _, releaseConstruction := newRootLeaseTestManager(t, caps, "holds-gate-reg")
	defer releaseConstruction()
	// The owner's own root stays live (never released) for the whole test.
	require.NoError(t, store.acquire(jobbatch.ID("holds-gate-root"), "owner", binding, "holds-gate-reg"))
	install := &BatchInstall{RootLeases: store, DiskBindings: caps}
	// Zero host stub: any hold the assembly reports must come from the
	// owner-scoped batch-root provider alone.
	hostStub := &finalizationSeamScopeStub{}

	facts, err := newFinalizationPhysicalHoldsFacts(install, hostStub)
	require.NoError(t, err)
	require.NotNil(t, facts)

	// readFacts folds the assembled count into real gate facts.
	readFacts := func(owner string) func(context.Context) (gate.Facts, error) {
		return func(context.Context) (gate.Facts, error) {
			n, err := facts.FinalizationPhysicalHoldsTx(t.Context(), nil, owner)
			if err != nil {
				return gate.Facts{}, err
			}
			return gate.Facts{Complete: true, DurableRevision: 1, PhysicalHolds: n}, nil
		}
	}
	candidate := gate.Candidate{MessageID: "message", Hash: "hash"}
	ctx := t.Context()

	// Owner's own live root: not quiet, the real gate holds as WaitWork.
	ownerGate := gate.New(1)
	stamp, err := ownerGate.BeginCandidate(ctx, readFacts("owner"))
	require.NoError(t, err)
	ownerPublications := 0
	verdict, err := ownerGate.TrySeal(ctx, stamp, candidate, readFacts("owner"), func(context.Context, gate.Candidate) error {
		ownerPublications++
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, gate.WaitWork, verdict)
	require.Zero(t, ownerPublications, "the owner's own live root must not publish")

	// Another owner: the composite reads zero, facts are quiet, the gate
	// seals as Accepted with exactly one publication.
	otherGate := gate.New(1)
	otherStamp, err := otherGate.BeginCandidate(ctx, readFacts("other"))
	require.NoError(t, err)
	otherPublications := 0
	verdict, err = otherGate.TrySeal(ctx, otherStamp, candidate, readFacts("other"), func(context.Context, gate.Candidate) error {
		otherPublications++
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, gate.Accepted, verdict)
	require.Equal(t, 1, otherPublications)
}

// TestFinalizationHoldsAssemblyHelper is the reexec target of the sums test:
// it blocks forever on its stdin pipe, which the parent holds open, giving
// the parent a live foreign child pid to track. Guarded by an env var so it
// is inert when the package's tests run normally.
func TestFinalizationHoldsAssemblyHelper(t *testing.T) {
	if os.Getenv("RUSH_FINALIZATION_HOLDS_ASSEMBLY_HELPER") != "1" {
		return
	}
	_, _ = io.Copy(io.Discard, os.Stdin)
}
