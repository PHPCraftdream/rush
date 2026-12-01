package turnstep

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/PHPCraftdream/rush/internal/agent/runtime/exec/drainctl"
	"github.com/PHPCraftdream/rush/internal/store/message"
)

// TurnCheckpointWriter is runTurn's mid-stream persistence mechanism (Fork
// patch: batch 8 — auto-checkpoint state. See CHANGELOG.fork.md section 6).
// Split out of agent_turn.go's runTurn when the 1000-line limit landed:
// unlike runTurn's other callbacks, this one owns a genuinely self-contained
// slice of state (its own generation counter, stop/done channels and write
// cancel) and only READS the two things runTurn shares with it — sessionLock
// and the current assistant message — never owns them.
//
// Invariant: sessionLock protects EVERY touch of the current assistant
// message — mutation, Clone(), and even a bare len(Parts)/pointer read —
// because this writer's goroutine and the streaming callbacks (OnTextDelta,
// OnReasoningDelta, OnToolInputStart, ...) run concurrently on separate
// goroutines. message.Message.Clone() has no synchronization of its own, so
// a snapshot must be taken while holding sessionLock.
//
// The lock must NEVER be held across messages.Update (the SQLite write):
// the writer takes the lock, clones a private snapshot, releases the lock,
// then calls Update on the snapshot without the lock held. Otherwise each
// checkpoint tick would stall the whole streaming loop for the duration of
// a disk write. OnStepFinish drains the ticker and stops the goroutine
// (via Stop()) before its final write; runTurn's own tail also calls
// Stop() defensively before touching the assistant message, in case
// agent.Stream returned before OnStepFinish ever ran (e.g. the very first
// provider call failed).
//
// generation fences concurrent checkpoint writes across turns: each Start()
// increments it, the goroutine captures the current value at launch, and
// Stop() returns only after observing the goroutine's done signal. This
// ensures a hung checkpoint from turn N cannot race with a new checkpoint
// from turn N+1, and that Stop()'s 5s timeout is reflected in the agent's
// runWg (see the P0-4 fix in Start()'s write-context comment). Mu
// synchronizes all access to Generation; there is no shared
// checkpointPartsLen — each generation tracks its own lastPartsLen locally.
//
// stopCh and doneCh are reborn on every step. Start() allocates a fresh
// pair and launches the ticker goroutine; Stop() closes stopCh — the
// goroutine's dedicated exit signal — then waits on doneCh for it to
// actually exit, then nils both so the next step starts clean. The exit
// signal MUST be a dedicated channel, NOT genCtx.Done(): genCtx stays alive
// for the whole body of Run (cancelled only by the deferred cancel() at
// runTurn's return), so relying on it would force Stop() to always hit its
// 5s backstop — the ~10s/turn stall this mechanism replaces. Start/Stop run
// on fantasy's single callback goroutine / the Run goroutine (never
// concurrent with each other); the ticker goroutine captures local channel
// refs at launch, so nil-ing the outer fields after stop does not affect
// it.
//
// Host fields carry the *sessionAgent-owned collaborators the writer reads
// (checkpoint interval config, runWg accounting, message persistence); the
// agent package's newTurnCheckpointWriter wires them (task #114).
type TurnCheckpointWriter struct {
	SessionID   string
	GenCtx      context.Context
	SessionLock *sync.Mutex

	// SessionLock and Assistant are runTurn's own -- shared with every other
	// streaming callback, never owned here. Assistant is a pointer to
	// runTurn's currentAssistant local so every read sees the latest value
	// PrepareStep/the streaming callbacks assign, exactly as a closure
	// capturing that local directly would.
	Assistant **message.Message

	// Stall is the turn's stall clock; each successful changed checkpoint
	// persist is a durable progress point.
	Stall *drainctl.StallClock

	// Interval is the host's checkpointInterval; <= 0 disables the writer.
	Interval time.Duration
	// RunWgAdd/RunWgDone register the ticker goroutine in the host's runWg
	// so a timeout reflects in stillBusy (P0-4).
	RunWgAdd  func()
	RunWgDone func()
	// UpdateMessage persists a snapshot to the host's message store.
	UpdateMessage func(ctx context.Context, snap message.Message) error

	Mu          sync.Mutex
	Generation  int64
	stopCh      chan struct{}
	doneCh      chan struct{}
	writeCancel context.CancelFunc
}

