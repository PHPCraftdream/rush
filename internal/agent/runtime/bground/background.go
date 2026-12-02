// Package bground owns the background-job completion production logic moved
// out of internal/agent/background_component.go: the BackgroundComponent
// bodies, the cohesive child-owned coordinator ports they consume, and the
// read-window/classification leaf machinery. The root package agent keeps
// the coordinatorBackgroundHost adapter (satisfying all three ports) and
// thin aliases/wrappers; import direction is child <- root only.
package bground

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"sync"
	"time"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchadapter/subagents"

	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchexec/batchdispatch"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/exec/sessionprompt"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/toolwrap"
	"github.com/PHPCraftdream/rush/internal/agent/tools"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/kit/sys/shell"
	"github.com/PHPCraftdream/rush/internal/kit/sys/shell/shellbg"
	"github.com/PHPCraftdream/rush/internal/session"
	sessionbatch "github.com/PHPCraftdream/rush/internal/session/batch/sessionbatch"
	coresession "github.com/PHPCraftdream/rush/internal/session/service"
	sessionnotice "github.com/PHPCraftdream/rush/internal/session/state/sessionnotice"
)

// backgroundHost is the narrow coordinator surface the moved background /
// bg-shell-cap bodies need (the wakeComponent pattern). The former single
// 22-member port is split into three cohesive child-owned ports (<=~12
// members each): WakePort for completion wakes and re-check scheduling,
// ShellPort for bg-shell persistence and the auto-resume cap, PolicyPort for
// the coordinator policy reads. Signatures that mentioned agent-root-only
// types are mapped to child-owned members: currentAgent().IsBusy/IsSessionBusy
// become AgentBusy/AgentSessionBusy, coordinatorBatchCutoverFacts() becomes
// LiveDelegationChildOf/PendingInclusiveDebt (sessionbatch types), arb()
// becomes PruneOverCap/OverCapCount, the root test seams and
// recheckDebtCheckBudget become callback/duration members supplied by the
// root adapter.
type WakePort interface {
	AdmitCallback(wg *sync.WaitGroup) (context.Context, bool)
	NotifyWG() *sync.WaitGroup
	NotifyCallbackHook() func(context.Context)
	WakeSession(ctx context.Context, sessionID string, fact bool) error
	NoteSubAgentChildRunEnded(sessionID string)
	AddToRecheckSet(sessionID string)
	ConsecutiveResume(sessionID string) int
	RecheckWakes() *sync.WaitGroup
	AgentBusy() bool
	AgentSessionBusy(sessionID string) bool
	Sessions() coresession.Service
	SubAgentDrivers() *toolwrap.Registry
}

type ShellPort interface {
	BgShellRowCancelled(sessionID, shellID string) bool
	BgArrivalLock(ctx context.Context) error
	BgArrivalUnlock()
	SessionNoticeStore() *session.SessionNoticeStore
	PersistentMode() bool
	AutonomyEnabled() bool
	ClaimAutoResumeSlot(sessionID string, rowID int64, eligible bool) bool
	ArrivalEnteredSeam() func(sessionID string)
	ArrivalInsertedSeam() func()
	PendingInclusiveDebt(ctx context.Context, sessionID string) (sessionbatch.BatchPendingDebt, error)
	PruneOverCap(sessionID string, notices []sessionnotice.PendingNoticeDebt)
	OverCapCount(sessionID string) int
}

type PolicyPort interface {
	CoordinatorIsNil() bool
	Cfg() *config.ConfigStore
	DebtCheckBudget() time.Duration
	LiveDelegationChildOf(ctx context.Context, parent, child string) (bool, error)
}

type BackgroundComponent struct {
	Wake   WakePort
	Shells ShellPort
	Policy PolicyPort
}

