package finalize

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchinst/gate"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/contract/agentcall"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/toolwrap"
	session "github.com/PHPCraftdream/rush/internal/session/service"
)

// preambleMaxDurationDefault bounds the DB preamble guards of the queue
// admission path. Mirrors the agent-root const sessionPreambleMaxDurationDefault
// (60s); the queue component must not import the agent root.
const preambleMaxDurationDefault = 60 * time.Second

// QueueCoordinator keeps marked queue admission on one driver era.
type QueueCoordinator interface {
	RunFinalizationQueuedCall(context.Context, string, session.SessionAgentCallData) (*fantasy.AgentResult, error)
}

// QueueComponentHost is the small port the queue component uses to reach the
// host runtime (agent root). Seven cohesive methods; everything else the
// component needs lives below this line.
type QueueComponentHost interface {
	SessionsService() session.Service
	CurrentAgent() agentcall.SessionAgent
	SubAgentDrivers() *toolwrap.Registry
	ReadyWait() error
	RebuildSessionAgentCall() func(context.Context, string, session.SessionAgentCallData) (agentcall.SessionAgentCall, error)
	RunSessionAgentCall() func(context.Context, agentcall.SessionAgentCall) (*fantasy.AgentResult, error)
	WithReservedOwnership(ctx context.Context, sessionID string, epoch uint64, cancel context.CancelFunc, onHandoff func()) context.Context
}

// NewQueueComponent builds the queue component over one host port.
func NewQueueComponent(host QueueComponentHost) QueueComponent {
	return QueueComponent{host: host}
}

type QueueComponent struct {
	host QueueComponentHost
}

func (p QueueComponent) FinalizationQueueDriver(call agentcall.SessionAgentCall) (agentcall.SessionAgent, error) {
	driver, _, err := p.SelectFinalizationQueueDriver(call.SessionID, call.LogicalCallID, call.FinalizationAuthorities.Requirement(), call.FinalizationAuthorities.RequiresManagedDriver())
	return driver, err
}

func (p QueueComponent) SelectFinalizationQueueDriver(sessionID, logicalID string, requirement *session.AgentFinalizationRequirement, managed bool) (agentcall.SessionAgent, uint64, error) {
	if requirement == nil {
		return p.host.CurrentAgent(), 0, nil
	}
	if driver, ok := p.host.SubAgentDrivers().Get(sessionID); ok && driver.Agent != nil {
		stored := driver.FinalizationAuthorities.Requirement()
		if driver.Call.SessionID != sessionID || driver.Call.LogicalCallID != logicalID || stored == nil ||
			stored.Version != requirement.Version || !slices.Equal(stored.Authorities, requirement.Authorities) {
			return nil, 0, session.ErrAgentFinalizationDriverUnavailable
		}
		return driver.Agent, driver.Generation, nil
	}
	if managed || len(requirement.Authorities) != 1 {
		return nil, 0, session.ErrAgentFinalizationDriverUnavailable
	}
	identity := requirement.Authorities[0]
	if identity.SessionID != sessionID || identity.LogicalCallID != logicalID || identity.NodeID != "" {
		return nil, 0, session.ErrAgentFinalizationDriverUnavailable
	}
	return p.host.CurrentAgent(), 0, nil
}

func (p QueueComponent) RestoreFinalizationQueuedCall(ctx context.Context, rowID string, data session.SessionAgentCallData) (session.AgentFinalizationContext, error) {
	accepted, _ := ctx.Value(queueAcceptedKey{}).(*queueAccepted)
	if accepted != nil {
		payload, err := queuePayload(data)
		if err != nil {
			return session.AgentFinalizationContext{}, err
		}
		if accepted.rowID != rowID || accepted.payload != payload || accepted.sessionID != data.SessionID || accepted.logicalID != data.LogicalCallID {
			return session.AgentFinalizationContext{}, session.ErrAgentFinalizationChanged
		}
		return accepted.snapshot, nil
	}
	store, ok := p.host.SessionsService().(session.AgentFinalizationQueueService)
	if !ok {
		if data.FinalizationRequirement != nil {
			return session.AgentFinalizationContext{}, session.ErrAgentFinalizationChanged
		}
		return session.AgentFinalizationContext{}, nil
	}
	guardCtx, cancel := context.WithTimeout(ctx, preambleMaxDurationDefault)
	defer cancel()
	return store.RestoreAgentFinalizationQueue(guardCtx, rowID, data)
}

func EnqueueFinalizationCall(ctx context.Context, sessions session.Service, rowID string, call agentcall.SessionAgentCall, raw []byte) error {
	restored, err := call.FinalizationAuthorities.Restore(ctx)
	if err != nil {
		return err
	}
	return sessions.EnqueueRunQueueEntry(restored, rowID, call.SessionID, raw)
}

type queueAcceptedKey struct{}

type queueAccepted struct {
	rowID, sessionID, logicalID string
	payload                     [32]byte
	snapshot                    session.AgentFinalizationContext
	driver                      agentcall.SessionAgent
	generation                  uint64
}

func queuePayload(data session.SessionAgentCallData) ([32]byte, error) {
	raw, err := json.Marshal(data)
	if err != nil {
		return [32]byte{}, err
	}
	return sha256.Sum256(raw), nil
}

func queueAdmissionError(err error) error {
	if errors.Is(err, session.ErrAgentFinalizationLeaseChanged) {
		return errors.Join(session.ErrCallQueuedNotExecuted, err)
	}
	return &agentcall.ErrCallAlreadyAttempted{Err: err}
}

