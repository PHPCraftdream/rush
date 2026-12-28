// Branch 6 active-control bridge (plan 2.3a/2.3b of
// docs/plans/2026-12-26-web-server-queue-plan.md): the ONLY seam between
// the web queue wire and the executor's RAM mailbox token. The full token
// (epoch + generation + Call pointer) never leaves this package's call
// frames; the wire sees only the opaque scope:epoch:generation string
// served through the app (authorized snapshots/replies, never broadcast,
// never logged).
//
// Publication is transition-driven, not read-driven: the bridge installs a
// per-session observer on the owning agent (sessionAgent.
// InstallTokenObserver → mailbox.SetTokenHook, which publishes the current
// state synchronously under mb.Mu and then forwards every state change —
// idle→owned, generation advance, call pointer replacement, release, hard
// stop). The sink is this Wired's instance-scoped RAM registry
// (queueplan.TokenRegistry), where publish and pointer bind are atomic.
// Interruption validates against the ISSUED state read atomically
// (target+pointer together): the presented token must be the one issued
// for THIS session — the rotating instance sequence makes tokens from
// other sessions (even with identical epoch/generation) and tokens from
// before a pointer replacement fail — the live triple must still match,
// the cancel must go through the ORIGINALLY ISSUED pointer, and
// invalidation after the CAS is conditional so a newer published target
// survives.
//
// The mailbox primitives are used AS-IS (no semantic change, branch 6's
// constraint): ActiveCallStateWithToken for the live generation read and
// InterruptAndReplaceIfCurrent for the exact compare-and-act cancel. The
// cancellation call carries FromDurableQueue so interruptAndReplaceLocked
// skips the Replacement slot — a web interrupt must never write a second
// mailbox Replacement (plan 5.3 negative): the durable priority intent is
// the only record, and the dispatcher admits it as the session's next
// durable pump row after confirmation.
package queuewire

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/PHPCraftdream/rush/internal/agent"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/contract/agentcall"
	mailbox "github.com/PHPCraftdream/rush/internal/agent/runtime/exec/mailbox"
	"github.com/PHPCraftdream/rush/internal/session/proc/sessionlock"
	"github.com/PHPCraftdream/rush/internal/session/run/queueplan"
	"github.com/PHPCraftdream/rush/internal/store/message"
)

// agentTokenInspector reads the live generation triple from the agent that
// owns sessionID's mailbox (the same shape interrupt.Tick uses).
type agentTokenInspector interface {
	ActiveCallStateWithToken(sessionID string) (agentcall.SessionAgentCall, mailbox.ActiveCallToken, bool, bool)
}

// agentTokenReplacer performs the exact compare-and-act cancel, requiring
// a non-nil generation cancel found AND invoked: matched-with-nil-cancel
// (unarmed Submit-before-BeginGeneration window, inter-turn drain) is a
// lost CAS, never a confirmed interrupt (plan 2.3b P1).
type agentTokenReplacer interface {
	InterruptAndCancelIfCurrent(sessionID string, call agentcall.SessionAgentCall, token mailbox.ActiveCallToken) bool
}

// tokenObserverInstaller installs the plan-2.3a transition sink for ONE
// session on the owning agent; the installation publishes that session's
// current state synchronously under the mailbox lock.
type tokenObserverInstaller interface {
	InstallTokenObserver(sessionID string, callback mailbox.TokenTransitionFunc)
}

// InterruptOutcome is the typed result of the exact-token cancel attempt
// (plan 2.3b step 2/3): exactly one of confirmed / stale.
type InterruptOutcome int

const (
	// InterruptConfirmed: the full triple matched and the live generation's
	// cancel fired — the durable intent may become runnable.
	InterruptConfirmed InterruptOutcome = iota
	// InterruptStale: wrong boot scope, wrong epoch/generation, an idle or
	// released session (honest absence — never an automatic downgrade to a
	// durable enqueue, plan 5.3), a token never issued for this session,
	// an issued pointer that is no longer live, or a lost CAS race.
	// expired{generation_gone}.
	InterruptStale
)

// observeTransitions installs the token transition sink for this session
// on the owning agent; installation publishes the session's current state
// under the mailbox lock and every later transition follows. Idempotent;
// nil-safe (no resolvable agent = no publication).
func (w *Wired) observeTransitions(sessionID string) {
	if w.tokens == nil {
		return
	}
	if installer, ok := w.agentFor(sessionID).(tokenObserverInstaller); ok {
		installer.InstallTokenObserver(sessionID, func(epoch, generation uint64, call *agentcall.SessionAgentCall, live bool) {
			w.tokens.Observe(sessionID, epoch, generation, call, live)
		})
	}
}

// ActiveTarget serves the session's issued opaque wire token from the
// transition-published RAM registry (installed atomically under the
// mailbox lock on first contact). It is called ONLY inside an authorized
// session snapshot/reply (plan 2.3a); there is no expiry timer and no
// broadcast — a token goes stale the moment the generation or the call
// pointer changes (rotating the instance sequence), detectable only by the
// exact CAS. Idle or released: no token — honest absence.
func (w *Wired) ActiveTarget(sessionID string) (string, bool) {
	w.observeTransitions(sessionID)
	// Branch 7: the authorized contact also arms the PrepareStep inject
	// drain (idempotent) — a v1 client that negotiated via this snapshot
	// can immediately inject against the served token.
	w.InstallInjectDrain(sessionID)
	target, _, ok := w.tokens.Issued(sessionID)
	if !ok {
		return "", false
	}
	return target.String(), true
}

