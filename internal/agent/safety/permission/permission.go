package permission

// Fork patch: permission rules are persisted per-session in the SQLite store
// (see DB migration `20260308000002_add_session_permissions.sql` and the
// `enabled` flag from `20260312000002`). The Service interface adds
// ListSessionPermissions / UpdatePermissionEnabled / DeletePermission for the
// web UI's permissions modal. Upstream keeps the rules in memory only.
//
// The PermissionRequest / PermissionNotification structs lost their JSON tags
// on purpose: the web wire format is defined in `internal/server/protocol.go`,
// not on these in-memory types — keeping the tags would cause subtle drift
// between the two layers.
//
// See CHANGELOG.fork.md section 4.C (DB migrations) and section 4.A
// (WebSocket protocol) before resolving a merge conflict in this file.

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/PHPCraftdream/rush/internal/kit/fs/fsext"
	"github.com/PHPCraftdream/rush/internal/kit/sync/csync"
	"github.com/PHPCraftdream/rush/internal/kit/sync/pubsub"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/google/uuid"
)

// hookApprovalKey is the unexported context key used to mark a tool call as
// pre-approved by a PreToolUse hook. The value is the tool call ID so an
// approval can't be reused across calls that happen to share a context.
type hookApprovalKey struct{}

// WithHookApproval returns a context that marks the given tool call ID as
// pre-approved by a hook. When the permission service sees a matching
// request it short-circuits the normal prompt and grants immediately.
func WithHookApproval(ctx context.Context, toolCallID string) context.Context {
	return context.WithValue(ctx, hookApprovalKey{}, toolCallID)
}

// hookApproved reports whether the context carries a hook approval for the
// given tool call ID.
func hookApproved(ctx context.Context, toolCallID string) bool {
	if toolCallID == "" {
		return false
	}
	v, _ := ctx.Value(hookApprovalKey{}).(string)
	return v == toolCallID
}

// HookApprovalGranted reports whether a PreToolUse allow decision approved
// this exact call. Central dispatch uses the same stamp as Request.
func HookApprovalGranted(ctx context.Context, toolCallID string) bool {
	return hookApproved(ctx, toolCallID)
}