func (p QueueComponent) RunQueuedCall(ctx context.Context, rowID string, data session.SessionAgentCallData) (*fantasy.AgentResult, error) {
	return p.RunFinalizationQueuedCall(ctx, rowID, data, p.host.RebuildSessionAgentCall(), p.host.RunSessionAgentCall())
}

func (p QueueComponent) RunFinalizationQueuedCall(ctx context.Context, rowID string, data session.SessionAgentCallData,
	rebuild func(context.Context, string, session.SessionAgentCallData) (agentcall.SessionAgentCall, error),
	run func(context.Context, agentcall.SessionAgentCall) (*fantasy.AgentResult, error),
) (*fantasy.AgentResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := p.host.ReadyWait(); err != nil {
		return nil, err
	}
	store, ok := p.host.SessionsService().(session.AgentFinalizationQueuePreparer)
	if !ok || data.FinalizationRequirement == nil {
		return nil, &agentcall.ErrCallAlreadyAttempted{Err: session.ErrAgentFinalizationChanged}
	}
	guardCtx, guardCancel := context.WithTimeout(ctx, preambleMaxDurationDefault)
	prepared, err := store.PrepareAgentFinalizationQueue(guardCtx, rowID, data)
	guardCancel()
	if err != nil {
		return nil, queueAdmissionError(err)
	}
	driver, generation, err := p.SelectFinalizationQueueDriver(data.SessionID, data.LogicalCallID, prepared.Requirement(), prepared.RequiresManagedDriver())
	if err != nil || driver == nil {
		return nil, &agentcall.ErrCallAlreadyAttempted{Err: session.ErrAgentFinalizationDriverUnavailable}
	}
	if driver.ShuttingDown() {
		return nil, agentcall.ErrAgentShuttingDown
	}
	holdCtx, epoch, holdCancel, reserved := driver.ReserveExclusive(ctx, data.SessionID)
	if !reserved {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, session.ErrCallQueuedNotExecuted
	}
	handedOff := false
	defer func() {
		if !handedOff {
			driver.ReleaseExclusive(data.SessionID, epoch, holdCancel)
			return
		}
		holdCancel()
	}()
	if err := holdCtx.Err(); err != nil {
		return nil, &agentcall.ErrCallAlreadyAttempted{Err: err}
	}
	if driver.ShuttingDown() {
		return nil, agentcall.ErrAgentShuttingDown
	}
	consumeCtx, consumeCancel := context.WithTimeout(holdCtx, preambleMaxDurationDefault)
	snapshot, frozen, err := prepared.Consume(consumeCtx)
	consumeCancel()
	if err != nil {
		return nil, queueAdmissionError(err)
	}
	payload, err := queuePayload(frozen)
	if err != nil {
		return nil, &agentcall.ErrCallAlreadyAttempted{Err: err}
	}
	accepted := &queueAccepted{
		rowID: rowID, sessionID: frozen.SessionID, logicalID: frozen.LogicalCallID,
		payload: payload, snapshot: snapshot, driver: driver, generation: generation,
	}
	executionCtx := context.WithValue(holdCtx, queueAcceptedKey{}, accepted)
	// Keep the preparation parent alive through Run, so old in-flight cancel
	// handles still cancel it. The outer defer owns the real holdCancel.
	executionCtx = p.host.WithReservedOwnership(executionCtx, frozen.SessionID, epoch, func() {}, func() { handedOff = true })
	call, err := rebuild(executionCtx, rowID, frozen)
	if err != nil {
		return nil, &agentcall.ErrCallAlreadyAttempted{Err: err}
	}
	call.FinalizationAuthorities = snapshot
	call.DriverGeneration = generation
	if call.CallOptions != nil {
		defer call.CallOptions.BuildScope.Close()
	}
	if call.SessionID != frozen.SessionID || call.LogicalCallID != frozen.LogicalCallID {
		return nil, &agentcall.ErrCallAlreadyAttempted{Err: session.ErrAgentFinalizationChanged}
	}
	if err := executionCtx.Err(); err != nil {
		return nil, &agentcall.ErrCallAlreadyAttempted{Err: err}
	}
	result, err := run(executionCtx, call)
	if err == nil && executionCtx.Err() != nil {
		return nil, &agentcall.ErrCallAlreadyAttempted{Err: executionCtx.Err()}
	}
	if err == nil && !handedOff {
		return nil, &agentcall.ErrCallAlreadyAttempted{Err: gate.ErrFinalizationFactsUnavailable}
	}
	return result, err
}

func (p QueueComponent) FinalizationQueueDriverForRun(ctx context.Context, call agentcall.SessionAgentCall) (agentcall.SessionAgent, error) {
	driver, generation, err := p.SelectFinalizationQueueDriver(call.SessionID, call.LogicalCallID, call.FinalizationAuthorities.Requirement(), call.FinalizationAuthorities.RequiresManagedDriver())
	if err != nil {
		return nil, err
	}
	accepted, _ := ctx.Value(queueAcceptedKey{}).(*queueAccepted)
	if accepted != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if accepted != nil && (accepted.sessionID != call.SessionID || accepted.logicalID != call.LogicalCallID || accepted.driver != driver || accepted.generation != generation) {
		return nil, session.ErrAgentFinalizationDriverUnavailable
	}
	return driver, nil
}
