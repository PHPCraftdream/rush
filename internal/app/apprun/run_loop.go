// The ExecuteRun event loop as a reusable single-turn phase, plus the
// reviewer pass that re-enters that phase on the Reviewer model after a
// clean --role smart run. The phase body (RunTurnPhase and the
// handleMessageEvent/drainMessageEvents/finish methods) is a verbatim
// extraction from the root app_run.go's executeRun — same order, same comments,
// with the per-invocation state it read as closures moved onto
// RunLoop — so a run that does not hit the reviewer-pass gate
// behaves exactly as before the split.

package apprun

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/PHPCraftdream/rush/internal/agent"
	"github.com/PHPCraftdream/rush/internal/app/apprun/review"
	"github.com/PHPCraftdream/rush/internal/kit/sync/pubsub"
	runq "github.com/PHPCraftdream/rush/internal/session/run/sessionrun"
	coresession "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/charmbracelet/x/ansi"
)

// loopCleanupTimeout is the child-local copy of the root cleanup budget
// (2s) used by usageBySession and the finish-phase best-effort writes.
const loopCleanupTimeout = 2 * time.Second

// ReviewerToolCalls counts the tool calls the REVIEW turn made itself: the
// ToolCall parts of assistant rows that come after the LAST user row
// carrying review.ReviewerPassMarker (the review prompt). Whatever the
// orchestrator's earlier turns called is deliberately excluded — a pass has
// to be earned by this turn's own reads, and the transcript is the only
// witness that can say it happened (§1.1, §5).
//
// msgs are read in list order: message.Service.List is a deterministic
// oldest-first total order ((created_at ASC, rowid ASC) in
// internal/db/sql/messages.sql). A copy is sorted by CreatedAt anyway, so a
// caller handing over rows from any other source still gets the
// chronologically LAST marker row, with the caller's own order breaking
// ties (SliceStable) instead of a second, arbitrary reordering.
func ReviewerToolCalls(msgs []message.Message) int {
	ordered := make([]message.Message, len(msgs))
	copy(ordered, msgs)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].CreatedAt < ordered[j].CreatedAt })

	markerAt := -1
	for i := range ordered {
		if ordered[i].Role != message.User {
			continue
		}
		if strings.Contains(messageText(ordered[i]), review.ReviewerPassMarker) {
			markerAt = i
		}
	}
	if markerAt < 0 {
		// No review turn in this transcript: nothing the reviewer itself
		// did, which is exactly the "unverified" answer.
		return 0
	}
	calls := 0
	for i := markerAt + 1; i < len(ordered); i++ {
		if ordered[i].Role != message.Assistant {
			continue
		}
		for _, p := range ordered[i].Parts {
			if _, ok := p.(message.ToolCall); ok {
				calls++
			}
		}
	}
	return calls
}

// usageBySession reads the session's per-message usage for the JSON
// envelope on its own cleanup budget: the finish phase's earlier reads share
// finalCtx and can spend it on a busy store, which left the envelope
// without usage.session.
func (s *RunLoop) usageBySession() (message.UsageReport, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(s.ctx), loopCleanupTimeout)
	defer cancel()
	return s.env.Messages().UsageBySession(ctx, s.sess.ID)
}

