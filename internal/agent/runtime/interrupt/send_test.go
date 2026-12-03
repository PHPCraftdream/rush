package interrupt

import (
	"context"
	"errors"
	"testing"

	"charm.land/fantasy"

	"github.com/PHPCraftdream/rush/internal/agent/runtime/contract/agentcall"
	"github.com/PHPCraftdream/rush/internal/session"
	coresession "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/message"
)

// fakeSendAgent is a SessionAgent stub: only InterruptAndReplace is wired;
// every other method panics via the nil embedded interface if reached.
type fakeSendAgent struct {
	agentcall.SessionAgent
	replaceResult bool
	replacedCall  agentcall.SessionAgentCall
}

func (a *fakeSendAgent) InterruptAndReplace(sessionID string, call agentcall.SessionAgentCall) bool {
	a.replacedCall = call
	return a.replaceResult
}

// fakeSendHost is a minimal Send host: it records the BuildInterruptCall
// resolve-error label and owns a closable deferred-call scope flag.
type fakeSendHost struct {
	agent          *fakeSendAgent
	ownedScope     bool
	scopeClosed    int
	resolveErr     error
	resolveLabel   string
	builtCall      agentcall.SessionAgentCall
	sessionsCalls  int
	readyWaitErr   error
	finalizeCancel []string
}

func (h *fakeSendHost) AgentFor(sessionID string) agentcall.SessionAgent { return h.agent }
func (h *fakeSendHost) CurrentAgent() agentcall.SessionAgent             { return h.agent }
func (h *fakeSendHost) BatchCutoverFacts() agentcall.BatchCutoverFacts   { return nil }
func (h *fakeSendHost) ReactionStore() *session.BatchStore               { return nil }
func (h *fakeSendHost) StopBatchOwners(ids []string)                     {}
func (h *fakeSendHost) SuspendAutoResume(sessionID string)               {}
func (h *fakeSendHost) ClearSleepAll(sessionID string)                   {}
func (h *fakeSendHost) AddToRecheckSet(sessionID string)                 {}

func (h *fakeSendHost) HoldDurableContinuationOwner(bindingID, rowKey string) (func(), bool) {
	return nil, true
}
func (h *fakeSendHost) ReleaseDurableContinuationOwner(bindingID, rowKey string) {}
func (h *fakeSendHost) RecreatePendingInjectRow(ctx context.Context, call agentcall.SessionAgentCall) error {
	return nil
}

func (h *fakeSendHost) FinalizationOnCancel(sessionID string) {
	h.finalizeCancel = append(h.finalizeCancel, sessionID)
}

func (h *fakeSendHost) DiskUnavailable() error { return errors.New("disk provider unavailable") }

func (h *fakeSendHost) Sessions() coresession.Service { return nil }
func (h *fakeSendHost) Messages() message.Service     { return nil }
func (h *fakeSendHost) ReadyWait() error              { return h.readyWaitErr }
func (h *fakeSendHost) OwnDeferredCallScope(ctx context.Context) (context.Context, func(), bool) {
	if !h.ownedScope {
		return ctx, nil, false
	}
	return ctx, func() { h.scopeClosed++ }, true
}

func (h *fakeSendHost) BuildInterruptCall(ctx context.Context, sessionID, prompt string, smart, fast *agentcall.ModelOverride, attachments []message.Attachment, resolveErrLabel string) (agentcall.SessionAgentCall, error) {
	h.resolveLabel = resolveErrLabel
	if h.resolveErr != nil {
		return agentcall.SessionAgentCall{}, h.resolveErr
	}
	h.builtCall = agentcall.SessionAgentCall{SessionID: sessionID, Prompt: prompt}
	return h.builtCall, nil
}

// TestInterruptAndSendOnQueueResolvedScopeHook verifies the restored pre-move
// semantics: when the host's OwnDeferredCallScope reports an owned scope, the
// replacement call carries OnQueueResolved closing that scope (so an accepted
// in-process replacement still releases it at queue resolution), and when no
// scope is owned the hook stays nil. Also pins the exact historical
// resolve-error label handed to BuildInterruptCall.
func TestInterruptAndSendOnQueueResolvedScopeHook(t *testing.T) {
	t.Run("owned scope sets OnQueueResolved close hook", func(t *testing.T) {
		host := &fakeSendHost{ownedScope: true, agent: &fakeSendAgent{replaceResult: true}}
		if err := InterruptAndSend(host, host, host, context.Background(), "s1", "stop", nil, nil); err != nil {
			t.Fatalf("InterruptAndSend: %v", err)
		}
		if host.resolveLabel != "failed to resolve session models for interrupt:" {
			t.Fatalf("resolve label = %q", host.resolveLabel)
		}
		if host.agent.replacedCall.SessionID != "s1" || host.agent.replacedCall.Prompt != "stop" {
			t.Fatalf("replacement call not delivered: %+v", host.agent.replacedCall)
		}
		if host.agent.replacedCall.OnQueueResolved == nil {
			t.Fatal("owned scope: OnQueueResolved hook not set on the replacement call")
		}
		if host.scopeClosed != 0 {
			t.Fatalf("scope closed before queue resolution (scopeTransferred must skip the deferred close): %d", host.scopeClosed)
		}
		host.agent.replacedCall.OnQueueResolved(&fantasy.AgentResult{}, nil)
		if host.scopeClosed != 1 {
			t.Fatalf("scope close count after hook = %d, want 1", host.scopeClosed)
		}
	})

	t.Run("no owned scope leaves OnQueueResolved nil", func(t *testing.T) {
		host := &fakeSendHost{ownedScope: false, agent: &fakeSendAgent{replaceResult: true}}
		if err := InterruptAndSend(host, host, host, context.Background(), "s2", "stop", nil, nil); err != nil {
			t.Fatalf("InterruptAndSend: %v", err)
		}
		if host.agent.replacedCall.OnQueueResolved != nil {
			t.Fatal("no owned scope: OnQueueResolved must stay nil")
		}
		if host.scopeClosed != 0 {
			t.Fatalf("unexpected scope close: %d", host.scopeClosed)
		}
	})

	t.Run("build error surfaces caller resolve label", func(t *testing.T) {
		sentinel := errors.New("resolve failed")
		host := &fakeSendHost{ownedScope: true, agent: &fakeSendAgent{replaceResult: true}, resolveErr: sentinel}
		if err := InterruptAndSend(host, host, host, context.Background(), "s3", "stop", nil, nil); !errors.Is(err, sentinel) {
			t.Fatalf("err = %v, want sentinel", err)
		}
		if host.resolveLabel != "failed to resolve session models for interrupt:" {
			t.Fatalf("resolve label = %q", host.resolveLabel)
		}
	})
}