func (cp *TurnCheckpointWriter) Start() {
	if cp.Interval <= 0 || cp.stopCh != nil {
		return
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	cp.stopCh = stop
	cp.doneCh = done
	// Fence the checkpoint writer so a hung write from turn N
	// cannot race with a new writer from turn N+1. The goroutine
	// captures the current generation at launch; Stop() returns
	// only after observing the goroutine's done signal.
	cp.Mu.Lock()
	cp.Generation++
	myGeneration := cp.Generation
	cp.Mu.Unlock()
	// The generation context is deliberately cancellable by stop(), but has no
	// per-write deadline: each Update gets a fresh 30s budget from this parent.
	writeCtxParent, writeCancel := context.WithCancel(context.Background())
	cp.writeCancel = writeCancel
	// Register in runWg so a timeout reflects in stillBusy (P0-4).
	cp.RunWgAdd()
	go func() {
		defer cp.RunWgDone()
		defer close(done)
		defer writeCancel()
		ticker := time.NewTicker(cp.Interval)
		defer ticker.Stop()
		// Keep coalescing state LOCAL to this generation to eliminate
		// cross-generation races. Each writer tracks its own lastPartsLen and
		// only writes if there's new content since its last write.
		lastPartsLen := 0
		lastContentBytes := 0
		for {
			select {
			case <-stop:
				return
			case <-cp.GenCtx.Done():
				return
			case <-ticker.C:
				// stop() closes `stop` BEFORE cancelling writeCtx
				// (see its comment), so a tick that was already queued
				// while the previous write was blocked can become ready
				// in the SAME instant `stop` does — select's case order
				// above gives no priority, so it can pick ticker.C over
				// stop by chance. Re-checking non-blockingly here closes
				// that window: a write must never be attempted with a
				// writeCtx that stop() may have already
				// cancelled, since that write's failure would be
				// indistinguishable from any other cancellation to the
				// caller but still represents wasted, racy work the
				// goroutine was explicitly told to stop before reaching.
				select {
				case <-stop:
					return
				case <-cp.GenCtx.Done():
					return
				default:
				}
				cp.SessionLock.Lock()
				var snap message.Message
				haveSnap := false
				var currentPartsLen int
				var currentContentBytes int
				cp.Mu.Lock()
				isCurrentGen := myGeneration == cp.Generation
				cp.Mu.Unlock()
				if *cp.Assistant != nil && isCurrentGen {
					currentPartsLen = len((*cp.Assistant).Parts)
					currentContentBytes = checkpointContentBytes((*cp.Assistant).Parts)
					// Text and reasoning deltas grow existing parts without changing
					// the part count, so length alone misses streamed content.
					if currentContentBytes != lastContentBytes || currentPartsLen != lastPartsLen {
						snap = (*cp.Assistant).Clone()
						// Stamp the snapshot with THIS writer's generation
						// so the conditional update can reject it if a
						// newer writer already wrote (P1-3). The isCurrentGen
						// check above is not enough on its own: it runs
						// here, under sessionLock, while the DB write below
						// happens after the lock is released.
						snap.CheckpointGeneration = myGeneration
						snap.AddFinish(message.FinishReasonUnknown, "", "")
						for i := len(snap.Parts) - 1; i >= 0; i-- {
							if f, ok := snap.Parts[i].(message.Finish); ok {
								f.Partial = true
								snap.Parts[i] = f
								break
							}
						}
						haveSnap = true
					}
				}
				cp.SessionLock.Unlock()
				if haveSnap {
					// Each checkpoint attempt gets a fresh bounded budget, while
					// remaining cancellable by stop() through the parent.
					updateCtx, updateCancel := context.WithTimeout(writeCtxParent, 30*time.Second)
					// P0-4: stop() cancels writeCtxParent immediately to fence an
					// in-flight DB write.
					err := cp.UpdateMessage(updateCtx, snap)
					updateCancel()
					if err != nil {
						// Don't log cancelled errors as failures — they're
						// the expected outcome of stop() fencing.
						if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
							slog.Debug(
								"agent: checkpoint flush failed",
								"session_id", cp.SessionID,
								"message_id", snap.ID,
								"err", err,
							)
						}
					} else {
						// Update our local coalescing state and stall clock only
						// after the changed snapshot has been durably written.
						lastPartsLen = currentPartsLen
						lastContentBytes = currentContentBytes
						cp.Stall.MarkProgress()
					}
				}
			}
		}
	}()
}

func checkpointContentBytes(parts []message.ContentPart) int {
	var size int
	for _, part := range parts {
		switch content := part.(type) {
		case message.TextContent:
			size += len(content.Text)
		case message.ReasoningContent:
			size += len(content.Thinking)
		}
	}
	return size
}

// FenceFinalization prevents an old partial checkpoint from replacing a candidate.
func (cp *TurnCheckpointWriter) FenceFinalization() int64 {
	cp.Mu.Lock()
	defer cp.Mu.Unlock()
	cp.Generation++
	return cp.Generation
}

func (cp *TurnCheckpointWriter) Stop() {
	if cp.stopCh == nil {
		return
	}
	close(cp.stopCh)
	cp.stopCh = nil
	// Cancel the write's own context immediately rather than waiting out
	// the 5s grace below first (P0-4). A checkpoint write in flight when
	// stop is requested has nothing left to accomplish — the turn is
	// ending — so there is no reason to let it keep holding a DB
	// connection for up to 5 more seconds (or longer, unbounded, if the
	// underlying driver never itself times out) before this function
	// even starts waiting. If the goroutine is between ticks (not
	// writing), cancelling here is a harmless no-op; the ticker loop's
	// own <-stop case still handles the ordinary shutdown path.
	if cp.writeCancel != nil {
		cp.writeCancel()
		cp.writeCancel = nil
	}
	select {
	case <-cp.doneCh:
	case <-time.After(5 * time.Second):
		slog.Warn(
			"agent: checkpoint goroutine did not exit within 5s of stop signal",
			"session_id", cp.SessionID,
		)
	}
	cp.doneCh = nil
}
