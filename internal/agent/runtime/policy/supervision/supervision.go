// Supervision: wake the root session after chat silence while its scope
// still has open work (design doc docs/plans/2026-09-27-async-structured-
// concurrency.md §7, wake-tools-contract.md §5.1/§5.2/§6/§7, operator
// decision 2026-09-27 item 5).
//
// Deliberately NOT a counted unit of work: a supervision timer never appears
// in any live-work read, so it can never keep a scope predicate from
// reporting "no open work" -- rush run still exits the instant its OTHER
// work drains, and the timer is simply abandoned when the process exits
// (Go does not wait for stray goroutines).
//
// The single per-process timer goroutine is the shared timeoutService
// (timeout_service.go) -- this file never starts a second worker or a
// goroutine per session. The registry and the service hang off the
// coordinator (the deleted workLedger's retained halves, rehomed).

package supervision

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/PHPCraftdream/rush/internal/agent/runtime/contract/agentcall"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/exec/watchdog"
	"github.com/PHPCraftdream/rush/internal/session"
)

// Defaults for Config. MaxInterval/
// MaxNoProgress are implementation constants, not configurable
// (only enable/disable and the initial interval are, per the task's
// requirements) -- the design doc's own example numbers (5 -> 10 -> 20 min,
// cap 60; a bound on consecutive no-progress ticks) rather than a value with
// an established operational history worth exposing.
const (
	// DefaultInterval is the built-in initial supervision interval.
	DefaultInterval = 5 * time.Minute
	// MaxInterval caps the no-progress backoff growth.
	MaxInterval = 60 * time.Minute
	// MaxNoProgress bounds consecutive no-progress ticks before a pause.
	MaxNoProgress = 6
	// MinIntervalFloor guards against a pathological zero/negative override.
	MinIntervalFloor = time.Second
)

// Config is one root session's effective supervision policy,
// resolved once per noteWorkStarted/recordProgress call from config +
// per-call CallOptions (coordinator.resolveSupervisionConfig).
type Config struct {
	Enabled       bool
	Interval      time.Duration
	MaxInterval   time.Duration
	MaxNoProgress int
}

// DefaultConfig returns the built-in policy: on, 5-minute
// interval, doubling to a 60-minute cap, pausing after 6 consecutive
// no-progress ticks.
func DefaultConfig() Config {
	return Config{
		Enabled:       true,
		Interval:      defaultInterval(),
		MaxInterval:   MaxInterval,
		MaxNoProgress: MaxNoProgress,
	}
}

// resolveConfig merges config.Options (process-wide default) with
// ctx's CallOptions (this run's override, `rush run --no-supervision`/
// `--supervision-interval`). CallOptions wins when present, matching every
// other per-call override in this file (AllowPeakHours, DisableSubAgents, …).
func (sr *Registry) ResolveConfig(ctx context.Context, host Ports) Config {
	cfg := DefaultConfig()
	if cfgStore := host.ConfigStore(); cfgStore != nil {
		if opts := cfgStore.Config().Options; opts != nil {
			if opts.SupervisionEnabled != nil {
				cfg.Enabled = *opts.SupervisionEnabled
			}
			if opts.SupervisionIntervalMinutes > 0 {
				cfg.Interval = time.Duration(opts.SupervisionIntervalMinutes) * time.Minute
			}
		}
	}
	if callOpts := agentcall.CallOptionsFrom(ctx); callOpts != nil {
		if callOpts.SupervisionDisabled {
			cfg.Enabled = false
		}
		if callOpts.SupervisionInterval > MinIntervalFloor {
			cfg.Interval = callOpts.SupervisionInterval
		}
	}
	if cfg.Interval < MinIntervalFloor {
		cfg.Interval = defaultInterval()
	}
	return cfg
}

