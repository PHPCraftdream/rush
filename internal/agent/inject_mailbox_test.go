package agent

import (
	"context"
	"sync"
	"testing"
	"time"

	"charm.land/fantasy"
	mailboxpkg "github.com/PHPCraftdream/rush/internal/agent/runtime/exec/mailbox"

	"github.com/PHPCraftdream/rush/internal/kit/sync/csync"
	"github.com/PHPCraftdream/rush/internal/store/message"

	"github.com/stretchr/testify/require"
)

// drainAndSpliceInjects drives the REAL production drain — sessionAgent's
// drainDueInjects, the exact function PrepareStep calls — against a fixture
// agent holding mb as sessionID's mailbox.
//
// The first draft of these tests re-implemented drain-and-dedup locally and
// asserted against the copy. That mirror passes whether or not production
// still agrees with it, which is precisely the defect task #243 was filed
// for ("new tests don't exercise agent.go's actual closure"). Production was
// therefore extracted into drainDueInjects so this helper can be a thin
// adapter instead of a second implementation.
func drainAndSpliceInjects(mb *mailboxpkg.Mailbox, genID uint64, historyIDs map[string]struct{}) []message.Message {
	const sessionID = "inject-test-session"
	a := &sessionAgent{mailboxes: csync.NewMap[string, *mailboxpkg.Mailbox]()}
	a.mailboxes.Set(sessionID, mb)
	return a.drainDueInjects(sessionID, genID, historyIDs)
}

// TestInject_NoDuplicate_WhenAlreadyInHistory is the regression test for the
// DUPLICATION symptom of P1-1 (mailbox stage 2.4):
//
// InjectMessage's DB write can land BEFORE the owner's preamble
// getSessionMessages call, so the row ends up in BOTH the loaded history AND
// the mailbox's injects queue (injectIfBusy saw the session as busy and
// queued it). Without the ID-based dedup check in PrepareStep, the row would
// be spliced a second time on top of the history copy — the message appears
// twice in the turn's prepared.Messages.
//
// With the fix: drainInjects returns the entry, but the ID check finds it in
// historyIDs and skips the splice. The message appears exactly once (via the
// DB-loaded history, zero times via the splice).
func TestInject_NoDuplicate_WhenAlreadyInHistory(t *testing.T) {
	mb := &mailboxpkg.Mailbox{
		State:   mailboxpkg.MbOwned,
		Current: mailboxpkg.Generation{ID: 1, Cancel: func() {}},
	}

	// InjectMessage during a busy session: DB write + injectIfBusy.
	msg := message.Message{ID: "msg-dup", Role: message.User}
	require.True(t, mb.InjectIfBusy(msg),
		"session is busy (mailboxpkg.MbOwned) → inject must succeed")

	// The preamble loaded this same row from the DB (DB write was before
	// getSessionMessages), so it is in the history set.
	historyIDs := map[string]struct{}{"msg-dup": {}}

	// PrepareStep's drain: ID check must skip the entry.
	spliced := drainAndSpliceInjects(mb, 1, historyIDs)
	require.Empty(t, spliced,
		"a message already in history must be spliced zero times — "+
			"without the ID check it would appear twice (once via history, once via splice)")
	require.Empty(t, mb.Injects,
		"the entry must be consumed by drainInjects regardless of the ID check")
}

