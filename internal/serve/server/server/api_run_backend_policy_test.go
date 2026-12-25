package server

import (
	"context"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/provider/cliprovider"
	"github.com/PHPCraftdream/rush/internal/agent/safety/permission"
	"github.com/stretchr/testify/require"
)

// startPolicyRun starts a run as a principal with the given permission mode and
// scopes against the real permission service.
func startPolicyRun(t *testing.T, allowAuto bool, mode string, scopes []string) (backend APIRunBackend, sessionID string, policies permission.SessionPolicyManager, runReturn chan error, done <-chan RunOutcome, err error) {
	t.Helper()
	runReturn = make(chan error, 1)
	manager := &apiRunBackendGateManager{}
	app, coordinator := newAPIRunBackendGateApp(t, manager, runReturn)
	// Use the real permission service, which implements both gate interfaces.
	app.Permissions = manager.Service
	sess, createErr := app.Sessions.Create(t.Context(), "policy")
	require.NoError(t, createErr)
	policies, ok := app.Permissions.(permission.SessionPolicyManager)
	require.True(t, ok)
	backend = newAPIRunBackendWithPolicy(app, nil, allowAuto)
	ctx := WithPrincipal(t.Context(), Principal{TokenID: "token", Scopes: scopes, Permission: mode})
	done, err = backend.Start(ctx, "run-policy", sess.ID, "prompt", "", "")
	if err == nil {
		awaitAPIRunGateEvent(t, coordinator.runStarted)
	}
	return backend, sess.ID, policies, runReturn, done, err
}

