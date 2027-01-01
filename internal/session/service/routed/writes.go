package routed

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	coresession "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/treestore"
)

// Writes of a session row, its roles and launch requirements go to the
// database holding the session.

// write runs one write under at most one tree lease.
func (s *Service) write(ctx context.Context, sessionID string, f func(store) error) error {
	svc, release, err := s.onWrite(ctx, sessionID)
	if err != nil {
		return err
	}
	defer release()
	return f(svc)
}

// CreateTitleSession creates the title child in its parent's database.
func (s *Service) CreateTitleSession(ctx context.Context, parentID string) (out coresession.Session, err error) {
	err = s.write(ctx, parentID, func(t store) error {
		out, err = t.CreateTitleSession(ctx, parentID)
		return err
	})
	return out, err
}

func (s *Service) SetUsage(ctx context.Context, id string, promptTokens, completionTokens int64) error {
	return s.write(ctx, id, func(t store) error { return t.SetUsage(ctx, id, promptTokens, completionTokens) })
}

func (s *Service) SetSummaryAndUsage(ctx context.Context, id, summaryID string, promptTokens, completionTokens int64) error {
	return s.write(ctx, id, func(t store) error {
		return t.SetSummaryAndUsage(ctx, id, summaryID, promptTokens, completionTokens)
	})
}

func (s *Service) SetTodos(ctx context.Context, id string, todos []coresession.Todo, deleted []string) error {
	return s.write(ctx, id, func(t store) error { return t.SetTodos(ctx, id, todos, deleted) })
}

// IncrementCost with no delta is a read.
func (s *Service) IncrementCost(ctx context.Context, id string, delta float64) (out coresession.Session, err error) {
	if delta == 0 {
		return s.Get(ctx, id)
	}
	err = s.write(ctx, id, func(t store) error {
		out, err = t.IncrementCost(ctx, id, delta)
		return err
	})
	return out, err
}

func (s *Service) IncrementCostIfUnderMax(ctx context.Context, id string, delta, maxCost float64) (out coresession.Session, charged bool, err error) {
	if delta == 0 {
		out, err = s.Get(ctx, id)
		return out, err == nil, err
	}
	err = s.write(ctx, id, func(t store) error {
		out, charged, err = t.IncrementCostIfUnderMax(ctx, id, delta, maxCost)
		return err
	})
	return out, charged, err
}

func (s *Service) ResetCostBase(ctx context.Context, id string) error {
	return s.write(ctx, id, func(t store) error { return t.ResetCostBase(ctx, id) })
}

func (s *Service) RequestCancel(ctx context.Context, id string) error {
	return s.write(ctx, id, func(t store) error { return t.RequestCancel(ctx, id) })
}

func (s *Service) ClearCancelRequest(ctx context.Context, id string) error {
	return s.write(ctx, id, func(t store) error { return t.ClearCancelRequest(ctx, id) })
}

func (s *Service) CreatePendingInject(ctx context.Context, inject coresession.PendingInject) error {
	return s.write(ctx, inject.SessionID, func(t store) error { return t.CreatePendingInject(ctx, inject) })
}

func (s *Service) DeleteInterruptInject(ctx context.Context, sessionID, injectID string) error {
	return s.write(ctx, sessionID, func(t store) error { return t.DeleteInterruptInject(ctx, sessionID, injectID) })
}

// DrainPendingInjects consumes the session database's own rows.
func (s *Service) DrainPendingInjects(ctx context.Context, id string) (out []coresession.PendingInject, interrupt bool, err error) {
	err = s.write(ctx, id, func(t store) error {
		out, interrupt, err = t.DrainPendingInjects(ctx, id)
		return err
	})
	return out, interrupt, err
}

func (s *Service) StoreSessionCredentialRequirement(ctx context.Context, id string) error {
	return s.write(ctx, id, func(t store) error { return t.StoreSessionCredentialRequirement(ctx, id) })
}

func (s *Service) StoreSessionExecutionRequirement(ctx context.Context, id string, req coresession.SessionExecutionRequirement) error {
	return s.write(ctx, id, func(t store) error { return t.StoreSessionExecutionRequirement(ctx, id, req) })
}

func (s *Service) DeleteSessionExecutionRequirement(ctx context.Context, id string) error {
	return s.write(ctx, id, func(t store) error { return t.DeleteSessionExecutionRequirement(ctx, id) })
}

func (s *Service) UpdateModels(ctx context.Context, id string, smart, fast *coresession.ModelSlotUpdate) error {
	return s.write(ctx, id, func(t store) error { return t.UpdateModels(ctx, id, smart, fast) })
}