// targetForSendIfCurrent is the exact-reconstruction validation walk (plan
// 2.3a) shared by the interrupt cancel (InterruptIfCurrent, below) and the
// branch-7 inject fence (InjectIfCurrent): the presented wire token must be
// THIS session's ISSUED token (target and pointer read atomically), the
// live mailbox triple must still match it, and the originally issued
// pointer must still be the mailbox's live pointer. ok=false is the typed
// stale/invalid answer; on a mailbox release the invalidation is
// conditional so a newer published binding survives.
func (w *Wired) targetForSendIfCurrent(sessionID, targetToken string) (queueplan.ActiveTarget, mailbox.ActiveCallToken, bool) {
	presented, ok := queueplan.ParseActiveTarget(targetToken)
	if !ok {
		return queueplan.ActiveTarget{}, mailbox.ActiveCallToken{}, false
	}
	// Session-bound handle, read atomically with its pointer: only a token
	// ISSUED FOR THIS SESSION may drive an active-mode send (plan 2.3a:
	// tokens are served only inside this session's authorized snapshot/
	// reply). The rotating instance sequence makes another session's token
	// with a coincidentally equal epoch/generation, and a pre-rotation
	// token, both fail here.
	issuedTarget, issuedAny, known := w.tokens.Issued(sessionID)
	issuedCall, isCall := issuedAny.(*agentcall.SessionAgentCall)
	if !known || !isCall || issuedTarget != presented {
		return queueplan.ActiveTarget{}, mailbox.ActiveCallToken{}, false
	}
	_, token, owned, published := w.mailboxState(sessionID)
	live := queueplan.ActiveTarget{BootID: issuedTarget.BootID, Epoch: token.Epoch, Generation: token.Generation}
	verdict := queueplan.ClassifyActiveTarget(live, owned && published && token.Call != nil, presented, true)
	if verdict != queueplan.TargetCurrent {
		if !owned || !published || token.Call == nil {
			// Mailbox release: plan 2.3a invalidation, conditional so a
			// newer binding published meanwhile survives.
			w.tokens.InvalidateIf(sessionID, issuedTarget)
		}
		return queueplan.ActiveTarget{}, mailbox.ActiveCallToken{}, false
	}
	// The originally issued pointer must still be the mailbox's live
	// pointer: a re-armed call under an unchanged generation id rotated the
	// scope and is a different generation to the exact CAS, never an
	// implied reach.
	if issuedCall != token.Call {
		w.tokens.InvalidateIf(sessionID, issuedTarget)
		return queueplan.ActiveTarget{}, mailbox.ActiveCallToken{}, false
	}
	return issuedTarget, token, true
}

// InterruptIfCurrent validates the presented wire token by exact
// reconstruction against the ISSUED state (read atomically: target and
// pointer together) and, only on a full match, fires the live generation's
// cancel (outside any mailbox lock — the intent transaction has already
// committed when this runs). No Replacement is ever recorded.
func (w *Wired) InterruptIfCurrent(sessionID, targetToken string) (InterruptOutcome, error) {
	issuedTarget, token, ok := w.targetForSendIfCurrent(sessionID, targetToken)
	if !ok {
		return InterruptStale, nil
	}
	agent := w.agentFor(sessionID)
	replacer, ok := agent.(agentTokenReplacer)
	if !ok {
		slog.Warn("Web queue interrupt: executor cannot accept exact-token cancels", "session_id", sessionID)
		return InterruptStale, nil
	}
	// FromDurableQueue: interruptAndReplaceLocked skips the Replacement
	// slot for durable calls — the durable priority intent row is the only
	// record and the pump (via the dispatcher's confirmed admission) runs
	// it. No duplicate mailbox replacement, plan 5.3 negative. The strict
	// wrapper confirms ONLY on a live generation cancel actually invoked
	// (plan 2.3b P1: matched-with-nil-cancel is a lost CAS).
	cancelCall := agentcall.SessionAgentCall{
		SessionID:        sessionID,
		FromDurableQueue: true,
	}
	if !replacer.InterruptAndCancelIfCurrent(sessionID, cancelCall, token) {
		// Lost exact CAS: precise typed stale reject, never a best-effort
		// cancel (plan 2.3a process honesty). Conditional invalidation: a
		// newer published target survives.
		w.tokens.InvalidateIf(sessionID, issuedTarget)
		return InterruptStale, nil
	}
	// Confirmed cancel: the generation is going down and the mailbox will
	// release — the issued entry is invalidated (plan 2.3a), conditionally:
	// if a newer generation already published, its binding survives and the
	// next authorized snapshot reissues it.
	w.tokens.InvalidateIf(sessionID, issuedTarget)
	return InterruptConfirmed, nil
}