// RunLoop carries the state ExecuteRun's event loop reads, split
// into per-invocation fields (identical across both phases) and
// per-phase tracking fields (reset by ResetForReviewerPass). The struct
// exists so the select loop can run twice in one ExecuteRun call — once
// for the primary turn, once for the review turn — with the review
// turn's Finish() result becoming ExecuteRun's own return value.
type RunLoop struct {
	// Immutable for the whole invocation (both phases).
	env            RunEnv
	host           LoopHost
	sess           coresession.Session
	ctx            context.Context
	mode           RunMode
	captureResult  bool
	overrides      RunOverrides
	stdout, stderr io.Writer
	stderrTTY      bool
	progress       bool
	stopSpinner    func()
	runStart       time.Time
	tokensBefore   int64
	costBefore     float64
	// costBeforeKnown: the pre-run SubtreeSpent read succeeded; when false
	// the envelope and hook report a cost delta of 0, never the session's
	// whole historical spend (#1130).
	costBeforeKnown bool
	// hookExitReason points at ExecuteRun's local variable: finish()
	// writes it and ExecuteRun's ended_reason/on-finish-hook defers read
	// it after both phases are done, so the review turn's outcome wins by
	// running last.
	hookExitReason *string

	// Per-phase tracking state. ResetForReviewerPass zeroes these (plus a
	// fresh baselineIDs snapshot) between the primary and review turns.
	// canceledAfterCommit and the invocationToolCalls/invocationToolCallIDs
	// inventory are excluded: the first is read after the reset, the second
	// must span both phases (F8).
	baselineIDs      map[string]struct{}
	baselineKnown    bool
	messageEvents    <-chan pubsub.Event[message.Message]
	messageReadBytes map[string]int
	seenToolCalls    map[string]bool
	toolCallCounts   map[string]int
	finalText        string
	finalReason      string
	finalErrTitle    string
	finalErrDetails  string
	printed          bool
	// reconciliationDiagnostic is produced/consumed inside finish only.
	reconciliationDiagnostic string

	// canceledAfterCommit records that finish() treated a committed
	// success as the phase's outcome even though the parent context was
	// already canceled (the authoritativeTerminal suppression in
	// finish). The reviewer gate must not start a new phase for a run
	// whose parent canceled it, no matter how clean the committed
	// primary looks (R2-4, 2026-09-22 audit).
	canceledAfterCommit bool

	// invocationToolCalls is the run-wide tool-call inventory: it spans
	// BOTH phases (primary turn + review turn) and is deliberately NOT
	// reset by ResetForReviewerPass, so cost/duration/tool_calls keep
	// covering the whole invocation (F8, 2026-09-22 audit).
	// invocationToolCallIDs deduplicates by tool-call ID across phases.
	invocationToolCalls   map[string]int
	invocationToolCallIDs map[string]struct{}

	cachedTerminal       *TerminalReconciliation
	cachedTerminalCtx    context.Context
	cachedTerminalCancel context.CancelFunc

	// callResultRec is this phase's call-result recorder (R8-3): armed
	// fresh at the top of RunTurnPhase, carried on the ctx the turn
	// goroutine runs under, and read back by both reconcileTerminalMessage
	// call sites to scope reconciliation to THIS phase's own runInternal
	// invocation instead of any newer, not-in-baseline row.
	callResultRec *agent.CallResultRecorder
	eventOwner    *agent.CallResultRecorder
}