// state is one root session's live countdown/backoff state.
// generation guards every armed heap entry (timeoutEntry) the same way
// toolwrap.Driver.Generation guards a driver record: a stale fire for
// a generation this state has since moved past is a silent no-op, never a
// second, duplicate tick.
type state struct {
	rootSessionID string
	cfg           Config
	generation    uint64
	interval      time.Duration // current (grows on no-progress ticks, resets to cfg.Interval on progress)
	tickCount     int           // consecutive no-progress ticks delivered since the last progress reset
	paused        bool          // true once tickCount reaches cfg.MaxNoProgress; cleared only by recordProgress
	// flaggedOnce is retained state shape (the legacy silence escalation's
	// memory); nothing writes it in the batch world -- the escalation is
	// gone with the ledger output buffers. Cleared by recordProgress (and
	// noteWorkStarted's resume branch).
	flaggedOnce map[string]bool
}

// Registry maps root session id -> its live supervision state.
// Bounded by construction, not by an eviction policy: an entry exists only
// while its session has open work (created by NoteWorkStarted, removed by
// ClearIfPresent the instant the scope drains, or by cancelSession
// below) -- there is no per-process cap to enforce because the set can never
// grow past "sessions with open async work right now", already bounded by
// the cap on non-terminal async jobs elsewhere (work_ledger_cap.go, ASYNC-12).
type Registry struct {
	mu      sync.Mutex
	byRoot  map[string]*state
	nextGen uint64
}

func NewRegistry() *Registry {
	return &Registry{byRoot: make(map[string]*state)}
}

// NoteWorkStarted arms (or, if paused, resumes) sessionID's supervision timer
// when new open work appears. A session that is CURRENTLY a registered
// delegation driver's child (the driver registry) is never supervised here --
// only the root is (design doc §7: "будится только корень"); a delegated
// child cannot itself be running a bash/run_command call before its driver
// is registered (runSubAgent registers before dispatching the child's first
// turn), so this check is never racing the child's own first Start call.
// Called from the batch delivery's started boundary (the deleted asyncTool
// the arming never holds any other owner lock (the registry's own
// lock-ordering note: its mutex is always taken sequentially, never nested,
// with any delivery lock).
func (sr *Registry) NoteWorkStarted(ctx context.Context, sessionID string, host Ports) {
	if sr == nil || sessionID == "" {
		return
	}
	if _, isDelegatedChild := host.LookupDriver(sessionID); isDelegatedChild {
		return
	}
	cfg := sr.ResolveConfig(ctx, host)
	if !cfg.Enabled {
		return
	}
	sr.mu.Lock()
	st, ok := sr.byRoot[sessionID]
	switch {
	case !ok:
		st = &state{rootSessionID: sessionID, cfg: cfg, interval: cfg.Interval}
		sr.byRoot[sessionID] = st
	case st.paused:
		// New work while paused counts as progress: resume fresh instead of
		// leaving the session silently unsupervised forever.
		st.cfg = cfg
		st.interval = cfg.Interval
		st.tickCount = 0
		st.paused = false
		st.flaggedOnce = nil
	default:
		// Already counting down; a second job starting mid-countdown does
		// not need a fresh deadline of its own.
		sr.mu.Unlock()
		return
	}
	sr.nextGen++
	st.generation = sr.nextGen
	gen := st.generation
	deadline := time.Now().Add(st.interval)
	sr.mu.Unlock()
	host.ArmSupervisionDeadline(deadline, func() { host.HandleSupervisionDeadline(sessionID, gen) })
}

// RecordProgress resets sessionID's backoff to its base interval and clears
// the no-progress/paused counters: a real completion (job/sub-agent/timeout
// notice) is "progress" regardless of how many no-progress ticks preceded
// it. Called from pullPendingNotices (drain_call_component.go) when a notice
// moves into history, for every notice EXCEPT supervision's own
// (sessionprompt.NoticeKindSupervision) -- see that call site's comment for why the tick's
// own resulting turn must not reset the very backoff it just grew.
func (sr *Registry) RecordProgress(sessionID string, host Ports) {
	if sr == nil || sessionID == "" {
		return
	}
	sr.mu.Lock()
	st, ok := sr.byRoot[sessionID]
	if !ok {
		sr.mu.Unlock()
		return
	}
	st.interval = st.cfg.Interval
	st.tickCount = 0
	st.paused = false
	st.flaggedOnce = nil
	sr.nextGen++
	st.generation = sr.nextGen
	gen := st.generation
	deadline := time.Now().Add(st.interval)
	sr.mu.Unlock()
	host.ArmSupervisionDeadline(deadline, func() { host.HandleSupervisionDeadline(sessionID, gen) })
}

