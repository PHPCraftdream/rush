package apprun

import (
	"context"
	"database/sql"

	"github.com/PHPCraftdream/rush/internal/agent"
	"github.com/PHPCraftdream/rush/internal/agent/safety/permission"
	"github.com/PHPCraftdream/rush/internal/agent/tools/mcp"
	"github.com/PHPCraftdream/rush/internal/app/appbatch"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/session"
	runq "github.com/PHPCraftdream/rush/internal/session/run/sessionrun"
	coresession "github.com/PHPCraftdream/rush/internal/session/service"
	sessionfacts "github.com/PHPCraftdream/rush/internal/session/state/sessionfacts"
	sessionwake "github.com/PHPCraftdream/rush/internal/session/state/sessionwake"
	"github.com/PHPCraftdream/rush/internal/store/message"
)

// RunEnv is the capability set the run-cluster free functions read from
// *App, built once at wrapper entry by (*App).runEnv. Plain values only
// for App fields provably never reassigned after New (WorkspaceRoot,
// Config); everything that tests, InitCoderAgent's self-heal, or lazy
// construction can still change is a closure evaluated at the same moment
// the old method body read it.
type RunEnv struct {
	// WorkspaceRoot is read-only once New filled it in.
	WorkspaceRoot string
	// Config is the config store pointer, set once in New; the store
	// publishes generations internally, so the pointer alone preserves
	// every read.
	Config *config.ConfigStore

	// Sessions, Messages, Coord and Perms are closures: tests swap fakes
	// onto an App after New, and InitCoderAgent's self-heal replaces the
	// coordinator (p350), so each read must resolve at its original moment.
	Sessions func() coresession.Service
	Messages func() message.Service
	Coord    func() agent.Coordinator
	Perms    func() permission.Service
	// Pump is the run-queue pump, constructed late in New.
	Pump func() *runq.RunQueuePump
	// WakeStore is the wake-schedule store; tests can wire it after New.
	WakeStore func() *sessionwake.WakeScheduleStore
	// DB is the nilable underlying SQLite connection (nil in library mode).
	DB func() *sql.DB
	// DataDir is the on-disk data directory ("" in library mode).
	DataDir func() string
	// MCPOwner is set late by InitCoderAgent and nil in library mode.
	MCPOwner func() *mcp.Owner
	// ProcessHome carries the nil-safe *App method.
	ProcessHome func() bool
	// SessionActivity is the live-work classifier entry point.
	SessionActivity func(ctx context.Context, sessionID string) (SessionActivity, error)
	// DiskBindings resolves the per-App disk-provider registry.
	DiskBindings func() *agent.DiskProviderRegistry
	// ResolveModelOverrides is the not-yet-converted setup helper.
	ResolveModelOverrides func(smartModel, fastModel string) (*agent.ModelOverride, *agent.ModelOverride, error)
	// BatchFaultWriter is built lazily by the batch runtime.
	BatchFaultWriter func() *appbatch.FaultEnvelopeWriter
	// SetBatchFaultOutput stores the batch-fault sink under its mutex.
	SetBatchFaultOutput func(f func(error))
	// GetBatchFaultOutput reads the batch-fault sink under the same mutex.
	GetBatchFaultOutput func() func(error)
	// BatchCutoverWriter/Reader and BatchFinishedWork are the batch cutover
	// reads the quota/wait paths use (lazy, like every batch pool choice).
	BatchCutoverWriter func() *sql.DB
	BatchCutoverReader func(writer *sql.DB) *sql.DB
	BatchFinishedWork  func(ctx context.Context, sessionID string) ([]appbatch.QuotaWorkRow, bool, error)
	NoticeStore        func() *session.SessionNoticeStore
}

// The session activity reader (plan R-ACT): collects the ActivityFacts the
// pure classifier (internal/session's ClassifySessionActivity) reduces to a
// verdict, for one session and -- for list views -- for many in one batched
// pass: one query per fact kind (driver markers, reaction debt, live work,
// wake schedules, ended reasons), never N, every predicate living in ONE
// sqlc query (architect decision 13: no second SQL formulation). This is
// the single place readers (internal/cmd, internal/server) will go through
// in step 2 (internal/cmd now does); the per-command layers it replaced are
// deleted.
//
// The single-session reader is the batch reader with one id, so the two can
// never disagree. A failed read of a LIVE-WORK fact is recorded in
// Facts.Unreadable and keeps the session open (the fail-open convention);
// a failed read of an END fact is recorded in Facts.EndUnreadable and never
// confers liveness (decision 7).
//
// Step 3 note (decision 12): the web flags are derived from the FACTS, not
// from the verdict -- Facts.Driver != nil || Facts.OwnRunningJobs > 0 -->
// HasLiveOwnWork, Facts.LiveDelegations > 0 --> HasLiveDescendantWork (the
// server annotator, internal/server's annotateSessionActivity). SessionActivity
// carries the Facts for exactly that; do not switch the flags over to Kind.

// SessionActivity pairs one session's facts with their verdict.
type SessionActivity struct {
	Facts   sessionfacts.ActivityFacts
	Verdict sessionfacts.ActivityVerdict
}

// SessionActivityBatchResult is the batch reader's answer: the per-id
// verdicts plus the lock-file-stem reverse map (decision 11): several real
// ids sanitise into one lock-file name (R7C-2/R8C-8), and locks/reap/prune
// need stem -> real ids to never rebuild their own mapping.
type SessionActivityBatchResult struct {
	ByID map[string]SessionActivity
	// LockStems maps sessionfacts.SessionLockStem(id) to the requested ids that
	// sanitise to it.
	LockStems map[string][]string
}