// RunTurnPhase runs one "snapshot baseline → subscribe (if needed) →
// startTurn → select-loop → finish" cycle — the whole body ExecuteRun
// used to inline — and returns its finish() result. Extracted verbatim so
// ExecuteRun can run it twice: once for the primary turn and, when the
// reviewer pass fires, once more for the review turn.
func (s *RunLoop) RunTurnPhase(prompt string, runFn turnRunFunc) (*review.RunResult, error) {
	done := make(chan review.AgentTurnResponse, 1)
	// R8-3: a fresh recorder per phase -- the primary turn and the review
	// turn are separate runInternal invocations, each with its own result
	// identity.
	s.callResultRec = agent.NewCallResultRecorder()
	s.eventOwner = s.callResultRec
	startTurn := func() {
		if ExecuteRunBeforeTurnLaunchSeam != nil {
			ExecuteRunBeforeTurnLaunchSeam()
		}
		go review.RunAgentTurnRecovered(agent.WithCallResultRecorder(s.ctx, s.callResultRec), s.sess.ID, prompt, runFn, done)
	}
	// Snapshot the pre-turn messages and subscribe before launching the
	// turn. The message broker is live-only; a fast provider can publish
	// and finish before a later subscriber exists. The second (reviewer)
	// phase re-snapshots the baseline via ResetForReviewerPass and reuses
	// the first phase's subscription: it is still open — the run's ctx has
	// not been canceled between phases — and the re-fenced baselineIDs
	// mean only the review turn's own messages read as new.
	s.baselineIDs = make(map[string]struct{})
	s.baselineKnown = true
	if existing, listErr := s.env.Messages().List(s.ctx, s.sess.ID); listErr != nil {
		s.baselineKnown = false
		slog.Warn("run: failed to snapshot pre-run messages; terminal reconciliation will use live events", "session", s.sess.ID, "err", listErr)
	} else {
		for _, msg := range existing {
			s.baselineIDs[msg.ID] = struct{}{}
		}
	}
	if s.messageEvents == nil {
		s.messageEvents = s.env.Messages().Subscribe(s.ctx)
	}
	// The old inline code created these maps before the select loop ran;
	// they must exist before the turn goroutine is launched.
	s.messageReadBytes = make(map[string]int)
	s.seenToolCalls = make(map[string]bool)
	s.toolCallCounts = make(map[string]int)
	startTurn()
	drainDone := make(chan DrainCompletion, 1)

	for {
		if s.progress && s.stderrTTY {
			// HACK: Reinitialize the terminal progress bar on every iteration
			// so it doesn't get hidden by the terminal due to inactivity.
			_, _ = fmt.Fprintf(s.stderr, ansi.SetIndeterminateProgressBar)
		}

		select {
		case result := <-done:
			if ExecuteRunDoneCaseSeam != nil {
				ExecuteRunDoneCaseSeam()
			}
			s.callResultRec.Seal()
			if err := s.drainMessageEvents(); err != nil {
				return nil, err
			}
			if result.Queued {
				return s.finish(&review.RunQueuedError{SessionID: s.sess.ID})
			}
			runErr := result.Err
			isCanceled := runErr != nil && (errors.Is(runErr, context.Canceled) || errors.Is(runErr, agent.ErrRequestCancelled))

			// P0-1 fix (task #421): a cross-process interrupt landing on a
			// busy session (rush sessions inject --interrupt) cancels the
			// in-flight generation and durably enqueues its replacement
			// (handleInterruptTick), deliberately WITHOUT a live mailbox
			// handoff — the durable run_queue row is the only remaining
			// owner (see mailbox.go's FromDurableQueue guard). Without this,
			// that row sits pending until the background RunQueuePump's
			// next tick (3s in production) happens to fire before this
			// process exits — a race this short-lived process routinely
			// loses, since the rest of this select fires within
			// milliseconds of the cancellation. DrainSessionNow runs any
			// such pending continuation to completion, in THIS process,
			// before the envelope is built from what would otherwise be a
			// stale, cancelled-generation result.
			//
			// isCanceled gates this deliberately: DrainSessionNow itself is
			// a no-op (DrainNoWork) when nothing is pending, so a plain
			// user/--timeout cancellation with no durable continuation is
			// unaffected — the drainDone case below restores the ORIGINAL
			// runErr in that case, rather than fabricating a success.
			//
			// Runs in its OWN goroutine (see drainDone's doc above for why
			// synchronous-in-place doesn't work) — this select loop keeps
			// servicing messageEvents (and ctx.Done()) the whole time.
			if isCanceled && s.env.Pump() != nil {
				originalOwner := s.eventOwner
				recorder := agent.NewCallResultRecorder()
				assistantIDs := make(map[string]struct{})
				var terminalAssistantID string
				var assistantIDsMu sync.Mutex
				captureAssistantID := func(id string) {
					if id == "" {
						return
					}
					if _, existed := s.baselineIDs[id]; existed {
						return
					}
					assistantIDsMu.Lock()
					assistantIDs[id] = struct{}{}
					terminalAssistantID = id
					recorder.RecordConfirmed(id)
					assistantIDsMu.Unlock()
				}
				s.eventOwner = recorder
				go func(originalErr error, recorder *agent.CallResultRecorder, originalOwner *agent.CallResultRecorder) {
					drainCtx := runq.WithDrainAssistantIdentity(s.ctx, func(ids map[string]struct{}, terminalID string) {
						confirmedTerminal := RecordDrainAssistantIDs(&assistantIDsMu, recorder, assistantIDs, s.baselineIDs, ids, terminalID)
						assistantIDsMu.Lock()
						terminalAssistantID = confirmedTerminal
						assistantIDsMu.Unlock()
					})
					drainCtx = runq.WithDrainAssistantIdentityLive(drainCtx, captureAssistantID)
					result, drainErr := s.env.Pump().DrainSessionNow(drainCtx, s.sess.ID)
					assistantIDsMu.Lock()
					confirmedIDs := CloneAssistantIDSet(assistantIDs)
					confirmedTerminalID := terminalAssistantID
					assistantIDsMu.Unlock()
					drainDone <- DrainCompletion{Result: result, Err: review.DrainOutcomeError(s.sess.ID, result, drainErr, originalErr), Recorder: recorder, OriginalOwner: originalOwner, AssistantIDs: confirmedIDs, TerminalAssistantID: confirmedTerminalID}
				}(runErr, recorder, originalOwner)
				continue
			}

			return s.finish(runErr)

		case completion := <-drainDone:
			// R8-3's ownID scoping only covers a message THIS phase's own
			// runInternal invocation produced. A drained continuation
			// (DrainSessionNow, task #421/P0-1) executes through the
			// durable queue pump's own separate ctx chain, so it never
			// reports into s.callResultRec -- the ID captured there
			// belongs to the ORIGINAL, now-superseded attempt. Reset to a
			// fresh (empty) recorder so reconciliation falls back to its
			// pre-R8-3 baseline-only scan, exactly what the original P0-1
			// fix relies on to find the drained continuation's own
			// committed row.
			s.adoptDrainIdentity(completion)
			return s.finish(completion.Err)

		case event, ok := <-s.messageEvents:
			if !ok {
				s.messageEvents = nil
				if MessageEventsClosedSeam != nil {
					MessageEventsClosedSeam()
				}
				continue
			}
			if err := s.handleMessageEvent(event); err != nil {
				return nil, err
			}
		case <-s.ctx.Done():
			probeCtx, probeCancel := context.WithTimeout(context.WithoutCancel(s.ctx), loopCleanupTimeout)
			reconciled, reconcileErr := s.host.ReconcileTerminalMessage(probeCtx, s.sess.ID, s.baselineIDs, s.baselineKnown, s.runStart, s.callResultRec.Resolve(), s.callResultRec.IDs())
			if reconcileErr == nil {
				s.cachedTerminal = &reconciled
				s.cachedTerminalCtx = probeCtx
				s.cachedTerminalCancel = probeCancel
				return s.finish(s.ctx.Err())
			}
			probeCancel()
			// Cancellation and the buffered turn result can become ready in
			// either order. Prefer the committed result when it is already
			// available so final reconciliation still runs.
			select {
			case result := <-done:
				s.callResultRec.Seal()
				if err := s.drainMessageEvents(); err != nil {
					return nil, err
				}
				if result.Queued {
					return s.finish(&review.RunQueuedError{SessionID: s.sess.ID})
				}
				if result.Err != nil && (errors.Is(result.Err, context.Canceled) || errors.Is(result.Err, agent.ErrRequestCancelled)) && s.env.Pump() != nil {
					originalOwner := s.eventOwner
					recorder := agent.NewCallResultRecorder()
					assistantIDs := make(map[string]struct{})
					var terminalAssistantID string
					var assistantIDsMu sync.Mutex
					captureAssistantID := func(id string) {
						if id == "" {
							return
						}
						if _, existed := s.baselineIDs[id]; existed {
							return
						}
						assistantIDsMu.Lock()
						assistantIDs[id] = struct{}{}
						terminalAssistantID = id
						recorder.RecordConfirmed(id)
						assistantIDsMu.Unlock()
					}
					s.eventOwner = recorder
					go func(originalErr error, recorder *agent.CallResultRecorder, originalOwner *agent.CallResultRecorder) {
						drainCtx := runq.WithDrainAssistantIdentity(s.ctx, func(ids map[string]struct{}, terminalID string) {
							confirmedTerminal := RecordDrainAssistantIDs(&assistantIDsMu, recorder, assistantIDs, s.baselineIDs, ids, terminalID)
							assistantIDsMu.Lock()
							terminalAssistantID = confirmedTerminal
							assistantIDsMu.Unlock()
						})
						drainCtx = runq.WithDrainAssistantIdentityLive(drainCtx, captureAssistantID)
						queuedResult, drainErr := s.env.Pump().DrainSessionNow(drainCtx, s.sess.ID)
						assistantIDsMu.Lock()
						confirmedIDs := CloneAssistantIDSet(assistantIDs)
						confirmedTerminalID := terminalAssistantID
						assistantIDsMu.Unlock()
						drainDone <- DrainCompletion{Result: queuedResult, Err: review.DrainOutcomeError(s.sess.ID, queuedResult, drainErr, originalErr), Recorder: recorder, OriginalOwner: originalOwner, AssistantIDs: confirmedIDs, TerminalAssistantID: confirmedTerminalID}
					}(result.Err, recorder, originalOwner)
					continue
				}
				return s.finish(result.Err)
			default:
				s.stopSpinner()
				*s.hookExitReason = "cancelled"
				return nil, s.ctx.Err()
			}
		}
	}
}