type permissionService struct {
	*pubsub.Broker[PermissionRequest]

	notificationBroker *pubsub.Broker[PermissionNotification]
	workingDir         string
	// Fork patch (concurrency): the upstream in-memory grant cache was
	// removed. Request now consults the DB on every call via
	// MatchSessionPermission so a grant created in another rush process
	// (parallel `rush run`) is immediately visible without restart. See
	// CHANGELOG.fork.md and the original fork note about why this used
	// to be a []PermissionRequest slice.
	pendingRequests       *csync.Map[string, chan bool]
	autoApproveSessions   map[string]bool
	autoApproveSessionsMu sync.RWMutex
	skip                  atomic.Bool
	allowedTools          []string
	q                     *db.Queries
	sessionDenies         sessionDenyState

	// Fork patch (concurrency, H-4): requestMu used to serialize the whole
	// Request() body — including the blocking wait for a human response —
	// across ALL sessions. That was correct for the single upstream TUI
	// (only one modal could ever be on screen, so only one Request needed
	// to be "live" at a time), but the fork replaced the TUI with a web UI
	// that has no such restriction, and is explicitly designed to drive N
	// concurrent sessions (see CLAUDE.md). Under the old code, an
	// unanswered permission prompt in session A blocked every other
	// session's permission request from even being published until A's
	// context expired.
	//
	// pendingRequests (csync.Map, keyed by permission ID) was already the
	// real per-request synchronization primitive: each Request gets its
	// own response channel, and Grant/Deny/GrantPersistent atomically
	// Take() the entry for the specific ID they're resolving (see #132's
	// fix, 43f8328f). Nothing about that requires a global lock.
	//
	// activeRequest previously held a single *PermissionRequest so
	// GrantPersistent could reconstruct the full record when the
	// production caller sends only the ID (see GrantPersistent). With
	// requestMu gone, more than one Request can be between "publish" and
	// "resolved" at once, so activeRequest is now keyed by permission ID
	// (csync.Map) instead of being a single shared pointer — otherwise a
	// second session's request would clobber the first's activeRequest
	// entry before it's read back.
	activeRequests *csync.Map[string, *PermissionRequest]

	// runAllowlistGate gates the non-interactive auto-approve path. When
	// its compiled allowlist IsRestricted, AutoApproveSession'd sessions
	// no longer get blanket approval — each request must clear the
	// allowlist instead, or it is denied cleanly without waiting for a
	// UI that isn't there. See runallowlist.go.
	runAllowlistGate runAllowlistGate
	// delegateGate judges sub-agents of a parent that has no policy itself.
	delegateGate runAllowlistGate

	// configFile names the files a limited run may not write.
	configFile func(path string) bool

	// runAllowlistBySession is the per-session restricted-run gate
	// (R1-1): the process-wide runAllowlistGate above is ONE value for
	// the whole service, so two concurrent non-interactive runs with
	// different policies raced for it — a restricted tenant's tool call
	// could be approved under another tenant's unrestricted gate (or
	// vice versa) whenever the second run's SetRunAllowlist landed
	// between the first run's arm and its first permission check.
	// Entries are keyed by the requesting session id (already carried by
	// CreatePermissionRequest, just previously unused by the gate) and
	// take precedence over the shared gate; absent entries fall back to
	// it, so legacy SetRunAllowlist callers behave exactly as before. Since
	// round-2 review R2-1 each entry also carries the mailbox ownership epoch
	// it was armed under, so a stale run's epoch-aware clear can never delete
	// a newer owner's policy.
	// F2: absent entries now mean "unrestricted" only for LEGACY rows
	// (durable rows persisted before the policy spec field existed) with
	// no baseline: Request then consults
	// runAllowlistBaselineBySession (below) before the process-wide
	// gate. Every ExecuteRun-lineage turn — including durable restarts —
	// carries its own per-call entry (RebuildSessionAgentCall recompiles
	// the row's spec, R4-1), so the entry is never absent for them. The
	// process-wide gate itself remains the LAST fallback and
	// is unrestricted in production (no writer since R2-1), so an
	// auto-approved session with neither a per-call entry nor a
	// baseline is blanket-approved — the fail-open direction, retained
	// for callers that never arm anything.
	runAllowlistBySession   map[string]sessionRunAllowlistEntry
	runAllowlistBySessionMu sync.RWMutex
	// runAllowlistBaselineBySession is the per-session FALLBACK policy
	// armed by ExecuteRun: legacy-row fallback only, since durable rows
	// now persist per-call policy specs (see
	// SessionRunAllowlistBaselineManager). Guarded by
	// runAllowlistBySessionMu — the same lock as the per-call map
	// above — so Request reads both maps in one lock hold.
	runAllowlistBaselineBySession map[string]RunAllowlist
}

func (s *permissionService) GrantPersistent(permission PermissionRequest) {
	// The handler may send only the ID; fill in the rest from activeRequests.
	// This lookup must happen before Take so we still know what to publish/
	// persist if we win the race below — activeRequests is independent of
	// pendingRequests and reading it doesn't decide a winner.
	if active, ok := s.activeRequests.Get(permission.ID); ok {
		permission = *active
	}

	// Fix (P2.3): Take must run BEFORE any publish or DB write. Take is the
	// atomic get+delete that decides which single concurrent Grant/Deny/
	// GrantPersistent call "wins" for this ID (see #132, 43f8328f). If we
	// published/persisted first and only then took, a losing call could
	// still have broadcast its (wrong, non-winning) outcome to subscribers,
	// or — for GrantPersistent specifically — written a persistent grant to
	// the DB for a request another concurrent call had already denied.
	respCh, ok := s.pendingRequests.Take(permission.ID)
	if !ok {
		slog.Debug("Permission request already resolved", "id", permission.ID)
		return
	}
	respCh <- true

	s.notificationBroker.Publish(pubsub.CreatedEvent, PermissionNotification{
		ToolCallID: permission.ToolCallID,
		Granted:    true,
	})

	// Fork patch (concurrency): the in-memory append was dropped — the DB
	// is the single source of truth so other processes see this grant on
	// their next Request without a restart. See CHANGELOG.fork.md.
	//
	// session_id is intentionally stored as "" so the grant matches
	// requests from ANY session. This preserves the upstream loader's
	// behaviour (which used to overwrite session_id with "" when reading
	// rows into the in-memory cache) and the cross-session contract
	// exercised by TestAlwaysAllow_CrossSession. MatchSessionPermission's
	// WHERE clause (session_id = '' OR session_id = ?) handles the read.
	// Guard: only persist if we have a valid permission (activeRequests matched).
	if s.q != nil && permission.ToolName != "" && permission.Action != "" {
		if err := s.q.CreateSessionPermission(context.Background(), db.CreateSessionPermissionParams{
			ID:        uuid.New().String(),
			SessionID: "",
			ToolName:  permission.ToolName,
			Action:    permission.Action,
			Path:      permission.Path,
		}); err != nil {
			slog.Warn("permission: failed to persist grant", "err", err)
		}
	}

	s.activeRequests.Del(permission.ID)
}

