// Package interrupt holds the coordinator's cancellation half (task #114,
// cancellation slice): per-session Cancel/CancelTurn, the transitive
// stopTree walk, the process-wide CancelAll with its callback join, and
// queue clearing. Pure code move from package agent
// (coordinator_interrupt.go); the coordinator hosts these through the
// narrow Tree and Shutdown ports below.
package interrupt

import (
	"context"
	"log/slog"
	"time"
)

// Cancel is the full Stop: stopTree(sessionID).
func Cancel(c Tree, sessionID string) {
	stopTree(c, sessionID)
}

// CancelTurn cancels only sessionID's live generation -- no job stop, tree walk,
// wake zeroing or auto-resume suspension. See Coordinator.CancelTurn.
func CancelTurn(c Tree, sessionID string) {
	if ag := c.AgentFor(sessionID); ag != nil {
		ag.Cancel(sessionID)
	}
}

// stopTree is the body of Stop for sessionID: jobs, delegation tree, mailboxes,
// auto-resume suspension and wake zeroing. Rerun also uses it for the child
// tree of a voided delegation.
func stopTree(c Tree, sessionID string) {
	// Phase-4 step 4 (doc sec.3.8): Stop is transitive -- the batch
	// delegation-tree walk collects sessionID's live delegation child ids
	// from the batch facts and, for EACH id, cancels the owner scope the
	// same way (sessionID is usually the PARENT whose tool call started a
	// delegation, but Cancel is also called on a child session id
	// directly). A session with no running delegation children degenerates
	// to the single-id behavior. The root stays in the set even if the fact
	// read is incomplete.
	ids := []string{sessionID}
	{
		facts := c.BatchCutoverFacts()
		readCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		nodes, err := facts.LiveDelegationNodes(readCtx, sessionID)
		cancel()
		seen := map[string]struct{}{sessionID: {}}
		for _, node := range nodes {
			if node.ChildSessionID != "" {
				if _, exists := seen[node.ChildSessionID]; !exists {
					seen[node.ChildSessionID] = struct{}{}
					ids = append(ids, node.ChildSessionID)
				}
			}
		}
		if err != nil {
			slog.Error("coordinator.Cancel: failed to read batch delegation owners", "session_id", sessionID, "err", err)
		}
	}
	c.StopBatchOwners(ids)
	for _, id := range ids {
		// Task #1054: a delegated child session's live generation runs on
		// its registered driver, never c.currentAgent (task #1049) --
		// routing through agentFor is the same choke point wakeSession
		// uses, so Cancel on a child id actually reaches the SessionAgent
		// that owns its mailbox instead of silently finding an untouched
		// one on c.currentAgent (agent_control.go's genCancel == nil
		// branch: no error, no log, just nothing happens).
		if ag := c.AgentFor(id); ag != nil {
			ag.Cancel(id)
		}
		// Doc sec.3.4's web session policy: after a Stop, automatic turns
		// are suspended until the next human message. The suspension is a
		// per-session state of its own (the arbiter state's suspended
		// flag), separate from
		// the bg-shell cap counter; the human-message reset path
		// (ResetAutoResumeCounter) clears both.
		c.SuspendAutoResume(id)
		// A Stop ends the await_tasks sleep too; its max_wait schedule is
		// cancelled so no uncancelled once schedule keeps the run open.
		c.ClearSleepAll(id)
	}
	// Doc sec.3.4/3.8: zero the wake bit on every already-terminal
	// (pending/done) debt row across the whole stopped tree, closing the
	// race where work finished with wake=1 a moment before Stop but its
	// notice was not yet reacted to -- a stopped delegation's child must
	// never get a turn out of that race. Batch-only: every owner captured
	// from the union above.
	if store := c.ReactionStore(); store != nil {
		zeroCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		if err := store.BatchReactionSetWakeZeroForOwners(zeroCtx, ids); err != nil {
			slog.Error("coordinator.Cancel: failed to zero batch wake for stopped tree", "session_id", sessionID, "err", err)
		}
		cancel()
	}
	// A stopped child is registered for the recheck pass (the retained
	// release-shaped retry): its own work is cancelled silently and the idle
	// mailbox may fire no release hook.
	for _, id := range ids {
		c.AddToRecheckSet(id)
	}
}

// ClearQueue clears sessionID's pending queue on the coordinator's current
// agent.
func ClearQueue(c Tree, sessionID string) {
	c.CurrentAgent().ClearQueue(sessionID)
}
