// Package routed wraps session.Service for the per-tree store: reads by session
// id go to the database holding the session, and writes that cannot reach a tree
// database yet are refused with treestore.ErrNotRouted.
package routed

import (
	"context"
	"database/sql"

	coresession "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/treestore"
)

// store is the store-backed Service with every optional interface it implements.
type store interface {
	coresession.Service
	coresession.OriginCreator
	coresession.AgentDepthStore
	coresession.AgentModelRoleStore
	coresession.SessionRoleContractStore
	coresession.SessionRootRoleContractStore
	coresession.SessionExecutionRequirementStore
	coresession.FinalizationTransaction
	coresession.AgentFinalizationQueueService
	coresession.AgentFinalizationQueuePreparer
	DeleteTree(context.Context, []string) error
	DeleteTreeGuarded(context.Context, []string, func(context.Context, *sql.Tx) error) error
}

// Service routes by session id. What it does not override stays on shared.
type Service struct {
	store
	tree   *treestore.Store
	shared treestore.Conns
}

// Wrap routes svc through tree. Without the tree data switch svc is unchanged.
func Wrap(svc coresession.Service, tree *treestore.Store) coresession.Service {
	base, ok := svc.(store)
	write, reader, backed := coresession.Handles(svc)
	if !ok || !backed || !tree.Reserving() {
		return svc
	}
	return &Service{store: base, tree: tree, shared: treestore.Conns{Write: write, Read: reader}}
}

// Unwrap returns the shared-store Service.
func (s *Service) Unwrap() coresession.Service { return s.store }

// on returns the Service reading sessionID; call release once done with it.
func (s *Service) on(ctx context.Context, sessionID string) (store, func(), error) {
	conns, release, err := s.tree.RouteRead(ctx, sessionID, s.shared)
	if err != nil {
		return nil, nil, err
	}
	if conns.Write == s.shared.Write {
		return s.store, release, nil
	}
	return coresession.OnHandles(s.store, conns.Write, conns.Read).(store), release, nil
}

// read runs one read under at most one tree lease.
func read[T any](ctx context.Context, s *Service, sessionID string, f func(store) (T, error)) (T, error) {
	svc, release, err := s.on(ctx, sessionID)
	if err != nil {
		var zero T
		return zero, err
	}
	defer release()
	return f(svc)
}

func (s *Service) Get(ctx context.Context, id string) (coresession.Session, error) {
	return read(ctx, s, id, func(t store) (coresession.Session, error) { return t.Get(ctx, id) })
}

func (s *Service) ListSubSessions(ctx context.Context, parentID string) ([]coresession.Session, error) {
	return read(ctx, s, parentID, func(t store) ([]coresession.Session, error) { return t.ListSubSessions(ctx, parentID) })
}

func (s *Service) GetCallTreeActivity(ctx context.Context, rootID string) (coresession.CallTreeActivity, bool, error) {
	svc, release, err := s.on(ctx, rootID)
	if err != nil {
		return coresession.CallTreeActivity{}, false, err
	}
	defer release()
	return svc.GetCallTreeActivity(ctx, rootID)
}

// GetCallTreeActivityBatch leases one tree at a time; shared roots stay batched.
func (s *Service) GetCallTreeActivityBatch(ctx context.Context, rootIDs []string) (map[string]coresession.CallTreeActivity, error) {
	var shared []string
	trees := map[string]coresession.CallTreeActivity{}
	for _, id := range rootIDs {
		resident, err := s.tree.TreeResident(ctx, id)
		if s.tree.Unavailable() != nil {
			resident, err = false, nil
		}
		if err != nil {
			return nil, err
		}
		if !resident {
			shared = append(shared, id)
			continue
		}
		activity, ok, err := s.GetCallTreeActivity(ctx, id)
		if err != nil {
			return nil, err
		}
		if ok {
			trees[id] = activity
		}
	}
	out, err := s.store.GetCallTreeActivityBatch(ctx, shared)
	if err != nil {
		return nil, err
	}
	for id, activity := range trees {
		out[id] = activity
	}
	return out, nil
}

func (s *Service) SubtreeBudget(ctx context.Context, id string) (float64, error) {
	return read(ctx, s, id, func(t store) (float64, error) { return t.SubtreeBudget(ctx, id) })
}

func (s *Service) SubtreeSpent(ctx context.Context, id string) (float64, error) {
	return read(ctx, s, id, func(t store) (float64, error) { return t.SubtreeSpent(ctx, id) })
}

func (s *Service) SubtreeUpdatedAt(ctx context.Context, id string) (int64, error) {
	return read(ctx, s, id, func(t store) (int64, error) { return t.SubtreeUpdatedAt(ctx, id) })
}

func (s *Service) IsCancelRequested(ctx context.Context, id string) (bool, error) {
	return read(ctx, s, id, func(t store) (bool, error) { return t.IsCancelRequested(ctx, id) })
}

func (s *Service) PeekInterruptInject(ctx context.Context, id string) (*coresession.PendingInject, error) {
	return read(ctx, s, id, func(t store) (*coresession.PendingInject, error) { return t.PeekInterruptInject(ctx, id) })
}

func (s *Service) HasOutstandingRunQueueEntriesForSession(ctx context.Context, id string) (bool, error) {
	return read(ctx, s, id, func(t store) (bool, error) { return t.HasOutstandingRunQueueEntriesForSession(ctx, id) })
}

func (s *Service) GetSessionRoleContract(ctx context.Context, id string) (*coresession.RoleContract, bool, error) {
	svc, release, err := s.on(ctx, id)
	if err != nil {
		return nil, false, err
	}
	defer release()
	return svc.GetSessionRoleContract(ctx, id)
}

func (s *Service) GetRootRoleContract(ctx context.Context, id string) (string, *coresession.RoleContract, bool, error) {
	svc, release, err := s.on(ctx, id)
	if err != nil {
		return "", nil, false, err
	}
	defer release()
	return svc.GetRootRoleContract(ctx, id)
}

func (s *Service) GetAgentModelRole(ctx context.Context, id string) (string, bool, error) {
	svc, release, err := s.on(ctx, id)
	if err != nil {
		return "", false, err
	}
	defer release()
	return svc.GetAgentModelRole(ctx, id)
}

func (s *Service) ResolveAgentDepth(ctx context.Context, id string, rootCap int) (int, error) {
	return read(ctx, s, id, func(t store) (int, error) { return t.ResolveAgentDepth(ctx, id, rootCap) })
}

func (s *Service) ResolveSavedAgentDepth(ctx context.Context, id string) (int, error) {
	return read(ctx, s, id, func(t store) (int, error) { return t.ResolveSavedAgentDepth(ctx, id) })
}

func (s *Service) LoadSessionExecutionRequirement(ctx context.Context, id string) (*coresession.SessionExecutionRequirement, error) {
	return read(ctx, s, id, func(t store) (*coresession.SessionExecutionRequirement, error) {
		return t.LoadSessionExecutionRequirement(ctx, id)
	})
}

func (s *Service) HasSessionCredentialRequirement(ctx context.Context, id string) (bool, error) {
	return read(ctx, s, id, func(t store) (bool, error) { return t.HasSessionCredentialRequirement(ctx, id) })
}