func (s *permissionService) Grant(permission PermissionRequest) {
	// Fix (P2.3): see GrantPersistent for why Take must come first.
	respCh, ok := s.pendingRequests.Take(permission.ID)
	if !ok {
		slog.Debug("Permission request already resolved", "id", permission.ID)
		return
	}
	respCh <- true

	s.notificationBroker.Publish(pubsub.CreatedEvent, PermissionNotification{
		ToolCallID: permission.ToolCallID,
		Granted:    true,
	})

	s.activeRequests.Del(permission.ID)
}

func (s *permissionService) Deny(permission PermissionRequest) {
	// Fix (P2.3): see GrantPersistent for why Take must come first.
	respCh, ok := s.pendingRequests.Take(permission.ID)
	if !ok {
		slog.Debug("Permission request already resolved", "id", permission.ID)
		return
	}
	respCh <- false

	s.notificationBroker.Publish(pubsub.CreatedEvent, PermissionNotification{
		ToolCallID: permission.ToolCallID,
		Granted:    false,
		Denied:     true,
	})

	s.activeRequests.Del(permission.ID)
}

func (s *permissionService) Request(ctx context.Context, opts CreatePermissionRequest) (bool, error) {
	denied := s.SessionDenied(opts.SessionID)
	policy, hasPolicy := s.sessionPolicy(opts.SessionID)
	active, allowed := policy.decide(hasPolicy, opts.ToolName, opts.Action)
	// A live ask policy sends the call to its recipient, not to auto-approve.
	policyOwner := ""
	if hasPolicy && policy.mode == sessionPolicyAsk {
		policyOwner = policy.owner
	}

	// Preserve the legacy no-gate ordering: the pre-gate returns without
	// publishing the hook-approval notification when both shortcuts apply.
	if !denied && !active && s.preGateAllows(opts) {
		return true, nil
	}

	// Operator hook approval takes precedence over session gates.
	if hookApproved(ctx, opts.ToolCallID) {
		s.notificationBroker.Publish(pubsub.CreatedEvent, PermissionNotification{
			ToolCallID: opts.ToolCallID,
			Granted:    true,
		})
		return true, nil
	}

	if denied {
		s.notificationBroker.Publish(pubsub.CreatedEvent, PermissionNotification{
			ToolCallID: opts.ToolCallID,
			Granted:    false,
			Denied:     true,
		})
		return false, nil
	}
	if active {
		s.notificationBroker.Publish(pubsub.CreatedEvent, PermissionNotification{
			ToolCallID: opts.ToolCallID,
			Granted:    allowed,
			Denied:     !allowed,
		})
		return allowed, nil
	}

	// tell the UI that a permission was requested
	s.notificationBroker.Publish(pubsub.CreatedEvent, PermissionNotification{
		ToolCallID: opts.ToolCallID,
	})

	s.autoApproveSessionsMu.RLock()
	autoApprove := s.autoApproveSessions[opts.SessionID]
	s.autoApproveSessionsMu.RUnlock()

	if autoApprove {
		// Restricted-run gate. In a non-interactive `rush run` the
		// session is auto-approve, so absent further arming it would
		// blanket-grant. Consult a restricted allowlist when one is
		// armed; unmatched requests are denied cleanly here so the
		// agent sees a fast "no" instead of hanging on a UI that
		// doesn't exist. Precedence: (1) the per-call entry armed by
		// the active turn (R3-4) — which now covers durable-queue
		// restarts too, since RebuildSessionAgentCall recompiles the
		// row's persisted policy spec and the restarted turn arms its
		// own entry keyed by its LogicalCallID (R4-1), and sub-agents
		// inherit that entry (R4-2); (2) else the session baseline
		// armed by ExecuteRun — a legacy-row fallback only, for turns
		// rebuilt from rows whose JSON predates the spec field; (3)
		// else the process-wide gate. That last fallback is UNRESTRICTED in
		// production — it has had no writer since R2-1 removed the
		// ExecuteRun write — so an auto-approved session with neither a
		// per-call entry nor a baseline is blanket-approved: fail-open,
		// the historical behaviour for callers that never arm anything.
		// R1-1: the session-keyed entry, when present, wins — it is THIS
		// run's own policy, immune to a concurrent run re-arming the
		// process-wide gate. opts.SessionID was always available here;
		// the gate just never consulted it before.
		s.runAllowlistBySessionMu.RLock()
		sessionEntry, hasSessionGate := s.runAllowlistBySession[opts.SessionID]
		baseline, hasBaseline := s.runAllowlistBaselineBySession[opts.SessionID]
		s.runAllowlistBySessionMu.RUnlock()
		gate := s.runAllowlistGate.load()
		switch {
		case hasSessionGate:
			gate = sessionEntry.allowlist
		case hasBaseline:
			gate = baseline
		}
		if gate.IsRestricted() && !gate.allowsRequest(opts) {
			s.notificationBroker.Publish(pubsub.CreatedEvent, PermissionNotification{
				ToolCallID: opts.ToolCallID,
				Granted:    false,
				Denied:     true,
			})
			return false, nil
		}
		if policyOwner == "" {
			s.notificationBroker.Publish(pubsub.CreatedEvent, PermissionNotification{
				ToolCallID: opts.ToolCallID,
				Granted:    true,
			})
			return true, nil
		}
	}

	dir := opts.Path
	// Stat of a network path would open it before the question.
	if !opts.VirtualPath && !fsext.IsNetworkPath(opts.Path) {
		if info, err := os.Stat(opts.Path); err == nil && !info.IsDir() {
			dir = filepath.Dir(opts.Path)
		}
	}

	if dir == "." {
		dir = s.workingDir
	}
	permission := PermissionRequest{
		ID:          uuid.New().String(),
		Path:        dir,
		SessionID:   opts.SessionID,
		ToolCallID:  opts.ToolCallID,
		ToolName:    opts.ToolName,
		Description: opts.Description,
		Action:      opts.Action,
		Params:      opts.Params,
		PolicyOwner: policyOwner,
	}

	// Fork patch (concurrency): query the persistent-grant table directly
	// on every Request instead of consulting an in-memory cache that was
	// populated only at startup. Under parallel `rush run` processes,
	// the old cache made an "always allow" granted in process A invisible
	// to process B until B restarted, causing B to re-prompt (or block in
	// non-interactive mode). Query cost is one indexed SELECT; the cache
	// scan it replaces was O(N) anyway. See CHANGELOG.fork.md.
	if s.q != nil {
		if _, err := s.q.MatchSessionPermission(ctx, db.MatchSessionPermissionParams{
			ToolName:  permission.ToolName,
			Action:    permission.Action,
			Path:      permission.Path,
			SessionID: permission.SessionID,
		}); err == nil {
			s.notificationBroker.Publish(pubsub.CreatedEvent, PermissionNotification{
				ToolCallID: opts.ToolCallID,
				Granted:    true,
			})
			return true, nil
		}
	}

	return s.prompt(ctx, permission)
}