// handleMessageEvent folds one published assistant message into the
// per-phase tracking state and the streaming output modes.
func (s *RunLoop) handleMessageEvent(event pubsub.Event[message.Message]) error {
	msg := event.Payload
	if msg.SessionID != s.sess.ID || msg.Role != message.Assistant || len(msg.Parts) == 0 || !s.eventOwner.Owns(msg.ID) {
		return nil
	}
	s.stopSpinner()
	// Tool-call names always go to stderr - one short line per new call.
	for _, p := range msg.Parts {
		if tc, ok := p.(message.ToolCall); ok && tc.Name != "" && !s.seenToolCalls[tc.ID] {
			s.seenToolCalls[tc.ID] = true
			s.toolCallCounts[tc.Name]++
			prefix := ""
			if s.stderrTTY {
				prefix = "\r" + ansi.EraseEntireLine
			}
			fmt.Fprintf(s.stderr, prefix+"▶ %s\n", tc.Name)
		}
	}

	// Live events drive progress and streaming. The persisted row below
	// is authoritative for the terminal envelope.
	if msg.IsFinished() {
		s.finalText = msg.FullText()
		for _, p := range msg.Parts {
			if f, ok := p.(message.Finish); ok {
				s.finalReason = string(f.Reason)
				s.finalErrTitle = f.Message
				s.finalErrDetails = f.Details
				if agent.IsInTurnGuardStop(f.Message) {
					// The guard's stop is neither an error nor a cancellation,
					// so nothing else would say it on stderr: one line per
					// finished message (#1149, step 3). The details stay in the
					// finish message itself and in the envelope warning.
					fmt.Fprintf(s.stderr, "rush run: in-turn progress guard stopped this turn (%s)\n", f.Message)
				}
				break
			}
		}
	}

	switch s.mode {
	case RunModeJSON:
		// Suppress per-message stdout; the summary is printed below.
	case RunModeTerse:
		// R5-3 (2026-09-22 audit): nothing is published per message.
		// Publishing here put the primary's text on stdout before the
		// reviewer gate decided, so an auto-reviewed run emitted
		// "PRIMARYREVIEW\n" concatenated. FlushTerseOutput prints the
		// single selected final result once, after the gate.
	case RunModeStream:
		content := msg.FullText()
		readBytes := s.messageReadBytes[msg.ID]
		if len(content) < readBytes {
			slog.Error("Non-interactive: message content is shorter than read bytes", "message_length", len(content), "read_bytes", readBytes)
			return fmt.Errorf("message content is shorter than read bytes: %d < %d", len(content), readBytes)
		}
		part := content[readBytes:]
		if readBytes == 0 {
			part = strings.TrimLeft(part, " \t")
		}
		if s.printed || strings.TrimSpace(part) != "" {
			s.printed = true
			fmt.Fprint(s.stdout, part)
		}
		s.messageReadBytes[msg.ID] = len(content)
	}
	return nil
}