func (s *Service) UpdateWorkerReviewerModels(ctx context.Context, id string, worker, reviewer *coresession.ModelSlotUpdate) error {
	return s.write(ctx, id, func(t store) error { return t.UpdateWorkerReviewerModels(ctx, id, worker, reviewer) })
}

func (s *Service) UpdateReasoningEffort(ctx context.Context, id, smart, fast string) error {
	return s.write(ctx, id, func(t store) error { return t.UpdateReasoningEffort(ctx, id, smart, fast) })
}

func (s *Service) UpdateWorkerReviewerReasoningEffort(ctx context.Context, id, worker, reviewer string) error {
	return s.write(ctx, id, func(t store) error { return t.UpdateWorkerReviewerReasoningEffort(ctx, id, worker, reviewer) })
}

func (s *Service) UpdateSmartReasoningEffort(ctx context.Context, id, effort string) error {
	return s.write(ctx, id, func(t store) error { return t.UpdateSmartReasoningEffort(ctx, id, effort) })
}

func (s *Service) UpdateFastReasoningEffort(ctx context.Context, id, effort string) error {
	return s.write(ctx, id, func(t store) error { return t.UpdateFastReasoningEffort(ctx, id, effort) })
}

func (s *Service) UpdateWorkerReasoningEffort(ctx context.Context, id, effort string) error {
	return s.write(ctx, id, func(t store) error { return t.UpdateWorkerReasoningEffort(ctx, id, effort) })
}

func (s *Service) UpdateReviewerReasoningEffort(ctx context.Context, id, effort string) error {
	return s.write(ctx, id, func(t store) error { return t.UpdateReviewerReasoningEffort(ctx, id, effort) })
}

func (s *Service) UpdateSystemPrompt(ctx context.Context, id, prompt string) error {
	return s.write(ctx, id, func(t store) error { return t.UpdateSystemPrompt(ctx, id, prompt) })
}

func (s *Service) Rename(ctx context.Context, id, title string) error {
	return s.write(ctx, id, func(t store) error { return t.Rename(ctx, id, title) })
}

func (s *Service) SetEndedReason(ctx context.Context, id, reason string) error {
	return s.write(ctx, id, func(t store) error { return t.SetEndedReason(ctx, id, reason) })
}

func (s *Service) SetBudget(ctx context.Context, id string, maxCost float64, maxTokens, timeoutSec int64) error {
	return s.write(ctx, id, func(t store) error { return t.SetBudget(ctx, id, maxCost, maxTokens, timeoutSec) })
}

func (s *Service) LowerAgentDepth(ctx context.Context, id string, remaining int) error {
	return s.write(ctx, id, func(t store) error { return t.LowerAgentDepth(ctx, id, remaining) })
}

func (s *Service) BindAgentModelRole(ctx context.Context, id, role string) error {
	return s.write(ctx, id, func(t store) error { return t.BindAgentModelRole(ctx, id, role) })
}

func (s *Service) BindSessionRoleContract(ctx context.Context, id string, contract *coresession.RoleContract) error {
	return s.write(ctx, id, func(t store) error { return t.BindSessionRoleContract(ctx, id, contract) })
}

func (s *Service) BindRootRoleContract(ctx context.Context, id, logicalID string, contract *coresession.RoleContract) error {
	return s.write(ctx, id, func(t store) error { return t.BindRootRoleContract(ctx, id, logicalID, contract) })
}

// ResolveKnownID is an id lookup, by full id or hash prefix, that opens no tree.
func (s *Service) ResolveKnownID(ctx context.Context, value string) (string, error) {
	ids, err := s.tree.RegistrySessionIDs(ctx)
	if err != nil {
		return "", err
	}
	if value != "" && slices.Contains(ids, value) {
		return value, nil
	}
	var match string
	for _, id := range ids {
		if value == "" || !strings.HasPrefix(coresession.HashID(id), value) {
			continue
		}
		if match != "" {
			return "", fmt.Errorf("session id %q is ambiguous", value)
		}
		match = id
	}
	if match == "" {
		return "", fmt.Errorf("%w in a tree database: %q", treestore.ErrUnknownSession, value)
	}
	return match, nil
}