func (s *permissionService) prompt(ctx context.Context, permission PermissionRequest) (bool, error) {
	// activeRequests lets GrantPersistent reconstruct the full record from
	// an ID-only response (see GrantPersistent). Keyed by permission ID
	// (rather than a single shared slot) since, with requestMu gone,
	// multiple sessions' requests can be pending here concurrently. Grant/
	// Deny/GrantPersistent remove their own entry on the happy path; this
	// defer is the backstop for ctx.Done() and any other early return.
	s.activeRequests.Set(permission.ID, &permission)
	defer s.activeRequests.Del(permission.ID)

	respCh := make(chan bool, 1)
	s.pendingRequests.Set(permission.ID, respCh)
	defer s.pendingRequests.Del(permission.ID)

	// Publish the request
	s.Publish(pubsub.CreatedEvent, permission)

	select {
	case <-ctx.Done():
		s.notificationBroker.Publish(pubsub.CreatedEvent, PermissionNotification{
			ToolCallID: permission.ToolCallID,
			Denied:     true,
		})
		return false, ctx.Err()
	case granted := <-respCh:
		return granted, nil
	}
}

// preGateAllows is the shared fast path used by Request and by central
// dispatch authorization. These grants intentionally precede run.allowlist.
// The configured allow list holds under an ask policy too; skip does not.
func (s *permissionService) preGateAllows(opts CreatePermissionRequest) bool {
	if s.skip.Load() && !s.asking(opts.SessionID) {
		return true
	}
	commandKey := opts.ToolName + ":" + opts.Action
	return slices.Contains(s.allowedTools, commandKey) || slices.Contains(s.allowedTools, opts.ToolName)
}

