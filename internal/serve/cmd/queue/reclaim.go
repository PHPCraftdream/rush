package queue

import (
	"cmp"
	"context"
	"fmt"

	"github.com/PHPCraftdream/rush/internal/kit/fs/filelock"
	"github.com/PHPCraftdream/rush/internal/session/proc/sessionlock"
)

// RunSessionID is the session the task's `rush run` uses: its own, else the
// worktree slug (which `rush run --worktree` defaults to), else the task id.
func (t Task) RunSessionID() string {
	return cmp.Or(t.SessionID, t.Worktree, t.ID)
}

// ReclaimAbandoned is ReclaimRunning for the rows whose run is really gone: a
// runner can die and leave its `rush run` working. A row whose session lock is
// held, or cannot be probed, stays running; kept lists those ids.
//
// A row abandoned more than maxReclaims times in a row is failed. A reclaimed
// row for which promptStored is true resumes its session without the prompt.
func (s *Service) ReclaimAbandoned(ctx context.Context, dataDir string, promptStored func(context.Context, Task) bool) (reclaimed int64, kept []string, err error) {
	running, err := s.List(ctx, StatusRunning)
	if err != nil {
		return 0, nil, fmt.Errorf("list running tasks: %w", err)
	}
	ws, home := s.ownershipArgs()
	var dead []Task
	for _, task := range running {
		if task.WorkspaceRoot != ws && (task.WorkspaceRoot != "" || home != 1) {
			continue // another checkout's row
		}
		status, _ := filelock.ProbeShared(sessionlock.SessionLockPath(dataDir, task.RunSessionID()))
		if status != filelock.LockStatusDead {
			kept = append(kept, task.ID)
			continue
		}
		if reclaimCount(task.ExitReason) >= maxReclaims {
			reason := fmt.Sprintf("abandoned by %d runs in a row", maxReclaims+1)
			if err := s.UpdateStatus(ctx, task.ID, StatusFailed, task.Cost, task.Tokens, reason); err != nil {
				return 0, kept, fmt.Errorf("fail abandoned task %s: %w", task.ID, err)
			}
			continue
		}
		dead = append(dead, task)
	}
	reclaimed, err = s.ReclaimRunning(ctx, kept...)
	if err != nil {
		return reclaimed, kept, err
	}
	for _, task := range dead {
		wait := ""
		if promptStored != nil && promptStored(ctx, task) {
			wait = waitReasonResume
		}
		// The count survives the next claim in exit_reason.
		if _, err := s.db.ExecContext(ctx,
			"UPDATE queue_tasks SET exit_reason = ?, wait_reason = ? WHERE id = ? AND status = 'pending'",
			fmt.Sprintf(reclaimedFormat, reclaimCount(task.ExitReason)+1), wait, task.ID,
		); err != nil {
			return reclaimed, kept, fmt.Errorf("mark reclaimed task %s: %w", task.ID, err)
		}
	}
	return reclaimed, kept, nil
}

const (
	maxReclaims      = 3
	reclaimedFormat  = "reclaimed %d"
	waitReasonResume = "resume"
)

// reclaimCount parses the marker ReclaimAbandoned leaves; a finished attempt
// overwrites it, which resets the count.
func reclaimCount(exitReason string) int {
	var n int
	if _, err := fmt.Sscanf(exitReason, reclaimedFormat, &n); err != nil {
		return 0
	}
	return n
}

// ReclaimRunning resets every task stuck in 'running' back to 'pending' so a
// future `queue run` can pick it up again, clearing the run-scoped fields
// (cost/tokens/exit_reason/started_at/finished_at) left over from the
// abandoned attempt.
//
// Callers MUST call this only while holding the process-exclusive queue.lock
// OS lock (see acquireSpawnLock in internal/cmd/queue.go) — winning that lock
// is authoritative proof no other `queue run` is alive, because a live
// runner keeps the OS lock held for its entire run (flock/LockFileEx
// auto-releases only on process death, mirroring internal/session/lock.go's
// SessionLock). Given that invariant, EVERY row still marked 'running' at
// this point necessarily belongs to a previous runner that died or was
// killed before it could write a final status; there is no live owner it
// could ever steal from.
//
// This deliberately does NOT use a per-task lease, heartbeat, runner ID, or
// any mtime/PID-based liveness threshold. Task #269 (see
// internal/session/lock.go's package doc) found that reclaiming a lock by
// "PID looks dead" or "mtime looks stale" can steal ownership from a holder
// that is merely busy on one long tool call (up to ~45 minutes is normal),
// producing two simultaneous owners. That failure mode requires multiple
// candidate owners racing a time/liveness guess. The queue has none: only
// one process can ever hold queue.lock at a time, so there is nothing for a
// threshold to disambiguate — the OS lock itself is the exact, zero-latency
// answer "is a previous runner still alive", with no window in which a
// healthy runner can be mistaken for a dead one.
//
// WS-1 (#1142 step C, P1): the UPDATE is ownership-filtered, so this only
// reclaims rows of THIS service's workspace. A foreign workspace's running
// row is left exactly as it is: if its runner is alive, that runner holds its
// own OS lock and will finish the row itself; if it is orphaned, it is the
// other checkout's backlog to reclaim, not this one's — the same ownership
// predicate as ClaimPending (and session.Owns).
//
// keep names rows to leave running (see ReclaimAbandoned).
func (s *Service) ReclaimRunning(ctx context.Context, keep ...string) (int64, error) {
	if err := s.ensure(ctx); err != nil {
		return 0, err
	}
	ws, home := s.ownershipArgs()
	args := []any{ws, home}
	except := ""
	for _, id := range keep {
		except += " AND id <> ?"
		args = append(args, id)
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE queue_tasks
		    SET status = 'pending', cost = 0, tokens = 0, exit_reason = '',
		        started_at = NULL, finished_at = NULL, wait_reason = '', due_at = NULL
		  WHERE status = 'running'`+ownershipFilter+except,
		args...,
	)
	if err != nil {
		return 0, fmt.Errorf("reclaim running tasks: %w", err)
	}
	return res.RowsAffected()
}
