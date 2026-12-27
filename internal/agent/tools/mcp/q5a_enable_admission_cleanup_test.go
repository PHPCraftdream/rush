package mcp

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/kit/sync/pubsub"
	"github.com/stretchr/testify/require"
)

func TestEnableCanceledAfterAdmissionCreationReleasesInitForClose(t *testing.T) {
	store := isolatedMCPStore(t)
	const name = "enable-cancel-after-admission"
	require.NoError(t, store.PersistMCPConfig(config.ScopeGlobal, name, config.MCPConfig{
		Type: config.MCPStdio, Command: name, Disabled: true,
	}))
	owner, err := Acquire()
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var initialized atomic.Bool
	err = enableServerWithPersistenceAndInitializerForOwner(owner, ctx, store, name,
		func(cfg *config.ConfigStore, scope config.Scope, name string, pending *config.MCPConfig) (config.MCPMutationResult, error) {
			result, persistErr := enableMCPConfig(cfg, scope, name, pending)
			if persistErr == nil {
				// Cancel after the durable enable succeeds but before admission creation
				// and its validity check in the caller.
				cancel()
			}
			return result, persistErr
		},
		func(context.Context, *config.ConfigStore, string, config.MCPConfig, config.VariableResolver, *serverAdmission) error {
			initialized.Store(true)
			return nil
		},
	)
	require.ErrorIs(t, err, config.ErrMCPMutationStale)
	require.False(t, initialized.Load(), "canceled admission must not launch initialization")

	closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer closeCancel()
	closeDone := make(chan error, 1)
	go func() { closeDone <- owner.Close(closeCtx) }()
	select {
	case closeErr := <-closeDone:
		require.NoError(t, closeErr)
	case <-closeCtx.Done():
		t.Fatal("Owner.Close exceeded 5 seconds after canceled enable")
	}
}