func (s *RunLoop) drainMessageEvents() error {
	for s.messageEvents != nil {
		select {
		case event, ok := <-s.messageEvents:
			if !ok {
				s.messageEvents = nil
				if MessageEventsClosedSeam != nil {
					MessageEventsClosedSeam()
				}
				continue
			}
			if err := s.handleMessageEvent(event); err != nil {
				return err
			}
		default:
			return nil
		}
	}
	return nil
}

// mergeReconciledToolCalls folds one phase's reconciled tool inventory
// into the run-wide accounting (F8, 2026-09-22 audit). finish used to
// REPLACE toolCallCounts with the current phase's reconciled counts, so
// after ResetForReviewerPass zeroed them the final envelope's tool_calls
// covered the review turn alone and the primary phase's calls
// disappeared — including from the sub-agent reduction warning. Calls
// with an ID are deduplicated across phases; ID-less calls cannot be
// keyed and are added as reported.
func (s *RunLoop) mergeReconciledToolCalls(reconciled TerminalReconciliation) {
	s.ensureInvocationToolInventory()
	for id, name := range reconciled.ToolCallByID {
		if _, dup := s.invocationToolCallIDs[id]; dup {
			continue
		}
		s.invocationToolCallIDs[id] = struct{}{}
		s.invocationToolCalls[name]++
	}
	for name, count := range reconciled.ToolCallsNoID {
		s.invocationToolCalls[name] += count
	}
	s.toolCallCounts = s.invocationToolCalls
}