// AuthorizeRestrictedRun checks the policy that would govern opts on the
// auto-approved path. It deliberately ignores interactive approval state:
// callers use it before a shortcut that would otherwise skip Request.
func (s *permissionService) AuthorizeRestrictedRun(opts CreatePermissionRequest) (bool, bool) {
	if s.SessionDenied(opts.SessionID) {
		return true, false
	}
	if active, allowed := s.SessionPolicyDecision(opts.SessionID, opts.ToolName, opts.Action); active {
		return true, allowed
	}
	if s.preGateAllows(opts) {
		return false, true
	}
	return s.authorizeRestricted(opts, false)
}

func (s *permissionService) AuthorizeRestrictedRunContext(ctx context.Context, opts CreatePermissionRequest) (bool, bool) {
	if HookApprovalGranted(ctx, opts.ToolCallID) {
		return false, true
	}
	return s.AuthorizeRestrictedRun(opts)
}

// AuthorizeRestrictedTool checks the exact tool/action dispatch contract.
func (s *permissionService) AuthorizeRestrictedTool(opts CreatePermissionRequest) (bool, bool) {
	if s.SessionDenied(opts.SessionID) {
		return true, false
	}
	if active, allowed := s.SessionPolicyDecision(opts.SessionID, opts.ToolName, opts.Action); active {
		return true, allowed
	}
	if s.preGateAllows(opts) {
		return false, true
	}
	return s.authorizeRestricted(opts, true)
}

func (s *permissionService) AuthorizeRestrictedDispatch(ctx context.Context, opts CreatePermissionRequest) (bool, bool) {
	if !s.SessionDenied(opts.SessionID) {
		if active, allowed := s.SessionPolicyDecision(opts.SessionID, opts.ToolName, opts.Action); active {
			if !allowed && hookApproved(ctx, opts.ToolCallID) {
				return false, true
			}
			if !allowed {
				s.notificationBroker.Publish(pubsub.CreatedEvent, PermissionNotification{ToolCallID: opts.ToolCallID, Granted: false, Denied: true})
			}
			return true, allowed
		}
	}
	if s.SessionDenied(opts.SessionID) {
		// Hook approval is operator-configured and keeps precedence over a
		// session denial only; other sessions keep the legacy dispatch gate.
		if hookApproved(ctx, opts.ToolCallID) {
			return false, true
		}
		s.notificationBroker.Publish(pubsub.CreatedEvent, PermissionNotification{ToolCallID: opts.ToolCallID, Granted: false, Denied: true})
		return true, false
	}
	if s.preGateAllows(opts) {
		return false, true
	}
	restricted, allowed := s.authorizeRestricted(opts, falseOrTool(opts))
	if restricted && !allowed {
		s.notificationBroker.Publish(pubsub.CreatedEvent, PermissionNotification{
			ToolCallID: opts.ToolCallID,
			Denied:     true,
		})
	}
	return restricted, allowed
}

func falseOrTool(opts CreatePermissionRequest) bool {
	_, command := opts.Params.(runAllowlistCommandProvider)
	return !command
}

func (s *permissionService) authorizeRestricted(opts CreatePermissionRequest, toolAction bool) (bool, bool) {
	gate := s.runGate(opts.SessionID)
	if !gate.IsRestricted() {
		return false, true
	}
	if toolAction {
		return true, gate.toolAllowed(opts.ToolName, opts.Action)
	}
	return true, gate.allowsRequest(opts)
}