// TestRetireDeniedConsentServersStopsProjectServerNotGlobal: after the project
// consent record is revoked, RetireDeniedConsentServers retires the running
// project server whose pinned launch admission now denies, and leaves the
// global server (no pinned admission) running; a second call retires nothing.
//
// MUTATION ORACLES:
// (a) Looking only in current config and skipping missing definitions leaves
// the stdio session running after fallback removal: retired-names/session-gone fail.
// (b) Enumerating GetStates instead of running sessions can revisit the disabled
// name after restoring its definition; require.Empty and the epoch check guard against it.
// (c) Treating nil pinned admission as denied or falling back to the gated
// current definition fails the global-still-running checks.
// (d) Using lease.Lock without a context bound fails the contended-lease wait.
func TestRetireDeniedConsentServersStopsProjectServerNotGlobal(t *testing.T) {
	_, root := originScopeStore(t)
	t.Cleanup(config.SetProjectConsentRequired(true))
	command, args, env := consentStdioDefinition(t)
	marker := filepath.ToSlash(filepath.Join(root, "project-launch-marker"))
	env[stdioLaunchMarkerEnv] = marker
	globalHTTP := originTestServer(t, "consent-global-tool", "global")
	const projName = "consent.retire.project"
	const globalName = "consent.retire.global"
	writeExternalMCPFile(t, filepath.Join(root, ".mcp.json"), projName, map[string]any{
		"type": "stdio", "command": command, "args": args, "env": env,
	})
	writeRushMCPDefinition(t, config.GlobalConfigData(), globalName, config.MCPConfig{
		Type: config.MCPHttp, URL: globalHTTP.URL, Timeout: 60,
	})

	pending, err := config.PendingProjectCommands(root, root)
	require.NoError(t, err)
	require.NotEmpty(t, pending)
	require.NoError(t, config.ApproveProjectCommands(root, root, pending))
	production, err := config.Load(root, root, false)
	require.NoError(t, err)
	projDef, ok := production.MCPConfig(projName)
	require.True(t, ok)
	require.NotNil(t, projDef.LaunchAdmission(), "project definition must pin the consent admission")
	globalDef, ok := production.MCPConfig(globalName)
	require.True(t, ok)
	require.Nil(t, globalDef.LaunchAdmission(), "global definition must not pin an admission")

	owner, err := Acquire()
	require.NoError(t, err)
	defer func() { require.NoError(t, owner.Close(context.Background())) }()
	require.NoError(t, owner.InitializeSingle(context.Background(), projName, production))
	require.NoError(t, owner.InitializeSingle(context.Background(), globalName, production))
	require.Eventually(t, func() bool {
		proj, okProj := GetState(projName)
		global, okGlobal := GetState(globalName)
		_, markerErr := os.Stat(marker)
		return okProj && proj.State == StateConnected && okGlobal && global.State == StateConnected && markerErr == nil
	}, 5*time.Second, time.Millisecond)
	projectClosed := mustSession(t, projName).closedDone()

	eventsCtx, cancelEvents := context.WithCancel(context.Background())
	defer cancelEvents()
	events := SubscribeEvents(eventsCtx)

	revoked, err := config.RevokeProjectCommands(root, root)
	require.NoError(t, err)
	require.Positive(t, revoked)

	// Simulate the global-only reload fallback without touching runtime state.
	snapshot := production.SnapshotMCPAdmission(projName)
	_, dropped := production.RemoveMCPIfCurrent(projName, snapshot.MCPConfig, snapshot.MCPRevision)
	require.True(t, dropped)
	_, exists := production.MCPConfig(projName)
	require.False(t, exists)
	require.True(t, hasSession(projName))

	// Simulate a same-name config change without replacing the global session.
	// Its actual connection was ungated, even though the current definition now denies.
	globalSnapshot := production.SnapshotMCPAdmission(globalName)
	_, dropped = production.RemoveMCPIfCurrent(globalName, globalSnapshot.MCPConfig, globalSnapshot.MCPRevision)
	require.True(t, dropped)
	require.True(t, production.AddMCP(globalName, globalDef.WithLaunchAdmissionFrom(projDef)))

	func() {
		lease := serverLeaseFor(projName)
		lease.Lock()
		defer lease.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
		defer cancel()
		result := make(chan []string, 1)
		go func() { result <- owner.RetireDeniedConsentServers(ctx) }()
		select {
		case names := <-result:
			require.Empty(t, names)
			require.True(t, hasSession(projName))
		case <-time.After(5 * time.Second):
			t.Fatal("retirement waited for the held lease past the caller deadline")
		}
	}()

	// An independent replacement is initializing under the same name.
	// MUTATION: invalidateServerLocked in the retirement cancels it and moves
	// the epoch it would publish under.
	candidate, cancelCandidate := context.WithCancel(context.Background())
	defer cancelCandidate()
	const candidateToken = ^uint64(0)
	lifecycleMu.Lock()
	if owner.serverCancels[projName] == nil {
		owner.serverCancels[projName] = map[uint64]serverCancel{}
	}
	owner.serverCancels[projName][candidateToken] = serverCancel{cancel: cancelCandidate, token: candidateToken}
	candidateEpoch := owner.serverEpochs[projName]
	lifecycleMu.Unlock()

	removed := owner.RetireDeniedConsentServers(context.Background())
	require.Equal(t, []string{projName}, removed)
	require.NoError(t, candidate.Err(), "the replacement must keep running")
	lifecycleMu.Lock()
	epochNow := owner.serverEpochs[projName]
	delete(owner.serverCancels[projName], candidateToken)
	if len(owner.serverCancels[projName]) == 0 {
		delete(owner.serverCancels, projName)
	}
	lifecycleMu.Unlock()
	require.Equal(t, candidateEpoch, epochNow)
	requireTransactionalEvent(t, events, pubsub.UpdatedEvent, projName, StateDisabled)
	require.False(t, hasSession(projName))
	select {
	case <-projectClosed:
	case <-time.After(5 * time.Second):
		t.Fatal("project stdio session did not finish closing")
	}
	state, ok := GetState(projName)
	require.True(t, ok)
	require.Equal(t, StateDisabled, state.State)
	require.Nil(t, state.Client)

	// The global server never carried a pinned admission: untouched, alive.
	require.True(t, hasSession(globalName))
	require.Equal(t, StateConnected, mustState(t, globalName).State)
	// Put back the still-denying definition so absence cannot hide a repeated retirement.
	require.True(t, production.AddMCP(projName, projDef))
	lifecycleMu.Lock()
	epoch := owner.serverEpochs[projName]
	lifecycleMu.Unlock()
	require.Empty(t, owner.RetireDeniedConsentServers(context.Background()))
	lifecycleMu.Lock()
	after := owner.serverEpochs[projName]
	lifecycleMu.Unlock()
	require.Equal(t, epoch, after)
	require.True(t, hasSession(globalName))
}