// notifyAsyncCompletion is the completion wake callback the batch delivery
// invokes: the delivery already committed its durable pending notice
// (a batch row or a session_notices row) --
// there is no text/NoticeKind left to build here (doc sec.3.3: the driver's
// pull reconstructs both from the row at pull time, agent_notice_pull.go).
// This is now just the non-blocking wake HINT (doc sec.3.4): submit a Drain
// call to the session's owning driver iff the committed row wants a Wake.
// See WakeSession's own doc for why a driver-owned child session's wake must
// never run on c.host.currentAgent() (task #1049).
func (c *BackgroundComponent) NotifyAsyncCompletion(completion batchdispatch.AsyncCompletion) {
	// No ctx tagging needed anymore: a Drain call's own constructor
	// (drainctl.NewDrainCall) unconditionally stamps AutoResumed/BackgroundJobNotice/
	// NoticeKind itself, and a Drain never creates a user message (empty
	// Prompt), so there is no Origin left for a caller-supplied ctx to
	// influence either.
	// Supervision progress is recorded when the notice moves into history
	// (agent_notice_pull.go), not here.
	ctx, ok := c.Wake.AdmitCallback(c.Wake.NotifyWG())
	if !ok {
		// The terminal fact is already durable; shutdown owes no new Wake.
		return
	}
	go func() {
		defer c.Wake.NotifyWG().Done()
		if c.Wake.NotifyCallbackHook() != nil {
			c.Wake.NotifyCallbackHook()(ctx)
		}
		// Re-check trigger (ii)/(iv): this goroutine IS the delivery that
		// the completed job woke -- either directly (mailbox was idle) or
		// merged into an already-live/queued generation (mailbox was busy).
		// Re-evaluate any delegation parked for this session once WakeSession
		// returns, so a release can never land in the window before the
		// wake's effect is visible. WakeSession itself already logs+persists
		// a visible marker on failure; there is nothing else to do with its
		// error here.
		defer c.Wake.NoteSubAgentChildRunEnded(completion.SessionID)
		if completion.Wake {
			_ = c.Wake.WakeSession(ctx, completion.SessionID, true)
		}
	}()
}

// Phase-4 step 4 (doc sec.3.5): ClaimAsyncCompletions/NextAsyncCompletion/
// HasPendingAsyncJobs and the in-memory ready queue they read are gone.
// `rush run`'s loop (internal/app/app_run_async.go) now claims/releases the
// external-driver marker directly via ClaimExternalDriver/ReleaseExternalDriver
// (coordinator_reaction_source.go) and re-derives its next turn from
// CLIScope against the DB, waiting on WaitForHint (with
// its bounded 5s fallback) instead of draining a memory queue.

