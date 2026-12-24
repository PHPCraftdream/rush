package apibatch

import (
	"github.com/PHPCraftdream/rush/internal/agent/safety/permission"
	"github.com/PHPCraftdream/rush/internal/serve/server/rest/api"
)

func (s *APIBatchService) addBroker(broker *api.APIPermissionBroker) {
	if broker == nil {
		return
	}
	s.Mu.Lock()
	defer s.Mu.Unlock()
	s.brokers = append(s.brokers, broker)
}

// armPermissions sets the permission mode of the token's service session,
// which its sub-agents inherit. An ask token is refused when no broker can show
// its prompts: they would wait until the step timeout.
func (s *APIBatchService) armPermissions(principal Principal, owner string) error {
	switch principal.Permission {
	case "auto":
		s.app.BatchAutoApproveOwner(owner)
		return nil
	case "readonly":
		return nil
	}
	policies, ok := s.app.Permissions.(permission.SessionPolicyManager)
	if !ok {
		return errBatchUnavailable
	}
	runID := "batch-ask:" + principal.TokenID
	s.Mu.Lock()
	brokers := append([]*api.APIPermissionBroker(nil), s.brokers...)
	s.Mu.Unlock()
	registered := false
	for _, broker := range brokers {
		// A stopped listener's broker refuses; another one may still serve.
		if broker.Register(runID, owner, principal.TokenID) == nil {
			registered = true
		}
	}
	if !registered {
		return errBatchUnavailable
	}
	// Never released: the service session belongs to this one token.
	policies.SetSessionAsk(owner, runID)
	return nil
}
