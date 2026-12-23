package routed

import (
	"context"
	"database/sql"
	"time"

	coresession "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/message"
)

// Writes that are not routed yet. In the shared store an UPDATE of a tree
// session changes no row and reports success, so each one is refused.

func (s *Service) refuse(ctx context.Context, sessionIDs ...string) error {
	return s.tree.RefuseTree(ctx, s.shared, sessionIDs...)
}

// refuseNew guards an id about to be created. The service itself refuses it
// when the registry cannot be used.
func (s *Service) refuseNew(ctx context.Context, sessionIDs ...string) error {
	return s.tree.RefuseResident(ctx, sessionIDs...)
}

func (s *Service) CreateWithID(ctx context.Context, id, title string) (coresession.Session, error) {
	if err := s.refuseNew(ctx, id); err != nil {
		return coresession.Session{}, err
	}
	return s.store.CreateWithID(ctx, id, title)
}

func (s *Service) CreateWithIDAndOrigin(ctx context.Context, id, title string, origin message.Origin) (coresession.Session, error) {
	if err := s.refuseNew(ctx, id); err != nil {
		return coresession.Session{}, err
	}
	return s.store.CreateWithIDAndOrigin(ctx, id, title, origin)
}

func (s *Service) CreateTitleSession(ctx context.Context, parentID string) (coresession.Session, error) {
	if err := s.refuseNew(ctx, parentID); err != nil {
		return coresession.Session{}, err
	}
	return s.store.CreateTitleSession(ctx, parentID)
}

func (s *Service) CreateTaskSession(ctx context.Context, toolCallID, parentID, title string) (coresession.Session, error) {
	if err := s.refuseNew(ctx, toolCallID, parentID); err != nil {
		return coresession.Session{}, err
	}
	return s.store.CreateTaskSession(ctx, toolCallID, parentID, title)
}

func (s *Service) CreateTaskSessionWithAgentDepth(ctx context.Context, callID, parentID, title string, remaining int) (coresession.Session, error) {
	if err := s.refuseNew(ctx, callID, parentID); err != nil {
		return coresession.Session{}, err
	}
	return s.store.CreateTaskSessionWithAgentDepth(ctx, callID, parentID, title, remaining)
}

func (s *Service) ForkSession(ctx context.Context, srcID, title string) (coresession.Session, error) {
	if err := s.refuse(ctx, srcID); err != nil {
		return coresession.Session{}, err
	}
	return s.store.ForkSession(ctx, srcID, title)
}

func (s *Service) ForkSessionTx(ctx context.Context, srcID string, o coresession.ForkOptions) (coresession.Session, int, error) {
	if err := s.refuse(ctx, srcID, o.NewID, o.ParentID); err != nil {
		return coresession.Session{}, 0, err
	}
	return s.store.ForkSessionTx(ctx, srcID, o)
}

func (s *Service) SetUsage(ctx context.Context, id string, promptTokens, completionTokens int64) error {
	if err := s.refuse(ctx, id); err != nil {
		return err
	}
	return s.store.SetUsage(ctx, id, promptTokens, completionTokens)
}

func (s *Service) SetSummaryAndUsage(ctx context.Context, id, summaryID string, promptTokens, completionTokens int64) error {
	if err := s.refuse(ctx, id); err != nil {
		return err
	}
	return s.store.SetSummaryAndUsage(ctx, id, summaryID, promptTokens, completionTokens)
}

func (s *Service) SetTodos(ctx context.Context, id string, todos []coresession.Todo, deleted []string) error {
	if err := s.refuse(ctx, id); err != nil {
		return err
	}
	return s.store.SetTodos(ctx, id, todos, deleted)
}

// IncrementCost with no delta is a read.
func (s *Service) IncrementCost(ctx context.Context, id string, delta float64) (coresession.Session, error) {
	if delta == 0 {
		return s.Get(ctx, id)
	}
	if err := s.refuse(ctx, id); err != nil {
		return coresession.Session{}, err
	}
	return s.store.IncrementCost(ctx, id, delta)
}

func (s *Service) IncrementCostIfUnderMax(ctx context.Context, id string, delta, maxCost float64) (coresession.Session, bool, error) {
	if delta == 0 {
		sess, err := s.Get(ctx, id)
		return sess, err == nil, err
	}
	if err := s.refuse(ctx, id); err != nil {
		return coresession.Session{}, false, err
	}
	return s.store.IncrementCostIfUnderMax(ctx, id, delta, maxCost)
}

func (s *Service) ResetCostBase(ctx context.Context, id string) error {
	if err := s.refuse(ctx, id); err != nil {
		return err
	}
	return s.store.ResetCostBase(ctx, id)
}

func (s *Service) Delete(ctx context.Context, id string) error {
	if err := s.refuse(ctx, id); err != nil {
		return err
	}
	return s.store.Delete(ctx, id)
}