func awaitPolicyInactive(t *testing.T, policies permission.SessionPolicyManager, sessionID string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if active, _ := policies.SessionPolicyDecision(sessionID, "bash", "execute"); !active {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("session policy was not released after the run finished")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestAPIRunBackendAutoModeRequiresAdminOrListenerFlag(t *testing.T) {
	_, sessionID, policies, _, _, err := startPolicyRun(t, false, "auto", []string{"run"})
	require.ErrorIs(t, err, ErrAPIRunAutoApproveDenied)
	active, _ := policies.SessionPolicyDecision(sessionID, "bash", "execute")
	require.False(t, active, "a refused auto run must not leave a policy armed")
}

func TestAPIRunBackendAutoModeAllowedByListenerFlagOrAdminScope(t *testing.T) {
	for name, tc := range map[string]struct {
		allow  bool
		scopes []string
	}{
		"listener flag": {allow: true, scopes: []string{"run"}},
		"admin scope":   {allow: false, scopes: []string{"run", "admin"}},
	} {
		t.Run(name, func(t *testing.T) {
			_, sessionID, policies, runReturn, done, err := startPolicyRun(t, tc.allow, "auto", tc.scopes)
			require.NoError(t, err)
			active, allowed := policies.SessionPolicyDecision(sessionID, "bash", "execute")
			require.True(t, active)
			require.True(t, allowed)
			require.False(t, policies.(permission.RunRestrictionReporter).RunRestricted(sessionID))
			runReturn <- nil
			require.Equal(t, APIRunSucceeded, awaitAPIRunGateOutcome(t, done).State)
			awaitPolicyInactive(t, policies, sessionID)
		})
	}
}

func TestAPIRunBackendReadonlyModeAllowsOnlyReadTools(t *testing.T) {
	_, sessionID, policies, runReturn, done, err := startPolicyRun(t, false, "readonly", []string{"run"})
	require.NoError(t, err)
	active, allowed := policies.SessionPolicyDecision(sessionID, "view", "read")
	require.True(t, active)
	require.True(t, allowed)
	active, allowed = policies.SessionPolicyDecision(sessionID, "bash", "execute")
	require.True(t, active)
	require.False(t, allowed)
	runReturn <- nil
	awaitAPIRunGateOutcome(t, done)
	awaitPolicyInactive(t, policies, sessionID)
}

// requireCLIRefused streams a codex model against the run's armed gate.
func requireCLIRefused(t *testing.T, perms permission.Service, sessionID string) {
	t.Helper()
	provider := cliprovider.New(t.TempDir(), t.TempDir(), nil, perms, nil, nil)
	model, err := provider.LanguageModel(t.Context(), "cli-codex-gpt-5-5")
	require.NoError(t, err)
	ctx := context.WithValue(t.Context(), cliprovider.SessionIDContextKey, sessionID)
	_, err = model.Stream(ctx, fantasy.Call{})
	require.ErrorContains(t, err, "this run's tools are limited")
}

func TestAPIRunBackendReadonlyAndAskRunsRefuseUnconfinableCLI(t *testing.T) {
	for _, mode := range []string{"readonly", "ask"} {
		t.Run(mode, func(t *testing.T) {
			runReturn := make(chan error, 1)
			manager := &apiRunBackendGateManager{}
			app, coordinator := newAPIRunBackendGateApp(t, manager, runReturn)
			app.Permissions = manager.Service
			sess, err := app.Sessions.Create(t.Context(), "cli "+mode)
			require.NoError(t, err)
			broker := NewAPIPermissionBroker(app.Permissions, "", nil)
			require.NoError(t, broker.Start(t.Context()))
			defer broker.Stop()
			reporter, ok := app.Permissions.(permission.RunRestrictionReporter)
			require.True(t, ok)
			require.False(t, reporter.RunRestricted(sess.ID))

			ctx := WithPrincipal(t.Context(), Principal{TokenID: "token", Scopes: []string{"run"}, Permission: mode})
			done, err := newAPIRunBackendWithPolicy(app, broker, false).Start(ctx, "run-cli", sess.ID, "prompt", "", "")
			require.NoError(t, err)
			awaitAPIRunGateEvent(t, coordinator.runStarted)
			requireCLIRefused(t, app.Permissions, sess.ID)
			app.Permissions.InheritSessionAutoApprove(sess.ID, "sub-agent")
			requireCLIRefused(t, app.Permissions, "sub-agent")

			runReturn <- nil
			awaitAPIRunGateOutcome(t, done)
			deadline := time.Now().Add(5 * time.Second)
			for reporter.RunRestricted(sess.ID) || reporter.RunRestricted("sub-agent") {
				if time.Now().After(deadline) {
					t.Fatal("restriction was not released after the run finished")
				}
				time.Sleep(time.Millisecond)
			}
		})
	}
}

// requireBrokerAsks proves a bash call on sessionID waits for runID's recipient.
func requireBrokerAsks(t *testing.T, perms permission.Service, broker *APIPermissionBroker, sessionID, tokenID, runID string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	result := make(chan bool, 1)
	go func() {
		granted, err := perms.Request(ctx, permission.CreatePermissionRequest{SessionID: sessionID, ToolCallID: "call", ToolName: "bash", Action: "execute"})
		result <- granted && err == nil
	}()
	for {
		if pending := broker.Pending(tokenID, false, sessionID); len(pending) == 1 {
			require.Equal(t, runID, pending[0].RunID)
			require.NoError(t, broker.Answer(pending[0].ID, tokenID, "deny", false))
			require.False(t, <-result)
			return
		}
		select {
		case granted := <-result:
			t.Fatalf("decided without a question: granted=%v", granted)
		case <-ctx.Done():
			t.Fatal("the recipient got no question")
		case <-time.After(time.Millisecond):
		}
	}
}

func TestAPIRunBackendAskRunOnWebArmedSessionAsks(t *testing.T) {
	runReturn := make(chan error, 1)
	manager := &apiRunBackendGateManager{}
	app, coordinator := newAPIRunBackendGateApp(t, manager, runReturn)
	app.Permissions = manager.Service
	sess, err := app.Sessions.Create(t.Context(), "web then ask")
	require.NoError(t, err)
	broker := NewAPIPermissionBroker(app.Permissions, "", nil)
	require.NoError(t, broker.Start(t.Context()))
	defer broker.Stop()
	// What a web turn leaves behind.
	app.Permissions.AutoApproveSession(sess.ID)

	ctx := WithPrincipal(t.Context(), Principal{TokenID: "token", Scopes: []string{"run"}, Permission: "ask"})
	done, err := newAPIRunBackendWithPolicy(app, broker, false).Start(ctx, "run-ask", sess.ID, "prompt", "", "")
	require.NoError(t, err)
	awaitAPIRunGateEvent(t, coordinator.runStarted)
	requireBrokerAsks(t, app.Permissions, broker, sess.ID, "token", "run-ask")

	runReturn <- nil
	awaitAPIRunGateOutcome(t, done)
}

func TestAPIRunBackendFailedStartKeepsOlderAskPolicy(t *testing.T) {
	manager := &apiRunBackendGateManager{}
	app, _ := newAPIRunBackendGateApp(t, manager, nil)
	app.Permissions = manager.Service
	broker := NewAPIPermissionBroker(app.Permissions, "", nil)
	require.NoError(t, broker.Start(t.Context()))
	defer broker.Stop()
	policies, ok := app.Permissions.(permission.SessionPolicyManager)
	require.True(t, ok)
	// An ended ask run with detached work. The session has no row, so the next
	// start fails after it armed its own policy.
	const sessionID = "no-such-session"
	require.NoError(t, broker.Register("run-old", sessionID, "old-token"))
	policies.SetSessionAsk(sessionID, "run-old")
	broker.Linger("run-old")
	app.Permissions.AutoApproveSession(sessionID)

	ctx := WithPrincipal(t.Context(), Principal{TokenID: "new-token", Scopes: []string{"run"}, Permission: "ask"})
	_, err := newAPIRunBackendWithPolicy(app, broker, false).Start(ctx, "run-new", sessionID, "prompt", "", "")
	require.ErrorContains(t, err, "resolve API session agent depth")
	requireBrokerAsks(t, app.Permissions, broker, sessionID, "old-token", "run-old")
}

func TestAPIRunBackendEmptyPermissionDefaultsToAskThroughBroker(t *testing.T) {
	runReturn := make(chan error, 1)
	manager := &apiRunBackendGateManager{}
	app, coordinator := newAPIRunBackendGateApp(t, manager, runReturn)
	app.Permissions = manager.Service
	sess, err := app.Sessions.Create(t.Context(), "default ask")
	require.NoError(t, err)
	broker := NewAPIPermissionBroker(app.Permissions, "", nil)
	require.NoError(t, broker.Start(t.Context()))
	defer broker.Stop()
	backend := newAPIRunBackendWithPolicy(app, broker, false)
	ctx := WithPrincipal(t.Context(), Principal{TokenID: "token", Scopes: []string{"run"}})
	done, err := backend.Start(ctx, "run-default", sess.ID, "prompt", "", "")
	require.NoError(t, err)
	awaitAPIRunGateEvent(t, coordinator.runStarted)

	broker.Mu.Lock()
	_, registered := broker.Registrations["run-default"]
	broker.Mu.Unlock()
	require.True(t, registered, "an empty permission mode must ask through the broker")
	policies, ok := app.Permissions.(permission.SessionPolicyManager)
	require.True(t, ok)
	active, _ := policies.SessionPolicyDecision(sess.ID, "bash", "execute")
	require.False(t, active, "no readonly or auto policy may be armed for ask")

	runReturn <- nil
	awaitAPIRunGateOutcome(t, done)
	deadline := time.Now().Add(5 * time.Second)
	for {
		broker.Mu.Lock()
		_, stillRegistered := broker.Registrations["run-default"]
		broker.Mu.Unlock()
		if !stillRegistered {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("broker registration was not released when the run finished")
		}
		time.Sleep(time.Millisecond)
	}
}
