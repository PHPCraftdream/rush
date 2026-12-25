package permission

import "slices"

// SessionPolicyManager arms a run-scoped synchronous permission policy.
type SessionPolicyManager interface {
	SetSessionReadonly(sessionID, ownerToken string)
	SetSessionAuto(sessionID, ownerToken string)
	// SetSessionAsk marks a run whose tool calls are prompted for; it decides
	// nothing itself, and while it is the strictest live policy neither
	// auto-approve nor skip grants.
	SetSessionAsk(sessionID, ownerToken string)
	ReleaseSessionPolicy(sessionID, ownerToken string)
	SessionPolicyDecision(sessionID, toolName, action string) (active, allowed bool)
	InheritSessionPolicy(parentID, childID string)
}

type sessionPolicyMode uint8

const (
	sessionPolicyReadonly sessionPolicyMode = iota + 1
	sessionPolicyAuto
	sessionPolicyAsk
)

type sessionPolicyEntry struct {
	owner string
	mode  sessionPolicyMode
}

var ReadonlySessionTools = []string{
	"fs_find",
	"fs_grep",
	"fs_list",
	"fs_read",
	"git_read",
	"glob",
	"grep",
	"ls",
	"rush_info",
	"rush_logs",
	"sourcegraph",
	"view",
}

func (s *permissionService) SetSessionReadonly(sessionID, ownerToken string) {
	s.setSessionPolicy(sessionID, ownerToken, sessionPolicyReadonly)
}

func (s *permissionService) SetSessionAuto(sessionID, ownerToken string) {
	s.setSessionPolicy(sessionID, ownerToken, sessionPolicyAuto)
}

func (s *permissionService) SetSessionAsk(sessionID, ownerToken string) {
	s.setSessionPolicy(sessionID, ownerToken, sessionPolicyAsk)
}

func (s *permissionService) setSessionPolicy(sessionID, ownerToken string, mode sessionPolicyMode) {
	if sessionID == "" || ownerToken == "" {
		return
	}
	state := &s.sessionDenies
	state.mu.Lock()
	state.initLocked()
	state.addPolicyLocked(sessionID, sessionPolicyEntry{owner: ownerToken, mode: mode})
	state.policyRoots[ownerToken] = sessionID
	state.mu.Unlock()
}

// addPolicyLocked keeps one entry per owner, newest last.
func (st *sessionDenyState) addPolicyLocked(sessionID string, entry sessionPolicyEntry) {
	st.removePolicyLocked(sessionID, entry.owner)
	st.policies[sessionID] = append(st.policies[sessionID], entry)
}

func (st *sessionDenyState) removePolicyLocked(sessionID, owner string) {
	entries, ok := st.policies[sessionID]
	if !ok {
		return
	}
	entries = slices.DeleteFunc(entries, func(e sessionPolicyEntry) bool { return e.owner == owner })
	if len(entries) == 0 {
		delete(st.policies, sessionID)
		return
	}
	st.policies[sessionID] = entries
}

func (st *sessionDenyState) inheritPoliciesLocked(parentID, childID string) {
	for _, entry := range st.policies[parentID] {
		st.addPolicyLocked(childID, entry)
	}
}

func (s *permissionService) ReleaseSessionPolicy(sessionID, ownerToken string) {
	if sessionID == "" || ownerToken == "" {
		return
	}
	state := &s.sessionDenies
	state.mu.Lock()
	if state.policyRoots[ownerToken] == sessionID {
		for id := range state.policies {
			state.removePolicyLocked(id, ownerToken)
		}
		delete(state.policyRoots, ownerToken)
	} else {
		state.removePolicyLocked(sessionID, ownerToken)
	}
	state.mu.Unlock()
}

func (s *permissionService) SessionPolicyDecision(sessionID, toolName, action string) (active, allowed bool) {
	entry, found := s.sessionPolicy(sessionID)
	return entry.decide(found, toolName, action)
}

func (entry sessionPolicyEntry) decide(found bool, toolName, action string) (active, allowed bool) {
	if !found || entry.mode == sessionPolicyAsk {
		return false, false
	}
	if entry.mode == sessionPolicyAuto {
		return true, true
	}
	return true, slices.Contains(ReadonlySessionTools, toolName) && actionReadOnly(action)
}

// sessionPolicy returns the strictest live policy (readonly, then ask, then
// auto); the newest of equals.
func (s *permissionService) sessionPolicy(sessionID string) (strictest sessionPolicyEntry, found bool) {
	state := &s.sessionDenies
	state.mu.RLock()
	defer state.mu.RUnlock()
	for _, entry := range state.policies[sessionID] {
		if !found || entry.mode.strictness() >= strictest.mode.strictness() {
			strictest, found = entry, true
		}
	}
	return strictest, found
}

func (m sessionPolicyMode) strictness() int {
	switch m {
	case sessionPolicyReadonly:
		return 3
	case sessionPolicyAsk:
		return 2
	default:
		return 1
	}
}

func (s *permissionService) asking(sessionID string) bool {
	entry, found := s.sessionPolicy(sessionID)
	return found && entry.mode == sessionPolicyAsk
}

func actionReadOnly(action string) bool {
	switch action {
	case "", "read", "list":
		return true
	default:
		return false
	}
}

func (s *permissionService) InheritSessionPolicy(parentID, childID string) {
	if parentID == "" || childID == "" || parentID == childID {
		return
	}
	state := &s.sessionDenies
	state.mu.Lock()
	state.inheritPoliciesLocked(parentID, childID)
	state.mu.Unlock()
}

var _ SessionPolicyManager = (*permissionService)(nil)