// PushDeadlineOnTurnEnd re-arms sessionID's CURRENT (possibly already grown)
// interval from now, without touching interval size, tickCount or paused.
// Called from sessionAgent.afterTurn (drain_attempt.go) after every turn
// that reached the provider (a Drain that never did -- opening a tab -- must
// not reset the root's silence timer): the universal "a turn on this session
// just ended" trigger -- this is
// what implements "any new message in the root's chat resets the countdown"
// for a plain user/model turn that involves no async-job notice at all,
// without letting a supervision TICK's own resulting turn silently reset the
// backoff it just grew (that would defeat consecutive-no-progress growth
// entirely, since every tick that wakes an idle root produces exactly such a
// turn). A no-op while paused: only RecordProgress resumes a paused session.
func (sr *Registry) PushDeadlineOnTurnEnd(sessionID string, host Ports) {
	if sr == nil || sessionID == "" {
		return
	}
	sr.mu.Lock()
	st, ok := sr.byRoot[sessionID]
	if !ok || st.paused {
		sr.mu.Unlock()
		return
	}
	sr.nextGen++
	st.generation = sr.nextGen
	gen := st.generation
	deadline := time.Now().Add(st.interval)
	sr.mu.Unlock()
	host.ArmSupervisionDeadline(deadline, func() { host.HandleSupervisionDeadline(sessionID, gen) })
}

// ClearIfPresent removes sessionID's supervision state entirely.
// Called from deliverLocked the instant a session's job map empties (scope
// closed, §2.3) and from cancelSession (session-level cancel, the closest
// existing proxy this codebase has for "give up on this session's work" --
// see this function's own doc for the known gap around a bare session
// delete with no prior cancel). A stale heap entry for the removed
// generation simply finds byRoot[sessionID] absent when it fires and no-ops.
func (sr *Registry) ClearIfPresent(sessionID string) {
	if sr == nil {
		return
	}
	sr.mu.Lock()
	delete(sr.byRoot, sessionID)
	sr.mu.Unlock()
}

// WorkOpen is the scope-open input of the supervision deadline:
// batch live work (own roots plus delegation descendants). Unknown reads
// fail open (work treated as open).
func (sr *Registry) WorkOpen(sessionID string, host Ports) bool {
	own, desc, err := host.BatchCutoverFacts().LiveWorkSummary(context.Background(), sessionID)
	if err != nil {
		return true
	}
	return own > 0 || desc > 0
}

