// Sub-agent driver-registry release logic moved out of
// internal/agent/subagents_component.go: only the declarations whose bodies
// close on child-owned types (toolwrap registry, permission service,
// fantasy results, coresession service) live here. runSubAgent, agentFor,
// inheritBatchQuestionState and the 25-member subAgentHost port remain in
// the root package: 7 of the port's members carry agent-root-only types in
// their signatures (readyGate, SessionAgent, SessionAgentCall,
// delegationRoleModel/RequestedModelRole, Model, CredentialSet/ModelChoice,
// batchChildQuestionState), and the runSubAgent body constructs and mutates
// SessionAgentCall/CallOptions/batchChildQuestionState values directly — a
// child-owned port for them would need opaque any-typed transport of root
// structs, which is out of bounds for this lane (no mass-export, no state
// copies). Import direction stays child <- root only.
package bground

import (
	"context"
	"strings"

	"charm.land/fantasy"

	toolwrap "github.com/PHPCraftdream/rush/internal/agent/runtime/policy/toolwrap"
	"github.com/PHPCraftdream/rush/internal/agent/safety/permission"
	core "github.com/PHPCraftdream/rush/internal/session/service"
)

// DriverPort is the cohesive child-owned surface for driver-registry
// release: the toolwrap driver registry plus the permission service whose
// generation-bound allowlist entries are cleared alongside a driver.
type DriverPort interface {
	SubAgentDrivers() *toolwrap.Registry
	Permissions() permission.Service
}

// ReleaseDriverIfScopeClosed removes a child's driver and generation-bound
// allowlist entry once the child's scope is confirmed closed.
func ReleaseDriverIfScopeClosed(host DriverPort, childSessionID string) {
	driver, ok := host.SubAgentDrivers().Get(childSessionID)
	if !ok {
		return
	}
	ReleaseDriverGeneration(host, childSessionID, driver.Generation)
}

// ReleaseDriverGeneration removes the record only while its registration
// generation remains current; stale closure observations cannot remove a
// concurrent resume's replacement driver.
func ReleaseDriverGeneration(host DriverPort, childSessionID string, generation uint64) {
	if !host.SubAgentDrivers().ReleaseIfCurrent(childSessionID, generation) {
		return // a concurrent resume_session_id already re-registered -- not ours to release
	}
	if mgr, ok := host.Permissions().(permission.SessionRunAllowlistManager); ok {
		mgr.ClearSessionRunAllowlistForGeneration(childSessionID, generation)
	}
}

// KnownChildSessionsHint lists a session's most recent child sessions for
// resume-hint error text.
func KnownChildSessionsHint(ctx context.Context, sessions core.Service, owner string) string {
	children, err := sessions.ListSubSessions(ctx, owner)
	if err != nil || len(children) == 0 {
		return ""
	}
	// ListSubSessions is oldest-first; show only the five newest to keep the hint concise.
	start := len(children) - 5
	if start < 0 {
		start = 0
	}
	ids := make([]string, 0, len(children)-start)
	for i := len(children) - 1; i >= start; i-- {
		ids = append(ids, children[i].ID)
	}
	return "\n\nknown child sessions of this session: " + strings.Join(ids, ", ")
}

// SubAgentOutput extracts the child's text output from its run result.
func SubAgentOutput(result *fantasy.AgentResult) string {
	if result == nil {
		return ""
	}
	return result.Response.Content.Text()
}