// runGate is the restricted-run allowlist that judges sessionID.
func (s *permissionService) runGate(sessionID string) RunAllowlist {
	s.runAllowlistBySessionMu.RLock()
	defer s.runAllowlistBySessionMu.RUnlock()
	if entry, ok := s.runAllowlistBySession[sessionID]; ok {
		return entry.allowlist
	}
	if baseline, ok := s.runAllowlistBaselineBySession[sessionID]; ok {
		return baseline
	}
	return s.runAllowlistGate.load()
}

// RunRestricted implements RunRestrictionReporter. It follows Request's
// precedence: deny gate, then session policy, then the run allowlist.
func (s *permissionService) RunRestricted(sessionID string) bool {
	if s.SessionDenied(sessionID) {
		return true
	}
	if policy, ok := s.sessionPolicy(sessionID); ok {
		return policy.mode != sessionPolicyAuto
	}
	gate := s.runGate(sessionID)
	return gate.IsRestricted()
}

func (s *permissionService) AutoApproveSession(sessionID string) {
	s.autoApproveSessionsMu.Lock()
	s.autoApproveSessions[sessionID] = true
	s.autoApproveSessionsMu.Unlock()
}

// InheritSessionAutoApprove — see the Service interface comment for the
// full rationale. Read and write happen under ONE write-lock hold so a
// concurrent AutoApproveSession/Request on either id can't interleave
// between the check and the propagation.
//
// A childID that would inherit nothing (parent not auto-approved) is
// left absent from the map rather than written as false: Request reads
// the map with a plain index expression, so absent and false behave
// identically, and not writing keeps the map from growing one entry per
// sub-agent delegation in interactive sessions.
func (s *permissionService) InheritSessionAutoApprove(parentID, childID string) {
	if parentID == "" || childID == "" || parentID == childID {
		return
	}
	s.inheritSessionDeny(parentID, childID)

	s.autoApproveSessionsMu.Lock()
	defer s.autoApproveSessionsMu.Unlock()
	if s.autoApproveSessions[parentID] {
		s.autoApproveSessions[childID] = true
	}
}

func (s *permissionService) SubscribeNotifications(ctx context.Context) <-chan pubsub.Event[PermissionNotification] {
	return s.notificationBroker.Subscribe(ctx)
}

func (s *permissionService) SetSkipRequests(skip bool) {
	s.skip.Store(skip)
}

func (s *permissionService) SkipRequests() bool {
	return s.skip.Load()
}

// SetRunAllowlist arms or clears the restricted-run allowlist. The
// allowlist is consulted on the auto-approve path only (see Request),
// so interactive sessions are unaffected.
func (s *permissionService) SetRunAllowlist(allowlist RunAllowlist) {
	s.runAllowlistGate.store(allowlist)
}

// SetSessionRunAllowlist arms allowlist for sessionID only (R1-1). See
// SessionRunAllowlistManager for the contract.
func (s *permissionService) SetSessionRunAllowlist(sessionID string, allowlist RunAllowlist) {
	if sessionID == "" {
		return
	}
	s.runAllowlistBySessionMu.Lock()
	s.runAllowlistBySession[sessionID] = sessionRunAllowlistEntry{allowlist: allowlist}
	s.runAllowlistBySessionMu.Unlock()
}

// ClearSessionRunAllowlist drops sessionID's entry so the session falls
// back to the process-wide gate (R1-1 run-end cleanup; ExecuteRun calls
// it when the run finishes so a long-lived host does not accumulate one
// entry per run). Deleting rather than storing an inert value keeps the
// map from growing per session and keeps the fallback semantics
// explicit. Session auto-approve state is NOT touched — it has no
// cleanup by design (a web session's approval must survive across
// turns), unlike a run-scoped allowlist which is re-armed by every run.
func (s *permissionService) ClearSessionRunAllowlist(sessionID string) {
	if sessionID == "" {
		return
	}
	s.runAllowlistBySessionMu.Lock()
	delete(s.runAllowlistBySession, sessionID)
	s.runAllowlistBySessionMu.Unlock()
}

// SetSessionRunAllowlistForEpoch arms allowlist for sessionID under the
// given ownership epoch (R2-1). See SessionRunAllowlistManager.
func (s *permissionService) SetSessionRunAllowlistForEpoch(sessionID string, allowlist RunAllowlist, ownerEpoch uint64) {
	if sessionID == "" {
		return
	}
	s.runAllowlistBySessionMu.Lock()
	s.runAllowlistBySession[sessionID] = sessionRunAllowlistEntry{allowlist: allowlist, ownerEpoch: ownerEpoch}
	s.runAllowlistBySessionMu.Unlock()
}