// HandleDeadline is the timeoutService fire callback for
// sessionID's armed generation. It re-checks everything under
// Registry.mu / the agent mailbox before acting
// (the same "lazy recheck, stale fire is a no-op" discipline
// work_ledger_timeout.go's handleTimeout already documents for asyncJob
// deadlines): a generation mismatch, no open work, or a live turn all make
// this a no-op rather than a wrong tick.
func (sr *Registry) HandleDeadline(rootSessionID string, generation uint64, host Ports, wake func(context.Context, string, bool) error) {
	if sr == nil {
		return
	}

	sr.mu.Lock()
	st, ok := sr.byRoot[rootSessionID]
	stale := !ok || st.generation != generation || st.paused
	sr.mu.Unlock()
	if stale {
		return
	}

	// Only while the root's scope has open work (§2.2's open(S), already
	// computed by l.running -- a supervision entry is never itself part of
	// that computation, see this file's doc). No open work means the scope
	// closed since this deadline was armed; drop the state instead of
	// waiting for deliverLocked to have caught it first (belt and braces --
	// the two can race harmlessly, both converge on "state gone").
	if !sr.WorkOpen(rootSessionID, host) {
		sr.mu.Lock()
		if st2, ok := sr.byRoot[rootSessionID]; ok && st2.generation == generation {
			delete(sr.byRoot, rootSessionID)
		}
		sr.mu.Unlock()
		return
	}

	// Only while the root is not running a turn. If busy, do nothing here:
	// PushDeadlineOnTurnEnd (called from afterTurn) reschedules once that turn ends,
	// using the SAME (unchanged) interval -- this fire is simply skipped,
	// not counted as a no-progress tick.
	//
	// AgentFor can be nil without any race: it falls back to the
	// coordinator's currentAgent, and a coordinator built as a bare struct
	// literal (every ledger-level fixture, anything that arms a deadline
	// before an agent is wired) has none. IsSessionBusy on a nil interface
	// panics, and this callback runs on the timeout service's goroutine --
	// a panic here kills the whole process (observed: the full internal/
	// agent run died here from a fire armed by an earlier test). Nobody can
	// answer the busy question, so this fire is a no-op exactly like a
	// stale generation: the countdown stops until something re-arms it.
	agent := host.AgentFor(rootSessionID)
	if agent == nil {
		return
	}
	if agent.IsSessionBusy(rootSessionID) {
		return
	}

	sr.mu.Lock()
	st, ok = sr.byRoot[rootSessionID]
	if !ok || st.generation != generation || st.paused {
		sr.mu.Unlock()
		return
	}
	st.tickCount++
	tickNum := st.tickCount
	lastTick := tickNum >= st.cfg.MaxNoProgress
	if lastTick {
		st.paused = true
	} else {
		st.interval = watchdog.GrowInterval(st.interval, st.cfg.MaxInterval)
	}
	interval := st.interval
	var nextGen uint64
	var nextDeadline time.Time
	if !lastTick {
		sr.nextGen++
		st.generation = sr.nextGen
		nextGen = st.generation
		// This tick moved the state's generation, so the fired one is now
		// stale by definition.
		generation = nextGen
		nextDeadline = time.Now().Add(interval)
	}
	sr.mu.Unlock()

	text := sr.BuildSummaryAt(time.Now(), rootSessionID, tickNum, interval, lastTick, host)
	if !lastTick {
		host.ArmSupervisionDeadline(nextDeadline, func() { host.HandleSupervisionDeadline(rootSessionID, nextGen) })
	}
	store := host.SessionNoticeStore()
	if store == nil {
		slog.Error("supervision: no session notice store bound; check-in not persisted", "session_id", rootSessionID)
		return
	}
	go func() {
		// Phase-4 step 3 (doc sec.3.2/3.3): persist the check-in as a
		// session_notices row FIRST (no job_tool_call_id -- the void
		// condition for kind=supervision checks "any running row for
		// owner", not one specific job), then submit the wake hint. wake=1
		// per the wake-policy table; the pull (agent_notice_pull.go) voids
		// it instead of delivering it if the scope has since closed.
		if err := store.InsertSessionNotice(context.Background(), rootSessionID, session.NoticeKindSupervision, text, true, ""); err != nil {
			slog.Error("supervision: failed to persist check-in notice", "session_id", rootSessionID, "err", err)
			return
		}
		_ = wake(context.Background(), rootSessionID, true)
	}()
}

