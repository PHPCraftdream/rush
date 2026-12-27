package turnstep

// The mid-turn peak-hours watcher was removed in task #56: the peak-hours
// gate is pre-flight only (buildCall plus the summarize/sub-agent
// pre-checks), so a window opening mid-turn never aborts a running stream.

import (
	"context"
	"sync"
	"time"

	"github.com/PHPCraftdream/rush/internal/store/message"
)

// turnUINotifier decouples the token arrival rate from the UI render rate
// during a turn: it holds at most one pending snapshot (latest-value
// semantics) and a ticker goroutine drains it at ~20fps, publishing through
// a.messages.Notify. Split out of agent_turn.go's runTurn when the
// 1000-line limit landed. Owns latestMsgCh outright; only READS the two
// things it shares with the rest of runTurn -- sessionLock and the current
// assistant message -- never owns them.
type turnUINotifier struct {
	notifyMsg func(msg message.Message)
	genCtx    context.Context

	sessionLock *sync.Mutex
	assistant   **message.Message

	latestMsgCh chan message.Message
	// pubMu covers "take the pending snapshot and publish it", so drainPending
	// can wait out a snapshot the ticker already took but has not published.
	pubMu sync.Mutex
}

func NewTurnUINotifier(genCtx context.Context, sessionLock *sync.Mutex, assistant **message.Message, notifyMsg func(msg message.Message)) *turnUINotifier {
	return &turnUINotifier{
		notifyMsg:   notifyMsg,
		genCtx:      genCtx,
		sessionLock: sessionLock,
		assistant:   assistant,
		latestMsgCh: make(chan message.Message, 1),
	}
}

// Start launches the draining ticker goroutine. Unlike turnCheckpointWriter
// and peakHoursWatcher this has no configuration to be absent under -- a
// turn always wants its streaming visible -- so there is no nil-check fast
// path, and the goroutine exits only when genCtx is done.
func (n *turnUINotifier) Start() {
	go func() {
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-n.genCtx.Done():
				// Flush any final pending snapshot before exiting.
				n.publishPending()
				return
			case <-ticker.C:
				n.publishPending()
			}
		}
	}()
}

// publishPending publishes the pending snapshot, if any. Taking it and
// publishing it is one step under pubMu, so drainPending can wait out a
// snapshot already taken but not yet published.
func (n *turnUINotifier) publishPending() {
	n.pubMu.Lock()
	defer n.pubMu.Unlock()
	select {
	case msg := <-n.latestMsgCh:
		n.notifyMsg(msg)
	default:
	}
}

// Notify enqueues the latest assistant snapshot for the ticker goroutine.
// It never blocks: if the channel already has a pending snapshot, the old
// one is discarded and replaced with the newest state.
func (n *turnUINotifier) Notify() error {
	n.sessionLock.Lock()
	if *n.assistant == nil {
		n.sessionLock.Unlock()
		return nil
	}
	msg := (*n.assistant).Clone()
	n.sessionLock.Unlock()
	select {
	case n.latestMsgCh <- msg:
	default:
		// Channel full — discard stale snapshot and enqueue fresh one.
		select {
		case <-n.latestMsgCh:
		default:
		}
		select {
		case n.latestMsgCh <- msg:
		default:
		}
	}
	return nil
}

// DrainPending discards any snapshot still queued for the ticker goroutine.
// runTurn calls this right before persisting the assistant message's final
// state, so the ticker cannot publish a stale snapshot racing behind the
// authoritative write. It also waits for a snapshot the ticker already took
// and is publishing, so nothing stale lands after it returns.
func (n *turnUINotifier) DrainPending() {
	n.pubMu.Lock()
	defer n.pubMu.Unlock()
	select {
	case <-n.latestMsgCh:
	default:
	}
}

// EditDistance is the Levenshtein distance of two strings, byte-wise.
func EditDistance(a, b string) int {
	if a == b {
		return 0
	}
	prev := make([]int, len(b)+1)
	curr := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		curr[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			curr[j] = min(prev[j]+1, curr[j-1]+1, prev[j-1]+cost)
		}
		prev, curr = curr, prev
	}
	return prev[len(b)]
}