// ClearSessionRunAllowlistForEpoch drops sessionID's entry only when it
// still carries ownerEpoch (R2-1): the same epoch-comparison idiom
// mailbox.abandonOwnership uses before mutating shared state. A mismatch
// means a later owner re-armed the entry after this run's era ended, and
// this stale cleanup must not touch it.
func (s *permissionService) ClearSessionRunAllowlistForEpoch(sessionID string, ownerEpoch uint64) {
	if sessionID == "" {
		return
	}
	s.runAllowlistBySessionMu.Lock()
	if entry, ok := s.runAllowlistBySession[sessionID]; ok && entry.ownerEpoch == ownerEpoch {
		delete(s.runAllowlistBySession, sessionID)
	}
	s.runAllowlistBySessionMu.Unlock()
}

// SetSessionRunAllowlistForCall arms allowlist for sessionID under the
// logical call id of the turn that owns it (R3-4).
func (s *permissionService) SetSessionRunAllowlistForCall(sessionID string, allowlist RunAllowlist, ownerCallID string) {
	s.runAllowlistBySessionMu.Lock()
	s.runAllowlistBySession[sessionID] = sessionRunAllowlistEntry{allowlist: allowlist, ownerCallID: ownerCallID}
	s.runAllowlistBySessionMu.Unlock()
}

// ClearSessionRunAllowlistForCall drops sessionID's entry only when it
// still carries ownerCallID (R3-4): a stale clear can never delete a
// newer turn's freshly armed policy.
func (s *permissionService) ClearSessionRunAllowlistForCall(sessionID string, ownerCallID string) {
	s.runAllowlistBySessionMu.Lock()
	if entry, ok := s.runAllowlistBySession[sessionID]; ok && entry.ownerCallID == ownerCallID {
		delete(s.runAllowlistBySession, sessionID)
	}
	s.runAllowlistBySessionMu.Unlock()
}

// SetSessionRunAllowlistBaseline arms sessionID's durable-restart
// fallback policy (F2). See SessionRunAllowlistBaselineManager for the
// full contract. Upsert semantics: a later arming overwrites the
// previous baseline, mirroring how each new run on a session supersedes
// the previous run's policy.
func (s *permissionService) SetSessionRunAllowlistBaseline(sessionID string, allowlist RunAllowlist) {
	if sessionID == "" {
		return
	}
	s.runAllowlistBySessionMu.Lock()
	s.runAllowlistBaselineBySession[sessionID] = allowlist
	s.runAllowlistBySessionMu.Unlock()
}

// InheritSessionRunAllowlist propagates parentID's per-session gate to
// childID under one lock hold (R1-1): a restricted run's sub-agent works
// under its OWN child session id, and without inheritance its first
// non-allowlisted tool call would consult the process-wide gate — whatever
// a concurrent run last armed there — instead of its parent's policy.
// Mirrors InheritSessionAutoApprove's atomicity and its "inherit nothing
// when the parent has nothing" rule. When the parent has no per-call
// entry but a session baseline, the baseline is propagated instead, so a
// legacy-row restart's sub-agent cannot escape the restriction its
// session was being judged by.
func (s *permissionService) InheritSessionRunAllowlist(parentID, childID string) {
	if parentID == "" || childID == "" || parentID == childID {
		return
	}
	s.inheritSessionDeny(parentID, childID)
	s.runAllowlistBySessionMu.Lock()
	if entry, ok := s.runAllowlistBySession[parentID]; ok {
		s.runAllowlistBySession[childID] = entry
	} else if baseline, ok := s.runAllowlistBaselineBySession[parentID]; ok {
		// R4-2 (legacy-window half): a parent governed only by its
		// session baseline — a turn rebuilt from a pre-spec durable row —
		// must not delegate into an auto-approved child with NO
		// restriction at all (the child would fall through to the
		// unrestricted process-wide gate). Propagate the baseline the
		// parent is actually judged by. New rows never take this branch:
		// their parents carry per-call entries, and the entry copy above
		// already keeps the child under the parent's own declared policy.
		s.runAllowlistBySession[childID] = sessionRunAllowlistEntry{allowlist: baseline}
	} else if gate := s.delegateGate.load(); gate.IsRestricted() {
		s.runAllowlistBySession[childID] = sessionRunAllowlistEntry{allowlist: gate}
	}
	s.runAllowlistBySessionMu.Unlock()
}