// DeleteDamaged is treestore.DeleteDamaged with the shared rows of its sessions;
// guard may refuse.
func (s *Service) DeleteDamaged(ctx context.Context, id string, guard func(ids []string) error) (ids []string, aside string, err error) {
	unlock, err := s.tree.LockDeletes(ctx)
	if err != nil {
		return nil, "", err
	}
	defer unlock()
	return s.tree.DeleteDamaged(ctx, id, func(ids []string) error {
		if err := guard(ids); err != nil {
			return err
		}
		return s.deleteSharedRows(ctx, ids, nil)
	})
}

// Delete of a tree session: intent in the registry, tree commit, shared cleanup,
// then registry completion. A crash leaves the intent for finishDeletes. A
// guarded intent is cancelled unless its tree commit is done.

func (s *Service) Delete(ctx context.Context, id string) error {
	return s.DeleteTreeGuarded(ctx, []string{id}, nil)
}

func (s *Service) DeleteTree(ctx context.Context, ids []string) error {
	return s.DeleteTreeGuarded(ctx, ids, nil)
}

// DeleteResidentGuarded deletes sessions of one tree. guard runs in that
// tree's write transaction and must read the tree's rows from tx. A queued task
// in shared also refuses the deletion.
func (s *Service) DeleteResidentGuarded(ctx context.Context, ids []string, guard func(context.Context, *sql.Tx) error) error {
	if err := s.tree.Unavailable(); err != nil {
		return err
	}
	var treeID string
	for _, id := range ids {
		found, err := s.tree.ResidentTree(ctx, id)
		if err != nil {
			return err
		}
		if found == "" || treeID != "" && found != treeID {
			return fmt.Errorf("session %q is not in the tree being deleted from", id)
		}
		treeID = found
	}
	if treeID == "" || guard == nil {
		return errors.New("guarded tree deletion needs sessions and a guard")
	}
	return s.deleteInTree(ctx, treeID, ids, guard, nil)
}

// DeleteChecked is Delete with check run in the transaction that removes the
// session's own rows. Unlike a guarded deletion it takes the queued work along.
func (s *Service) DeleteChecked(ctx context.Context, id string, check func(context.Context, *sql.Tx) error) error {
	if s.tree.Unavailable() == nil {
		treeID, err := s.tree.ResidentTree(ctx, id)
		if err != nil {
			return err
		}
		if treeID != "" {
			return s.deleteInTree(ctx, treeID, []string{id}, nil, check)
		}
	}
	return s.DeleteTreeGuarded(ctx, []string{id}, check)
}

// DeleteTreeGuarded refuses a tree session when guarded: its guard reads shared.
// Atomicity is per database.
func (s *Service) DeleteTreeGuarded(ctx context.Context, ids []string, guard func(context.Context, *sql.Tx) error) error {
	if s.tree.Unavailable() != nil {
		if err := s.refuse(ctx, ids...); err != nil {
			return err
		}
		return s.store.DeleteTreeGuarded(ctx, ids, guard)
	}
	var shared []string
	trees := map[string][]string{}
	for _, id := range ids {
		treeID, err := s.tree.ResidentTree(ctx, id)
		if err != nil {
			return err
		}
		if treeID == "" {
			shared = append(shared, id)
		} else {
			trees[treeID] = append(trees[treeID], id)
		}
	}
	if len(trees) == 0 {
		return s.store.DeleteTreeGuarded(ctx, ids, guard)
	}
	if guard != nil {
		return s.refuse(ctx, ids...)
	}
	for treeID, group := range trees {
		if err := s.deleteInTree(ctx, treeID, group, nil, nil); err != nil {
			return err
		}
	}
	return s.store.DeleteTree(ctx, shared)
}