// foldLiveToolCallCounts is the reconcile-failure fallback: the phase's
// live-event counts (already ID-deduplicated within the phase by
// handleMessageEvent) join the run-wide inventory so a failed lookup in
// one phase does not erase the other phase's calls. Aggregated counts
// cannot be ID-deduplicated across phases; that residual belongs to the
// degraded path the reconciliation diagnostic already warns about.
//
// Always ends with toolCallCounts aliasing the run-wide inventory, even
// when THIS phase contributed nothing (F8 residual, 2026-09-22 round-9
// audit): an early return here for the empty case used to skip that
// aliasing step too, so a reviewer refused before its own first assistant
// row — reconciliation then fails outright, since ResetForReviewerPass's
// baseline already fences out every primary-phase row — left
// toolCallCounts pointing at the (still-empty, freshly reset) per-phase
// map forever, wiping the primary phase's already-reconciled inventory
// out of the final envelope instead of merely adding nothing to it.
func (s *RunLoop) foldLiveToolCallCounts() {
	s.ensureInvocationToolInventory()
	for name, count := range s.toolCallCounts {
		s.invocationToolCalls[name] += count
	}
	s.toolCallCounts = s.invocationToolCalls
}

func (s *RunLoop) ensureInvocationToolInventory() {
	if s.invocationToolCalls == nil {
		s.invocationToolCalls = make(map[string]int)
	}
	if s.invocationToolCallIDs == nil {
		s.invocationToolCallIDs = make(map[string]struct{})
	}
}

// FlushTerseOutput prints the run's buffered terse output exactly once,
// after ExecuteRun has selected the single final result: the primary's
// own for a run without the reviewer pass, the review turn's conclusion
// otherwise. Publishing per finished message instead put the primary's
// text on stdout before the gate decided, so an auto-reviewed run
// emitted "PRIMARYREVIEW\n" concatenated (R5-3, 2026-09-22 audit).
// finalText is the selected final text — authoritative reconciliation,
// continuation-chain combination and the queued-outcome clear have all
// already been applied by finish().
func (s *RunLoop) FlushTerseOutput() {
	if s.mode != RunModeTerse {
		return
	}
	fmt.Fprint(s.stdout, strings.TrimLeft(s.finalText, " \t\n"))
}

// messageText is a message's plain text — used to recognise the review
// prompt marker inside a user row without pulling in the whole part zoo.
func messageText(msg message.Message) string {
	var b strings.Builder
	for _, p := range msg.Parts {
		if t, ok := p.(message.TextContent); ok {
			b.WriteString(t.Text)
		}
	}
	return b.String()
}