// TestInject_NoLoss_SurvivesToNextTurn is the regression test for the
// LOSS/DELAY symptom of P1-1 (mailbox stage 2.4):
//
// An inject that lands AFTER the owner's last PrepareStep but BEFORE the
// owner releases must survive in mb.Injects and be picked up by the VERY
// NEXT turn's drainInjects — not stranded with no owner to drain it. The
// generation stamp ensures the entry (stamped with gen 1) is returned by
// drainInjects(gen2) in the next turn (1 ≤ 2). The ID check then decides
// splice-vs-skip: here the next turn's preamble did NOT load it from DB
// (DB write was after the preamble), so it is spliced — delivered exactly
// once.
//
// With the old non-atomic code, the inject could land in injectQueue AFTER
// the session became idle, with the message also in the DB: the next Run's
// TakeAll AND preamble DB read would both deliver it — duplication. And if
// no next Run was triggered, the message sat indefinitely until one was.
func TestInject_NoLoss_SurvivesToNextTurn(t *testing.T) {
	mb := &mailboxpkg.Mailbox{
		State:            mailboxpkg.MbOwned,
		Epoch:            1,
		DispatcherCancel: func() {},
		Current:          mailboxpkg.Generation{ID: 1, Cancel: func() {}},
	}

	// Turn 1's PrepareStep: nothing queued yet.
	due1 := mb.DrainInjects(1)
	require.Empty(t, due1, "no injects before turn 1's PrepareStep")

	// InjectMessage lands AFTER turn 1's PrepareStep (stamped with gen 1).
	msg := message.Message{ID: "msg-late", Role: message.User}
	require.True(t, mb.InjectIfBusy(msg),
		"session still owned → inject must succeed")

	// Turn 1 finishes, nothing else queued → owner releases.
	_, hasNext, _, _ := mb.DrainOrReleaseFinal(1, nil)
	require.False(t, hasNext)
	require.Equal(t, mailboxpkg.MbIdle, mb.State, "owner released")

	// The inject entry MUST survive the release.
	require.Len(t, mb.Injects, 1,
		"late inject must survive in mb.Injects across the release")

	// A new Run starts: submit → become owner under a new epoch.
	becomeOwner, newEpoch := mb.Submit(SessionAgentCall{SessionID: "s1"}, func() {})
	require.True(t, becomeOwner)
	require.NotEqual(t, uint64(1), newEpoch, "new era must have a distinct epoch")

	// Turn 2: beginGeneration bumps to gen 2.
	genID2 := mb.BeginGeneration(func() {})

	// Turn 2's PrepareStep: drainInjects must find the late inject
	// (stamp=1 ≤ genID2=2). The preamble did NOT load it from DB, so
	// historyIDs is empty and the ID check does not skip it.
	spliced := drainAndSpliceInjects(mb, genID2, map[string]struct{}{})
	require.Len(t, spliced, 1,
		"the late inject must be delivered to the next turn — not stranded")
	require.Equal(t, "msg-late", spliced[0].ID)
	require.Empty(t, mb.Injects, "the entry must be consumed by drainInjects")
}

// TestInjectIfBusy_AtomicWithOwnerRelease is the concurrency regression test
// for the atomicity half of the P1-1 fix: injectIfBusy must hold mb.Mu for
// the entire busy-check + inject, so a concurrent drainOrReleaseFinal cannot
// flip the state to mailboxpkg.MbIdle between the check and the inject.
//
// Without this atomicity (the old separate IsSessionBusy + injectQueue.Append),
// IsSessionBusy could observe mailboxpkg.MbOwned, then the owner could release to mailboxpkg.MbIdle,
// and the append would strand the message in the queue of a session that was
// already idle — with the row also in the DB, the next Run would duplicate it.
//
// This test uses mailbox.TestDrainSeam to deterministically reproduce the
// exact window: drainOrReleaseFinal is paused mid-critical-section (holding
// mb.Mu), and injectIfBusy is fired concurrently. The test verifies:
//  1. injectIfBusy blocks while mb.Mu is held (the critical sections are
//     mutually exclusive).
//  2. After drainOrReleaseFinal flips to idle and releases mb.Mu, injectIfBusy
//     correctly observes mailboxpkg.MbIdle and does NOT inject — no stranded entry.
func TestInjectIfBusy_AtomicWithOwnerRelease(t *testing.T) {
	mb := &mailboxpkg.Mailbox{
		State:            mailboxpkg.MbOwned,
		Epoch:            1,
		DispatcherCancel: func() {},
		Current:          mailboxpkg.Generation{ID: 1, Cancel: func() {}},
	}

	seamEntered := make(chan struct{})
	releaseSeam := make(chan struct{})
	mb.TestDrainSeam = func() {
		close(seamEntered)
		<-releaseSeam
	}

	// Owner's final drain: pauses inside testDrainSeam (holding mb.Mu),
	// right before flipping state to mailboxpkg.MbIdle.
	drainDone := make(chan struct{})
	go func() {
		defer close(drainDone)
		_, _, _, _ = mb.DrainOrReleaseFinal(1, nil)
	}()

	select {
	case <-seamEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("drainOrReleaseFinal never reached the test seam")
	}

	// Fire injectIfBusy concurrently. It must block on mb.Mu.
	injectDone := make(chan bool, 1)
	var wg sync.WaitGroup
	wg.Go(func() {
		injectDone <- mb.InjectIfBusy(message.Message{ID: "m-race"})
	})

	select {
	case <-injectDone:
		t.Fatal("injectIfBusy returned before drainOrReleaseFinal released mb.Mu — critical sections overlapped")
	case <-time.After(50 * time.Millisecond):
	}

	// Release the seam → drainOrReleaseFinal flips to idle, releases mb.Mu.
	close(releaseSeam)
	<-drainDone

	// injectIfBusy must now see mailboxpkg.MbIdle → return false (no inject).
	injected := <-injectDone
	require.False(t, injected,
		"after the owner released to idle, injectIfBusy must NOT inject — "+
			"the non-atomic old code would have left a stranded entry here")
	require.Empty(t, mb.Injects,
		"no stranded entry when the session is idle — the message lives only in the DB")
}