// BuildSummaryAt is the supervision summary: one line per live
// batch node, from the facts' live read, with the delegation count and the
// #1157 awaiting-question line sourced from batch FACTS
// (LiveDelegationNodes' descendants and LiveHeldQuestions' pending
// child_question rows). There is NO output-buffer/last-activity seam on
// BatchCutoverFacts, so no silence line and no flagged job exists here (the
// legacy output-buffer silence escalation is gone with the ledger job map;
// the pause line and the awaiting-question callout are retained).
func (sr *Registry) BuildSummaryAt(now time.Time, rootSessionID string, tickNum int, interval time.Duration, paused bool, host Ports) string {
	facts := host.BatchCutoverFacts()
	nodes, err := facts.LiveNodes(context.Background(), rootSessionID)
	lines := make([]string, 0, len(nodes))
	for _, node := range nodes {
		name := node.ToolCallID
		if name == "" {
			name = node.NodeID
		}
		kind := node.TaskKind
		if kind == "" {
			kind = node.Kind
		}
		lines = append(lines, fmt.Sprintf("- %s (%s): %s, running %s",
			name, kind, node.State, now.Sub(node.StartedAt).Round(time.Second)))
	}
	// The delegation count is the DESCENDANT facts' count (every live child
	// node naming a delegation child session), not a recount of the tree
	// lines: a descendant whose root line is present still counts once.
	delegations := 0
	if delegationNodes, derr := facts.LiveDelegationNodes(context.Background(), rootSessionID); derr == nil {
		for _, node := range delegationNodes {
			if node.ChildSessionID != "" {
				delegations++
			}
		}
	}
	// #1157 on batch facts: LiveHeldQuestions is the pending child_question
	// debt bound to a LIVE node incarnation (conservative fail-safe: 1 +
	// err). Its rows carry only id+kind (sessionnotice.PendingNoticeDebt), no
	// question text, so the count clause stands alone -- the question
	// itself reaches the parent through the pulled notice. A settled or
	// stale-incarnation question is NOT counted (it can no longer be
	// answered through inject_agent).
	awaitingCount := 0
	if held, herr := facts.LiveHeldQuestions(context.Background(), rootSessionID); herr == nil {
		awaitingCount = len(held)
	}
	body := strings.Join(lines, "\n")
	if body == "" {
		if err != nil {
			body = "(live scope unreadable: " + err.Error() + ")"
		} else {
			body = "(no details available)"
		}
	}
	guidance := "Inspect with batch_output, or stop with batch_stop."
	if awaitingCount > 0 {
		guidance = "A sub-agent is blocked on your answer; waiting will not progress it.\n" + guidance
	}
	if paused {
		guidance = fmt.Sprintf(
			"%s\nSupervision is now paused after %d consecutive check-ins with no progress; it resumes automatically once something changes (a job or sub-agent completes).",
			guidance, tickNum)
	}
	awaitingClause := ""
	if awaitingCount > 0 {
		awaitingClause = fmt.Sprintf(" (%d awaiting your answer)", awaitingCount)
	}
	text := fmt.Sprintf(
		"Supervision check-in (tick %d, interval %gm): %d background job(s) running, %d sub-agent delegation(s) in progress%s.\n\n%s\n\n%s",
		tickNum, interval.Minutes(), len(nodes), delegations, awaitingClause, body, guidance)
	return text
}

// lastNonEmptyLine returns the last non-blank line of s, or "".
func lastNonEmptyLine(s string) string {
	lines := strings.Split(s, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if line := strings.TrimSpace(lines[i]); line != "" {
			return line
		}
	}
	return ""
}

// intervalOverrideNS shrinks the built-in initial interval for tests
// (SwapDefaultIntervalForTest); a value below MinIntervalFloor
// (0 included) keeps DefaultInterval.
var intervalOverrideNS atomic.Int64

func defaultInterval() time.Duration {
	if ns := intervalOverrideNS.Load(); time.Duration(ns) >= MinIntervalFloor {
		return time.Duration(ns)
	}
	return DefaultInterval
}

// SwapDefaultIntervalForTest sets the test override for the built-in initial
// supervision interval and returns the previous override. Test-only: callers
// must guard with testing.Testing() (see the agent package's
// setSupervisionDefaultIntervalForTest helper).
func SwapDefaultIntervalForTest(d time.Duration) (old time.Duration) {
	return time.Duration(intervalOverrideNS.Swap(int64(d)))
}