// notifyBackgroundJobDone handles an SDK background shell's completion
// (doc sec.2: a completion with no batch root of its own). Step 3: the fact is
// persisted FIRST, durably, as a session_notices row (kind
// NoticeKindBGShellDone, wake=1 per the wake-policy table -- the row's own
// wake bit does not depend on session policy, only whether a TURN is forced
// right now does). AutoResumeOnJobDone decides ONLY that immediate-turn
// question for a session that is not a delegated child, exactly as today: on,
// a Drain call is submitted right away; off, the notice simply waits for the
// next natural turn/Drain to pull it (its wake=1 still counts then). A child
// whose delegation row runs is woken regardless (delegatedChildDriven).
func (c *BackgroundComponent) NotifyBackgroundJobDone(sessionID string, sh *shellbg.BackgroundShell) {
	// A shell batch_stop already cancelled (its row is terminal, the tool result
	// is its answer) produces no wake notice and takes no auto-resume slot: its
	// exit would otherwise read as "finished: exit 1" and wake the session a
	// second time. The completion hold still ends and the scope is re-checked.
	if c.Shells.BgShellRowCancelled(sessionID, sh.ID) {
		sh.MarkCompletionRecorded()
		c.Wake.NoteSubAgentChildRunEnded(sessionID)
		return
	}
	stdout, stderr, _, runErr := sh.GetOutput()
	summary := subagents.BackgroundJobSummary(sh.ID, sh.Command, stdout, stderr, shell.ExitCode(runErr), sh.Elapsed(), tools.TruncateOutput)

	// The wake notice and the slot decision are one step (persistBGShellCompletion);
	// the shell's own row is closed by the observer registered at claim time.
	claimed := c.PersistBGShellCompletion(sessionID, sh.ID, summary)
	// The notice is durable (or its insert failed and nothing more will be
	// written): the shell's completion hold ends here so the session's own
	// debt answers "is work owed", and only now do this callback's re-checks
	// run (R7B-1). The shell manager releases it on a panic or return too.
	sh.MarkCompletionRecorded()
	// A delegated child is driven by its delegation, not by the auto-resume
	// policy (R6B-1): the claim (web only, AutoResumeOnJobDone on, a free slot)
	// bounds a session's OWN chain of automatic turns. Refusing a child's wake
	// for it left the child's debt owed with nothing to launch it while the
	// parent's delegation waited. drainPermitted stays the single launch gate
	// (a running row allows the turn, a released child is refused there); a root
	// keeps the cap and the Policy.
	driven := false
	if !claimed {
		var err error
		if driven, err = c.DelegatedChildDriven(context.Background(), sessionID); err != nil {
			slog.Warn("bg-shell completion: delegation state unreadable", "session_id", sessionID, "err", err)
			if !driven {
				c.Wake.AddToRecheckSet(sessionID) // the 60s pass decides it
			}
		}
	}
	if claimed || driven {
		// Autonomous idle-resume: start (or, if busy, queue) a Drain call
		// over the just-persisted notice. The bound was spent by
		// ClaimAutoResumeSlot (reset by any human message); a driven child spends
		// no slot.
		slog.Info("Phase 4: resuming session on background job completion",
			"session_id", sessionID, "shell_id", sh.ID, "delegated_child", driven,
			"consecutive", c.Wake.ConsecutiveResume(sessionID))
		ctx := sessionprompt.WithBackgroundJobNotice(context.Background())
		// The slot was spent ONCE, synchronously, at admission (before the
		// wake's goroutine spawns), so a burst of near-simultaneous
		// completions is bounded deterministically: at most
		// maxConsecutiveAutoResumes completions per human message launch a
		// turn of their own. The launch decision of this wake does not
		// re-check the counter (R2B-16); a paced or refused launch keeps its
		// slot and submits nothing.
		c.Wake.RecheckWakes().Add(1) // waitRecheckWakes covers this detached wake too
		go func() {
			defer c.Wake.RecheckWakes().Done()
			// Re-check trigger (iii): a job owned by this session just
			// became terminal and this goroutine is the delivery it woke.
			// Re-evaluate any delegation parked for this session once
			// WakeSession returns, so the release cannot fire in the window
			// between "job done" and "child claimed its next turn".
			defer c.Wake.NoteSubAgentChildRunEnded(sessionID)
			_ = c.Wake.WakeSession(ctx, sessionID, true)
		}()
		return
	}

	// AutoResumeOnJobDone off (doc sec.3.4's session-policy table): the
	// notice is already durable and web-visible on the next pull; no turn
	// is forced here, matching today's behavior.
	c.Wake.NoteSubAgentChildRunEnded(sessionID)
}

func (c *BackgroundComponent) IsBusy() bool {
	return c.Wake.AgentBusy()
}

func (c *BackgroundComponent) IsSessionBusy(sessionID string) bool {
	return c.Wake.AgentSessionBusy(sessionID)
}

// delegatedChildDriven reports whether sessionID is a delegation's child that
// its delegation currently drives: a RUNNING async_jobs row names it as the
// child. The durable row decides (another process may own the delegation; this
// process's ledger and driver registry can be empty), so a released child, whose
// row is terminal, is not driven even while its driver is still registered.
// An unreadable row falls back to the driver registration, which only ever
// exists for a child, and reports the error: the launch decision that follows
// (WakeSession) is drainPermitted's, which refuses whatever the policy refuses.
func (c *BackgroundComponent) DelegatedChildDriven(ctx context.Context, sessionID string) (bool, error) {
	return subagents.DelegatedChildDriven(
		ctx,
		sessionID,
		func(ctx context.Context, sessionID string) (string, error) {
			if c.Wake.Sessions() == nil {
				return "", nil
			}
			sess, err := c.Wake.Sessions().Get(ctx, sessionID)
			if errors.Is(err, sql.ErrNoRows) {
				return "", nil
			}
			if err != nil {
				return "", err
			}
			return sess.ParentSessionID, nil
		},
		func(ctx context.Context, parent, child string) (bool, error) {
			return c.Policy.LiveDelegationChildOf(ctx, parent, child)
		},
		func(sessionID string) bool {
			_, registered := c.Wake.SubAgentDrivers().Get(sessionID)
			return registered
		},
	)
}