// InvalidateTarget drops a session's registry entry (plan 2.3a: session
// deletion invalidates; wired into the wsapi session-delete path). Safe on
// a nil receiver and on unknown sessions.
func (w *Wired) InvalidateTarget(sessionID string) {
	if w == nil || w.tokens == nil {
		return
	}
	w.tokens.Invalidate(sessionID)
}

// Stop drops every registry entry (wiring shutdown; the per-session
// shutdown invalidation also arrives via the mailboxes' hard-stop
// transitions).
func (w *Wired) Stop() {
	if w == nil || w.tokens == nil {
		return
	}
	w.tokens.InvalidateAll()
}

// mailboxState reads the live generation triple from the owning agent.
func (w *Wired) mailboxState(sessionID string) (agentcall.SessionAgentCall, mailbox.ActiveCallToken, bool, bool) {
	agent := w.agentFor(sessionID)
	if inspector, ok := agent.(agentTokenInspector); ok {
		return inspector.ActiveCallStateWithToken(sessionID)
	}
	return agentcall.SessionAgentCall{}, mailbox.ActiveCallToken{}, false, false
}

// agentForFromCoordinator derives the bridge's agent resolver from the
// app's lazy coordinator read, via the coordinator's public AgentFor choke
// point; nil-safe: an unreadable coordinator resolves nothing (fail
// closed).
func agentForFromCoordinator(coord func() agent.Coordinator) func(sessionID string) agentcall.SessionAgent {
	return func(sessionID string) agentcall.SessionAgent {
		if coord == nil {
			return nil
		}
		c := coord()
		if c == nil {
			return nil
		}
		forAgent, ok := c.(interface {
			AgentFor(sessionID string) agentcall.SessionAgent
		})
		if !ok {
			return nil
		}
		return forAgent.AgentFor(sessionID)
	}
}

// agentInjectDrainInstaller is the plan-2.3b consumer seam on the owning agent.
type agentInjectDrainInstaller interface {
	InstallWebInjectDrain(sessionID string, drain mailbox.WebInjectDrain)
}

// InstallInjectDrain arms the session's inject drain on the owning agent; it
// is idempotent. No resolvable agent means no drain, and an accepted intent
// is then released by the reconciliation.
func (w *Wired) InstallInjectDrain(sessionID string) {
	if w == nil || w.tokens == nil {
		return
	}
	if installer, ok := w.agentFor(sessionID).(agentInjectDrainInstaller); ok {
		installer.InstallWebInjectDrain(sessionID, w.drainWebInjects)
	}
}

// InjectIfCurrent validates the presented token for queue_send{mode: inject}:
// no cancel and no invalidation, the consumer's drain does the consume.
func (w *Wired) InjectIfCurrent(sessionID, targetToken string) (InterruptOutcome, error) {
	if _, _, ok := w.targetForSendIfCurrent(sessionID, targetToken); !ok {
		return InterruptStale, nil
	}
	return InterruptConfirmed, nil
}

// drainWebInjects consumes the accepted intents of the preparing generation.
// A fenced or already-taken intent is skipped, never spliced into this turn.
func (w *Wired) drainWebInjects(ctx context.Context, sessionID string, genID uint64) ([]message.Message, []func() error) {
	if w == nil || w.executor == nil || w.tokens == nil {
		return nil, nil
	}
	target, _, known := w.tokens.Issued(sessionID)
	if !known || target.Generation != genID {
		return nil, nil
	}
	rows, err := w.executor.PendingInjectIntents(ctx, sessionID)
	if err != nil {
		slog.Warn("Web queue inject drain: intent listing failed", "session_id", sessionID, "error", err)
		return nil, nil
	}
	live := func(token string) bool {
		_, _, ok := w.targetForSendIfCurrent(sessionID, token)
		return ok
	}
	var msgs []message.Message
	var confirms []func() error
	for _, row := range rows {
		msg, err := w.executor.ConsumeInject(ctx, sessionID, row.ID, target, live)
		switch {
		case err == nil:
			id := row.ID
			msgs = append(msgs, msg)
			confirms = append(confirms, func() error {
				confirmCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
				defer cancel()
				return w.executor.ConfirmInject(confirmCtx, sessionID, id)
			})
		case errors.Is(err, queueplan.ErrWebInjectFenced), errors.Is(err, queueplan.ErrWebInjectIntentGone):
		default:
			slog.Warn("Web queue inject drain: consume failed", "session_id", sessionID, "intent", row.ID, "error", err)
		}
	}
	return msgs, confirms
}

// injectLive answers the reconciliation whether an intent's generation can
// still consume or confirm it. A token of another boot is that process's to
// decide for as long as some process holds the session.
func (w *Wired) injectLive(sessionID string) func(string) bool {
	return func(token string) bool {
		target, ok := queueplan.ParseActiveTarget(token)
		if ok && w.tokens != nil && !strings.HasPrefix(target.BootID, w.tokens.BootID()+".") {
			return sessionlock.InspectSessionLock(w.dataDir(), sessionID, 20*time.Second).Live
		}
		_, _, current := w.targetForSendIfCurrent(sessionID, token)
		return current
	}
}
