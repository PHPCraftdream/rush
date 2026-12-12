package batchlife

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/PHPCraftdream/rush/internal/session"
	sessionnotice "github.com/PHPCraftdream/rush/internal/session/state/sessionnotice"
)

// A node source without a store must fail closed: unknown debt is never
// read as "no debt".
func TestNodeBatchCutoverFactsNilStoreFailsClosed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := NodeBatchCutoverFacts{}

	debt, err := n.SelectedDebtExists(ctx, "o")
	require.ErrorIs(t, err, ErrBatchFactsUnavailable)
	require.True(t, debt, "unknown debt must read as debt")

	snap, err := n.CaptureVisibleDebt(ctx, "o")
	require.ErrorIs(t, err, ErrBatchFactsUnavailable)
	require.Equal(t, "o", snap.Owner)

	_, err = n.PendingInclusiveDebt(ctx, "o")
	require.ErrorIs(t, err, ErrBatchFactsUnavailable)

	has, kinds, err := n.PendingInclusiveDebtSummary(ctx, "o")
	require.ErrorIs(t, err, ErrBatchFactsUnavailable)
	require.True(t, has, "unknown debt stays pending")
	require.Nil(t, kinds)

	texts, err := n.ReactedFailedTexts(ctx, "o")
	require.NoError(t, err)
	require.Nil(t, texts)
}

// A node source without a live reader degrades every liveness answer to
// conservatively live (never idle).
func TestNodeBatchCutoverFactsNilLiveReaderStaysConservativelyLive(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := NodeBatchCutoverFacts{}

	own, descendants, err := n.LiveWorkSummary(ctx, "o")
	require.NoError(t, err)
	require.Equal(t, 1, own)
	require.Equal(t, 1, descendants)

	owners := []string{"a", "b"}
	entries, err := n.LiveScopeForOwners(ctx, owners)
	require.ErrorIs(t, err, ErrBatchFactsUnavailable)
	require.Len(t, entries, len(owners))
	for i, owner := range owners {
		require.Equal(t, owner, entries[i].Owner)
		require.True(t, entries[i].Live, "owner %q stays live", owner)
	}

	delegated, err := n.LiveDelegationChildOf(ctx, "parent", "child")
	require.NoError(t, err)
	require.True(t, delegated, "unknown identity keeps the child delegated")
}

// The unknown fail-safe answers held-question reads with the sentinel; the
// live variant additionally reports one pending child question so a wiring
// defect can never read as "nothing is held".
func TestUnknownBatchCutoverFactsHeldQuestionsFailSafe(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	held, err := UnknownBatchCutoverFacts{}.HeldQuestions(ctx, "o")
	require.ErrorIs(t, err, ErrBatchFactsUnavailable)
	require.Nil(t, held)

	live, err := UnknownBatchCutoverFacts{}.LiveHeldQuestions(ctx, "o")
	require.ErrorIs(t, err, ErrBatchFactsUnavailable)
	require.Equal(t, []sessionnotice.PendingNoticeDebt{{Kind: session.NoticeKindChildQuestion}}, live)
}

// The sentinel is an immutable typed-string constant: two unavailable reads
// yield the identical sentinel value, and a copy of the sentinel into an
// error interface (exactly how the public root alias in
// internal/agent/agent_codex_recovery.go is initialized from this leaf)
// keeps errors.Is identity with fresh reads. Being a constant, any attempt
// to reassign `ErrBatchFactsUnavailable` fails to compile, so the classic
// drift bug (leaf var reassigned while a root copy still matches the old
// value) cannot occur.
func TestBatchFactsUnavailableSentinelStable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// rootAlias is initialized by copy-by-value into an error interface,
	// mirroring the root package's alias assignment.
	rootAlias := error(ErrBatchFactsUnavailable)

	_, err1 := UnknownBatchCutoverFacts{}.CaptureVisibleDebt(ctx, "o")
	_, err2 := UnknownBatchCutoverFacts{}.CaptureVisibleDebt(ctx, "o")
	require.ErrorIs(t, err1, ErrBatchFactsUnavailable)
	require.ErrorIs(t, err2, ErrBatchFactsUnavailable)
	require.Equal(t, err1, err2, "both reads yield the identical sentinel value")

	require.ErrorIs(t, err1, rootAlias, "fresh read matches the root-alias copy")
	require.ErrorIs(t, err2, rootAlias)
	require.ErrorIs(t, rootAlias, ErrBatchFactsUnavailable, "root alias matches the leaf sentinel")
}