// persistBGShellCompletion records a finished background shell and takes (or
// refuses) its auto-resume slot as ONE step relative to the cap check (the
// arbiter cap rule): the check then never sees a row without its slot
// decision. The row's id is what an over-cap completion is remembered by. A
// failed write is logged and the slot decision is made anyway, as before, but
// with no row id: nothing exists to defer, so nothing is recorded as over-cap.
//
// This function writes only the wake channel -- a kind=bg_shell_done
// session_notices row, whose id is what the arbiter's over-cap set is keyed
// by -- and takes the slot decision on it. Fixtures without a bound notice
// store get no row (only the log); the pull drains whatever exists.
func (c *BackgroundComponent) PersistBGShellCompletion(sessionID, shellID, summary string) (claimed bool) {
	if seam := c.Shells.ArrivalEnteredSeam(); seam != nil {
		seam(sessionID)
	}
	_ = c.Shells.BgArrivalLock(context.Background()) // cannot fail: Background never ends
	defer c.Shells.BgArrivalUnlock()
	// B9-7: job_kill owns a cancelled shell's answer: under the same gate the
	// kill decided at, a callback that lost the race inserts nothing.
	if c.Shells.BgShellRowCancelled(sessionID, shellID) {
		return false
	}
	var rowID int64
	if store := c.Shells.SessionNoticeStore(); store != nil {
		c.PruneBGShellOverCap(sessionID)
		insertCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		id, err := store.InsertSessionNoticeReturningID(insertCtx, sessionID, session.NoticeKindBGShellDone, summary, true, "")
		cancel()
		if err != nil {
			slog.Error("failed to persist background-shell-done notice",
				"session_id", sessionID, "shell_id", shellID, "err", err)
		} else {
			rowID = id
		}
	}
	if seam := c.Shells.ArrivalInsertedSeam(); seam != nil {
		seam()
	}
	eligible := c.Shells.PersistentMode() && c.Shells.AutonomyEnabled()
	return c.Shells.ClaimAutoResumeSlot(sessionID, rowID, eligible)
}

// pruneBGShellOverCap is the best-effort prune at a completion's arrival (under
// bgArrival): an unreadable debt leaves the set as it is.
func (c *BackgroundComponent) PruneBGShellOverCap(sessionID string) {
	if c.BgShellOverCapCount(sessionID) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), c.Policy.DebtCheckBudget())
	defer cancel()
	rows, err := c.Shells.PendingInclusiveDebt(ctx, sessionID)
	if err != nil {
		return
	}
	c.Shells.PruneOverCap(sessionID, rows.Notices)
}

// bgShellOverCapCount returns how many over-cap completion rows sessionID
// currently remembers (since its last human message).
func (c *BackgroundComponent) BgShellOverCapCount(sessionID string) int {
	return c.Shells.OverCapCount(sessionID)
}

// notifyOnBackgroundJobDone mirrors buildTools' kill-switch default
// (coordinator_tools.go): a nil store/options or a nil pointer means enabled.
func (c *BackgroundComponent) NotifyOnBackgroundJobDone() bool {
	if c.Policy.CoordinatorIsNil() || c.Policy.Cfg() == nil {
		return true
	}
	opts := c.Policy.Cfg().Config().Options
	return opts == nil || opts.NotifyOnBackgroundJobDone == nil || *opts.NotifyOnBackgroundJobDone
}

// PinnedBatchRegistryIDs returns the distinct pinned batch registry
// identities carried by one call's tool slice: the inv.RegistryID of every
// *batchIngressTool built by the PINNED path (newBatchWorkToolBuild's
// non-deferred branch, bind == nil). Deferred (shared-default-toolset)
// wrappers carry an empty inv.RegistryID and own their construction
// per-dispatch, repairing a prune through holdPinned -- they never depended
// on the sender's build scope, so they are skipped.
func PinnedBatchRegistryIDs(list []fantasy.AgentTool) []string {
	ids := make([]string, 0, len(list))
	seen := make(map[string]struct{}, len(list))
	for _, tool := range list {
		ingress, ok := tool.(*toolwrap.BatchIngressTool)
		if !ok || ingress.Bind != nil || ingress.Inv.RegistryID() == "" {
			continue
		}
		if _, dup := seen[ingress.Inv.RegistryID()]; dup {
			continue
		}
		seen[ingress.Inv.RegistryID()] = struct{}{}
		ids = append(ids, ingress.Inv.RegistryID())
	}
	return ids
}