func (s *Service) deleteInTree(ctx context.Context, treeID string, ids []string, guard, check func(context.Context, *sql.Tx) error) error {
	unlock, err := s.tree.LockDeletes(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	conns, release, err := s.tree.Lease(ctx, treeID)
	if err != nil {
		return err
	}
	defer release()
	t := coresession.OnHandles(s.store, conns.Write, conns.Read).(store)
	for _, id := range ids {
		if _, err := t.Get(ctx, id); err != nil {
			return fmt.Errorf("delete session tree transaction: %w", err)
		}
	}
	// A guarded intent is recorded only once the guard has passed, and marked:
	// no replay may delete on the strength of that old check.
	if guard == nil {
		if err := s.tree.AddDelete(ctx, treeID, ids); err != nil {
			return fmt.Errorf("record session deletion: %w", err)
		}
	}
	treeCommitted, err := s.finishDelete(ctx, treeID, ids, conns, release, guard, check, nil)
	if err != nil && !treeCommitted {
		if cancelErr := s.tree.CancelDelete(context.WithoutCancel(ctx), ids); cancelErr != nil {
			slog.Warn("Failed to cancel a session deletion", "tree_id", treeID, "error", cancelErr)
		}
	}
	return err
}

// finishDelete carries out a recorded deletion; every step may be repeated.
// treeCommitted reports whether the tree transaction committed.
func (s *Service) finishDelete(ctx context.Context, treeID string, ids []string, conns treestore.Conns, release func(), guard, check func(context.Context, *sql.Tx) error, guarded map[string]bool) (treeCommitted bool, err error) {
	t := coresession.OnHandles(s.store, conns.Write, conns.Read).(store)
	var present []string
	for _, id := range ids {
		switch _, err := t.Get(ctx, id); {
		case err == nil:
			present = append(present, id)
		case !errors.Is(err, sql.ErrNoRows):
			return false, err
		}
	}
	var sharedTx *sql.Tx
	cleanupGuarded := guarded
	if guard != nil && cleanupGuarded == nil {
		cleanupGuarded = make(map[string]bool, len(ids))
	}
	wrappedGuard := check
	if guard != nil {
		wrappedGuard = func(ctx context.Context, tx *sql.Tx) error {
			if sharedTx != nil {
				_ = sharedTx.Rollback()
				sharedTx = nil
			}
			return guard(ctx, tx)
		}
	}
	prepareDelete := func(ctx context.Context) error {
		if guard != nil {
			for _, id := range ids {
				cleanupGuarded[id] = true
			}
			var err error
			sharedTx, err = s.lockAndCheckQueued(ctx, ids)
			if err != nil {
				return err
			}
			if err := s.tree.AddGuardedDelete(ctx, treeID, ids); err != nil {
				_ = sharedTx.Rollback()
				sharedTx = nil
				return fmt.Errorf("record session deletion: %w", err)
			}
		}
		return nil
	}
	if len(present) > 0 {
		err = coresession.DeleteTreeSessions(ctx, t, present, wrappedGuard, prepareDelete)
	} else {
		err = prepareDelete(ctx)
	}
	if err != nil {
		if sharedTx != nil {
			_ = sharedTx.Rollback()
		}
		return treeCommitted, err
	}
	// Tree commit completed; shared cleanup is replayable from the intent.
	ctx = context.WithoutCancel(ctx)
	if sharedTx != nil {
		if err := s.deleteSharedRowsTx(ctx, sharedTx, ids, cleanupGuarded); err != nil {
			return true, err
		}
	} else if err := s.deleteSharedRows(ctx, ids, cleanupGuarded); err != nil {
		return true, err
	}
	var left int
	if err := conns.Write.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions`).Scan(&left); err != nil {
		return true, err
	}
	release()
	if err := s.tree.CommitDelete(ctx, treeID, ids, left == 0); err != nil {
		return true, fmt.Errorf("remove the registry entries of deleted sessions: %w", err)
	}
	if err := s.tree.DropTrees(ctx); err != nil {
		slog.Warn("Failed to remove deleted tree folders", "error", err)
	}
	return true, nil
}

func (s *Service) deleteSharedRows(ctx context.Context, ids []string, guarded map[string]bool) error {
	tx, err := s.shared.Write.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	return s.deleteSharedRowsTx(ctx, tx, ids, guarded)
}

func (s *Service) deleteSharedRowsTx(ctx context.Context, tx *sql.Tx, ids []string, guarded map[string]bool) error {
	defer tx.Rollback() //nolint:errcheck
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `DELETE FROM session_permissions WHERE session_id = ?`, id); err != nil {
			return fmt.Errorf("delete shared rows of session %q: %w", id, err)
		}
		query := `DELETE FROM queue_tasks WHERE session_id = ?`
		if guarded[id] {
			query += ` AND status NOT IN ('pending','running')`
		}
		if _, err := tx.ExecContext(ctx, query, id); err != nil {
			return fmt.Errorf("delete shared rows of session %q: %w", id, err)
		}
	}
	return tx.Commit()
}

func (s *Service) lockAndCheckQueued(ctx context.Context, ids []string) (*sql.Tx, error) {
	tx, err := s.shared.Write.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM session_permissions WHERE 0`); err != nil {
		_ = tx.Rollback()
		return nil, fmt.Errorf("lock shared rows: %w", err)
	}
	for _, id := range ids {
		var queued int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM queue_tasks WHERE session_id = ? AND status IN ('pending','running')`, id).Scan(&queued); err != nil {
			_ = tx.Rollback()
			return nil, fmt.Errorf("read queued tasks of session %q: %w", id, err)
		}
		if queued > 0 {
			_ = tx.Rollback()
			return nil, fmt.Errorf("session %q has a queued task", id)
		}
	}
	return tx, nil
}

// finishDeletes completes deletions a dead process left, and removes folders
// that were still open. Failures are retried by a later call.
func (s *Service) finishDeletes(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	left, err := s.tree.HasUnfinishedDeletes(ctx)
	if err != nil {
		slog.Warn("Failed to look for unfinished session deletions", "error", err)
	}
	if !left {
		return
	}
	unlock, err := s.tree.LockDeletes(ctx)
	if err != nil {
		slog.Warn("Failed to finish session deletions", "error", err)
		return
	}
	defer unlock()
	pending, err := s.tree.PendingDeletes(ctx)
	if err != nil {
		slog.Warn("Failed to list unfinished session deletions", "error", err)
	}
	guarded, err := s.tree.GuardedDeletes(ctx)
	if err != nil {
		slog.Warn("Failed to list unfinished session deletions", "error", err)
		return
	}
	for treeID, ids := range pending {
		if err := s.replayDelete(ctx, treeID, ids, guarded); err != nil {
			slog.Warn("Failed to finish a session deletion", "tree_id", treeID, "error", err)
		}
	}
	if err := s.tree.DropTrees(ctx); err != nil {
		slog.Warn("Failed to remove deleted tree folders", "error", err)
	}
}

func (s *Service) replayDelete(ctx context.Context, treeID string, ids []string, guarded map[string]bool) error {
	conns, release, err := s.tree.Lease(ctx, treeID)
	if err != nil {
		return err
	}
	defer release()
	ids, err = s.cancelGuarded(ctx, ids, guarded, conns)
	if err != nil || len(ids) == 0 {
		return err
	}
	_, err = s.finishDelete(ctx, treeID, ids, conns, release, nil, nil, guarded)
	// Adopted since the request: the deletion is refused for good.
	if errors.Is(err, coresession.ErrSessionHasActiveAdoption) {
		return errors.Join(err, s.tree.CancelDelete(ctx, ids))
	}
	return err
}

// cancelGuarded drops the guarded intents of sessions still in the tree and
// returns the ids to finish. The next cleanup checks a kept session again.
func (s *Service) cancelGuarded(ctx context.Context, ids []string, guarded map[string]bool, conns treestore.Conns) ([]string, error) {
	t := coresession.OnHandles(s.store, conns.Write, conns.Read).(store)
	var finish, cancelled []string
	for _, id := range ids {
		if guarded[id] {
			_, err := t.Get(ctx, id)
			if err == nil {
				cancelled = append(cancelled, id)
				continue
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
		}
		finish = append(finish, id)
	}
	if len(cancelled) == 0 {
		return finish, nil
	}
	return finish, s.tree.CancelDelete(ctx, cancelled)
}

// Finalization of a tree session: its records are in the tree, and authorities
// lease it per operation.

func (s *Service) lease(sessionID string) coresession.TreeLease {
	return func(ctx context.Context) (*sql.DB, func(), error) {
		conns, release, err := s.tree.Route(ctx, sessionID, s.shared)
		if err != nil {
			return nil, nil, err
		}
		return conns.Write, release, nil
	}
}

func (s *Service) WithFinalizationTx(ctx context.Context, id string, accept func(*sql.Tx) error) error {
	return s.write(ctx, id, func(t store) error { return t.WithFinalizationTx(ctx, id, accept) })
}

func (s *Service) BindAgentFinalization(ctx context.Context, identity coresession.AgentFinalizationIdentity) (out *coresession.AgentFinalizationAuthority, err error) {
	err = s.write(ctx, identity.SessionID, func(t store) error {
		out, err = t.BindAgentFinalization(ctx, identity)
		if err == nil && t != s.store {
			out = out.InTree(s.lease(identity.SessionID))
		}
		return err
	})
	return out, err
}

func (s *Service) PrepareAgentFinalizationQueue(ctx context.Context, rowID string, data coresession.SessionAgentCallData) (out *coresession.AgentFinalizationQueuePreparation, err error) {
	err = s.write(ctx, data.SessionID, func(t store) error {
		out, err = t.PrepareAgentFinalizationQueue(ctx, rowID, data)
		if err == nil && t != s.store {
			out.Through(s)
		}
		return err
	})
	return out, err
}