// InheritSessionRunAllowlistForGeneration is InheritSessionRunAllowlist
// (same "inherit nothing when the parent has nothing" rule), except the
// copy it writes for childID is bound to generation instead of being
// ungoverned (async phase 3 §6.2) -- only ClearSessionRunAllowlistForGeneration
// with the SAME generation can later remove it. Builds a fresh entry
// (allowlist body only) rather than copying the parent's own
// epoch/call-scoped binding forward: those bindings belong to the PARENT's
// turn, not the child's driver registration, and carrying them into childID
// would let an unrelated epoch/call-scoped clear on the parent's session id
// accidentally match childID's entry if the two ever collided by value.
func (s *permissionService) InheritSessionRunAllowlistForGeneration(parentID, childID string, generation uint64) {
	if parentID == "" || childID == "" || parentID == childID {
		return
	}
	s.inheritSessionDeny(parentID, childID)
	s.runAllowlistBySessionMu.Lock()
	defer s.runAllowlistBySessionMu.Unlock()
	if entry, ok := s.runAllowlistBySession[parentID]; ok {
		s.runAllowlistBySession[childID] = sessionRunAllowlistEntry{allowlist: entry.allowlist, ownerDriverGen: generation}
		return
	}
	if baseline, ok := s.runAllowlistBaselineBySession[parentID]; ok {
		// R4-2's legacy-window half, same as InheritSessionRunAllowlist.
		s.runAllowlistBySession[childID] = sessionRunAllowlistEntry{allowlist: baseline, ownerDriverGen: generation}
		return
	}
	if gate := s.delegateGate.load(); gate.IsRestricted() {
		s.runAllowlistBySession[childID] = sessionRunAllowlistEntry{allowlist: gate, ownerDriverGen: generation}
	}
}

// ClearSessionRunAllowlistForGeneration drops childID's entry only if it
// still carries generation (async phase 3 §6.2) -- the same
// compare-and-delete idiom as ClearSessionRunAllowlistForEpoch, closing the
// residual race §6.3 identified: a delegation's scope-close release firing
// AFTER a resume_session_id has already re-armed a NEWER generation must
// never delete that newer entry.
func (s *permissionService) ClearSessionRunAllowlistForGeneration(childID string, generation uint64) {
	if childID == "" {
		return
	}
	s.runAllowlistBySessionMu.Lock()
	defer s.runAllowlistBySessionMu.Unlock()
	if entry, ok := s.runAllowlistBySession[childID]; ok && entry.ownerDriverGen == generation {
		delete(s.runAllowlistBySession, childID)
	}
}

func NewPermissionService(ctx context.Context, workingDir string, skip bool, allowedTools []string, q *db.Queries, opts ...Option) Service {
	svc := &permissionService{
		Broker:                        pubsub.NewBroker[PermissionRequest](),
		notificationBroker:            pubsub.NewBroker[PermissionNotification](),
		workingDir:                    workingDir,
		autoApproveSessions:           make(map[string]bool),
		runAllowlistBySession:         make(map[string]sessionRunAllowlistEntry),
		runAllowlistBaselineBySession: make(map[string]RunAllowlist),
		allowedTools:                  allowedTools,
		pendingRequests:               csync.NewMap[string, chan bool](),
		activeRequests:                csync.NewMap[string, *PermissionRequest](),
		q:                             q,
	}
	// Fork merge note (origin/main 6b312bee "fix: potential data race on
	// permissionService"): upstream made skip atomic.Bool and initialises it
	// after struct construction. Their pattern preserved.
	svc.skip.Store(skip)

	// Fork patch (concurrency): startup pre-load into an in-memory cache
	// was removed. Request now queries the DB directly on every call so
	// grants from other processes are immediately visible. See
	// CHANGELOG.fork.md.

	for _, opt := range opts {
		opt(svc)
	}
	return svc
}

// Shutdown closes both permission brokers owned by the service. It is safe
// to call repeatedly, which lets App shutdown remain idempotent.
func (s *permissionService) Shutdown() {
	s.Broker.Shutdown()
	s.notificationBroker.Shutdown()
}