func (s *Service) RequestCancel(ctx context.Context, id string) error {
	if err := s.refuse(ctx, id); err != nil {
		return err
	}
	return s.store.RequestCancel(ctx, id)
}

func (s *Service) ClearCancelRequest(ctx context.Context, id string) error {
	if err := s.refuse(ctx, id); err != nil {
		return err
	}
	return s.store.ClearCancelRequest(ctx, id)
}

func (s *Service) StoreSessionCredentialRequirement(ctx context.Context, id string) error {
	if err := s.refuse(ctx, id); err != nil {
		return err
	}
	return s.store.StoreSessionCredentialRequirement(ctx, id)
}

func (s *Service) DeleteSessionExecutionRequirement(ctx context.Context, id string) error {
	if err := s.refuse(ctx, id); err != nil {
		return err
	}
	return s.store.DeleteSessionExecutionRequirement(ctx, id)
}

func (s *Service) UpdateModels(ctx context.Context, id string, smart, fast *coresession.ModelSlotUpdate) error {
	if err := s.refuse(ctx, id); err != nil {
		return err
	}
	return s.store.UpdateModels(ctx, id, smart, fast)
}

func (s *Service) UpdateWorkerReviewerModels(ctx context.Context, id string, worker, reviewer *coresession.ModelSlotUpdate) error {
	if err := s.refuse(ctx, id); err != nil {
		return err
	}
	return s.store.UpdateWorkerReviewerModels(ctx, id, worker, reviewer)
}

func (s *Service) UpdateReasoningEffort(ctx context.Context, id, smart, fast string) error {
	if err := s.refuse(ctx, id); err != nil {
		return err
	}
	return s.store.UpdateReasoningEffort(ctx, id, smart, fast)
}

func (s *Service) UpdateWorkerReviewerReasoningEffort(ctx context.Context, id, worker, reviewer string) error {
	if err := s.refuse(ctx, id); err != nil {
		return err
	}
	return s.store.UpdateWorkerReviewerReasoningEffort(ctx, id, worker, reviewer)
}

func (s *Service) UpdateSmartReasoningEffort(ctx context.Context, id, effort string) error {
	if err := s.refuse(ctx, id); err != nil {
		return err
	}
	return s.store.UpdateSmartReasoningEffort(ctx, id, effort)
}

func (s *Service) UpdateFastReasoningEffort(ctx context.Context, id, effort string) error {
	if err := s.refuse(ctx, id); err != nil {
		return err
	}
	return s.store.UpdateFastReasoningEffort(ctx, id, effort)
}

func (s *Service) UpdateWorkerReasoningEffort(ctx context.Context, id, effort string) error {
	if err := s.refuse(ctx, id); err != nil {
		return err
	}
	return s.store.UpdateWorkerReasoningEffort(ctx, id, effort)
}

func (s *Service) UpdateReviewerReasoningEffort(ctx context.Context, id, effort string) error {
	if err := s.refuse(ctx, id); err != nil {
		return err
	}
	return s.store.UpdateReviewerReasoningEffort(ctx, id, effort)
}

func (s *Service) UpdateSystemPrompt(ctx context.Context, id, prompt string) error {
	if err := s.refuse(ctx, id); err != nil {
		return err
	}
	return s.store.UpdateSystemPrompt(ctx, id, prompt)
}

func (s *Service) Rename(ctx context.Context, id, title string) error {
	if err := s.refuse(ctx, id); err != nil {
		return err
	}
	return s.store.Rename(ctx, id, title)
}

func (s *Service) SetEndedReason(ctx context.Context, id, reason string) error {
	if err := s.refuse(ctx, id); err != nil {
		return err
	}
	return s.store.SetEndedReason(ctx, id, reason)
}

func (s *Service) SetBudget(ctx context.Context, id string, maxCost float64, maxTokens, timeoutSec int64) error {
	if err := s.refuse(ctx, id); err != nil {
		return err
	}
	return s.store.SetBudget(ctx, id, maxCost, maxTokens, timeoutSec)
}

func (s *Service) LowerAgentDepth(ctx context.Context, id string, remaining int) error {
	if err := s.refuse(ctx, id); err != nil {
		return err
	}
	return s.store.LowerAgentDepth(ctx, id, remaining)
}

func (s *Service) BindAgentModelRole(ctx context.Context, id, role string) error {
	if err := s.refuse(ctx, id); err != nil {
		return err
	}
	return s.store.BindAgentModelRole(ctx, id, role)
}

func (s *Service) BindSessionRoleContract(ctx context.Context, id string, contract *coresession.RoleContract) error {
	if err := s.refuse(ctx, id); err != nil {
		return err
	}
	return s.store.BindSessionRoleContract(ctx, id, contract)
}