// C7 (design §3.8): the child-owned construction and phase API. Root
// executeRun can no longer build the struct by private-field literal or
// read private phase state once the loop lives here, so the same commit
// that moves the struct introduces this API and retargets every root
// caller.

// RunConstruction carries the RunLoop's immutable per-invocation fields
// 1:1 with the former root private-field literal. The trailing optional
// fields exist for the moved/rewritten tests that must seed per-phase
// state directly (r12_1, round13); production leaves them zero.
type RunConstruction struct {
	Env             RunEnv
	Host            LoopHost
	Sess            coresession.Session
	Ctx             context.Context
	Mode            RunMode
	CaptureResult   bool
	Overrides       RunOverrides
	Stdout, Stderr  io.Writer
	StderrTTY       bool
	Progress        bool
	StopSpinner     func()
	RunStart        time.Time
	TokensBefore    int64
	CostBefore      float64
	CostBeforeKnown bool
	HookExitReason  *string

	// Test-only per-phase seeds (design §3.8: the member set is extended
	// 1:1 with the full former literal field list, and the moved tests
	// construct the extended literal).
	BaselineIDs           map[string]struct{}
	BaselineKnown         bool
	ToolCallCounts        map[string]int
	SeenToolCalls         map[string]bool
	MessageReadBytes      map[string]int
	FinalReason           string
	FinalText             string
	InvocationToolCalls   map[string]int
	InvocationToolCallIDs map[string]struct{}
	CallResultRec         *agent.CallResultRecorder
	EventOwner            *agent.CallResultRecorder
}

// NewRunLoop builds a RunLoop from c.
func NewRunLoop(c RunConstruction) *RunLoop {
	return &RunLoop{
		env:                   c.Env,
		host:                  c.Host,
		sess:                  c.Sess,
		ctx:                   c.Ctx,
		mode:                  c.Mode,
		captureResult:         c.CaptureResult,
		overrides:             c.Overrides,
		stdout:                c.Stdout,
		stderr:                c.Stderr,
		stderrTTY:             c.StderrTTY,
		progress:              c.Progress,
		stopSpinner:           c.StopSpinner,
		runStart:              c.RunStart,
		tokensBefore:          c.TokensBefore,
		costBefore:            c.CostBefore,
		costBeforeKnown:       c.CostBeforeKnown,
		hookExitReason:        c.HookExitReason,
		baselineIDs:           c.BaselineIDs,
		baselineKnown:         c.BaselineKnown,
		toolCallCounts:        c.ToolCallCounts,
		seenToolCalls:         c.SeenToolCalls,
		messageReadBytes:      c.MessageReadBytes,
		finalReason:           c.FinalReason,
		finalText:             c.FinalText,
		invocationToolCalls:   c.InvocationToolCalls,
		invocationToolCallIDs: c.InvocationToolCallIDs,
		callResultRec:         c.CallResultRec,
		eventOwner:            c.EventOwner,
	}
}

// RunPhaseSnapshot is a by-value copy of the loop's reviewer-gate phase
// state at call time.
type RunPhaseSnapshot struct {
	FinalText           string
	CanceledAfterCommit bool
}

// PhaseSnapshot copies finalText/canceledAfterCommit by value at call
// time; root code re-calls it after every SetFinalText write — the
// snapshot is never cached across a write (design §3.8).
func (l *RunLoop) PhaseSnapshot() RunPhaseSnapshot {
	return RunPhaseSnapshot{FinalText: l.finalText, CanceledAfterCommit: l.canceledAfterCommit}
}

// CtxErr is the loop context's error (the old loop.ctx.Err() read).
func (l *RunLoop) CtxErr() error {
	return l.ctx.Err()
}

// SetFinalText writes the loop's final text (the old loop.finalText =
// ... in-place write).
func (l *RunLoop) SetFinalText(text string) {
	l.finalText = text
}

// Finish runs final envelope finalization and returns its result.
func (l *RunLoop) Finish(runErr error) (*review.RunResult, error) {
	return l.finish(runErr)
}