// ---- branch 7: the web-queue inject drain seam (plan 2.3b) ------------------

// drainWebInjects installs drain through the real agent method and runs the
// mailbox drain PrepareStep makes.
func drainWebInjects(drain mailboxpkg.WebInjectDrain, genID uint64) []message.Message {
	const sessionID = "inject-test-session"
	a := &sessionAgent{mailboxes: csync.NewMap[string, *mailboxpkg.Mailbox]()}
	a.InstallWebInjectDrain(sessionID, drain)
	return a.getMailbox(sessionID).DrainWebInjects(context.Background(), sessionID, genID)
}

// MUTATION: InstallWebInjectDrain not storing the callback drains nothing.
func TestWebInjectDrainReturnsConsumedRowsForTheExactGeneration(t *testing.T) {
	spliced := drainWebInjects(func(_ context.Context, sessionID string, genID uint64) ([]message.Message, []func() error) {
		require.Equal(t, "inject-test-session", sessionID)
		require.Equal(t, uint64(5), genID, "PrepareStep passes its own preparing generation")
		return []message.Message{{ID: "wqm-injected"}}, []func() error{func() error { return nil }}
	}, 5)
	require.Len(t, spliced, 1)
	require.Equal(t, "wqm-injected", spliced[0].ID)
}

// MUTATION: dropping the nil check in DrainWebInjects panics here.
func TestWebInjectDrainWithoutCallbackIsEmpty(t *testing.T) {
	a := &sessionAgent{mailboxes: csync.NewMap[string, *mailboxpkg.Mailbox]()}
	require.Empty(t, a.getMailbox("s").DrainWebInjects(context.Background(), "s", 1))
}

// A confirmation runs only after its step was sent, and never for a row the
// window trim removed.
//
// MUTATION: making KeepSentWebInjects keep every entry confirms the trimmed row.
func TestWebInjectConfirmsOnlyWhatWasSent(t *testing.T) {
	mb := &mailboxpkg.Mailbox{}
	var confirmed []string
	row := func(text string) message.Message {
		return message.Message{Role: message.User, Parts: []message.ContentPart{message.TextContent{Text: text}}}
	}
	mb.SetWebInjectDrain(func(context.Context, string, uint64) ([]message.Message, []func() error) {
		return []message.Message{row("kept words"), row("trimmed words")}, []func() error{
			func() error { confirmed = append(confirmed, "kept"); return nil },
			func() error { confirmed = append(confirmed, "trimmed"); return nil },
		}
	})
	require.Len(t, mb.DrainWebInjects(context.Background(), "s", 0), 2)
	require.Empty(t, confirmed, "nothing is confirmed before the step is sent")
	mb.KeepSentWebInjects([]fantasy.Message{fantasy.NewUserMessage("kept words")})
	mb.ConfirmWebInjects()
	require.Equal(t, []string{"kept"}, confirmed)
	mb.ConfirmWebInjects()
	require.Equal(t, []string{"kept"}, confirmed, "each confirmation runs once")
}