func (s *Service) BindRootRoleContract(ctx context.Context, id, logicalID string, contract *coresession.RoleContract) error {
	if err := s.refuse(ctx, id); err != nil {
		return err
	}
	return s.store.BindRootRoleContract(ctx, id, logicalID, contract)
}

func (s *Service) StoreSessionExecutionRequirement(ctx context.Context, id string, req coresession.SessionExecutionRequirement) error {
	if err := s.refuse(ctx, id); err != nil {
		return err
	}
	return s.store.StoreSessionExecutionRequirement(ctx, id, req)
}

func (s *Service) CreatePendingInject(ctx context.Context, inject coresession.PendingInject) error {
	if err := s.refuse(ctx, inject.SessionID); err != nil {
		return err
	}
	return s.store.CreatePendingInject(ctx, inject)
}

func (s *Service) DrainPendingInjects(ctx context.Context, id string) ([]coresession.PendingInject, bool, error) {
	if err := s.refuse(ctx, id); err != nil {
		return nil, false, err
	}
	return s.store.DrainPendingInjects(ctx, id)
}

func (s *Service) ConsumeInterruptInjectAndEnqueue(ctx context.Context, id, injectID, key string, callData []byte) (*coresession.PendingInject, error) {
	if err := s.refuse(ctx, id); err != nil {
		return nil, err
	}
	return s.store.ConsumeInterruptInjectAndEnqueue(ctx, id, injectID, key, callData)
}

func (s *Service) ReconcileInterruptInjectEnqueue(ctx context.Context, inject coresession.PendingInject, key string) error {
	if err := s.refuse(ctx, inject.SessionID); err != nil {
		return err
	}
	return s.store.ReconcileInterruptInjectEnqueue(ctx, inject, key)
}

func (s *Service) EnqueueRunQueueEntry(ctx context.Context, key, id string, callData []byte) error {
	if err := s.refuse(ctx, id); err != nil {
		return err
	}
	return s.store.EnqueueRunQueueEntry(ctx, key, id, callData)
}

func (s *Service) LeaseRunQueueEntry(ctx context.Context, id, leasedBy string, ttl time.Duration) (*coresession.RunQueueEntry, error) {
	if err := s.refuse(ctx, id); err != nil {
		return nil, err
	}
	return s.store.LeaseRunQueueEntry(ctx, id, leasedBy, ttl)
}

func (s *Service) PurgeQueuedWorkForSession(ctx context.Context, id string) (coresession.PurgedQueuedWork, error) {
	if err := s.refuse(ctx, id); err != nil {
		return coresession.PurgedQueuedWork{}, err
	}
	return s.store.PurgeQueuedWorkForSession(ctx, id)
}

func (s *Service) WriteToOrphanOutbox(ctx context.Context, rowID, id string, callData []byte) error {
	if err := s.refuse(ctx, id); err != nil {
		return err
	}
	return s.store.WriteToOrphanOutbox(ctx, rowID, id, callData)
}

func (s *Service) WithFinalizationTx(ctx context.Context, id string, accept func(*sql.Tx) error) error {
	if err := s.refuse(ctx, id); err != nil {
		return err
	}
	return s.store.WithFinalizationTx(ctx, id, accept)
}

func (s *Service) BindAgentFinalization(ctx context.Context, identity coresession.AgentFinalizationIdentity) (*coresession.AgentFinalizationAuthority, error) {
	if err := s.refuse(ctx, identity.SessionID); err != nil {
		return nil, err
	}
	return s.store.BindAgentFinalization(ctx, identity)
}

func (s *Service) RestoreAgentFinalizationQueue(ctx context.Context, rowID string, data coresession.SessionAgentCallData) (coresession.AgentFinalizationContext, error) {
	if err := s.refuse(ctx, data.SessionID); err != nil {
		return coresession.AgentFinalizationContext{}, err
	}
	return s.store.RestoreAgentFinalizationQueue(ctx, rowID, data)
}

func (s *Service) PrepareAgentFinalizationQueue(ctx context.Context, rowID string, data coresession.SessionAgentCallData) (*coresession.AgentFinalizationQueuePreparation, error) {
	if err := s.refuse(ctx, data.SessionID); err != nil {
		return nil, err
	}
	return s.store.PrepareAgentFinalizationQueue(ctx, rowID, data)
}

func (s *Service) DeleteTree(ctx context.Context, ids []string) error {
	if err := s.refuse(ctx, ids...); err != nil {
		return err
	}
	return s.store.DeleteTree(ctx, ids)
}

func (s *Service) DeleteTreeGuarded(ctx context.Context, ids []string, guard func(context.Context, *sql.Tx) error) error {
	if err := s.refuse(ctx, ids...); err != nil {
		return err
	}
	return s.store.DeleteTreeGuarded(ctx, ids, guard)
}
