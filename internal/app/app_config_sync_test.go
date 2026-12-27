// Package B (docs/plans/2026-10-15-role-models-hot-reload.md §3.4/§4): the
// App-owned config disk-sync poller starts with New and stops with shutdown;
// the models-changed fan-out coalesces and unsubscribes on ctx cancel.
// The App-owned consent watcher drains only project-derived live work.

package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy"
	"charm.land/fantasy/providers/openaicompat"
	"github.com/PHPCraftdream/rush/internal/agent"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/modelkit"
	"github.com/PHPCraftdream/rush/internal/agent/tools/mcp"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/config/domains/oauth"
	"github.com/PHPCraftdream/rush/internal/config/store/cfgstore"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/PHPCraftdream/rush/internal/store/message"
	modelmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"
)

func TestAppNewStartsAndShutdownStopsConfigDiskSync(t *testing.T) {
	// Isolate BOTH global config paths (CLAUDE.md: RUSH_GLOBAL_DATA and
	// RUSH_GLOBAL_CONFIG are separate resolutions) before app.New reads
	// the host config.
	isolationTmp := t.TempDir()
	t.Setenv("XDG_DATA_HOME", isolationTmp)
	t.Setenv("RUSH_GLOBAL_DATA", isolationTmp)
	isolationConfigDir := filepath.Join(isolationTmp, "config")
	require.NoError(t, os.MkdirAll(isolationConfigDir, 0o755))
	t.Setenv("XDG_CONFIG_HOME", isolationConfigDir)
	t.Setenv("RUSH_GLOBAL_CONFIG", isolationConfigDir)
	t.Setenv("RUSH_PROVIDER_CACHE_ONLY", "1")

	dataDir := t.TempDir()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "not reached", http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)

	store, err := config.Init(dataDir, dataDir, false)
	require.NoError(t, err)
	store.Config().Providers.Set("copilot", config.ProviderConfig{
		ID:      "copilot",
		Type:    openaicompat.Name,
		BaseURL: srv.URL,
		APIKey:  "probe",
		OAuthToken: &oauth.Token{
			AccessToken:  "fixture-access",
			RefreshToken: "fixture-refresh",
			ExpiresAt:    time.Now().Add(time.Hour).Unix(),
		},
		Models: []catwalk.Model{{ID: "probe", Name: "probe", ContextWindow: 200000, DefaultMaxTokens: 1000}},
	})
	store.SetSelectedModelRuntime(config.SelectedModelTypeSmart, config.SelectedModel{Provider: "copilot", Model: "probe"})
	store.SetSelectedModelRuntime(config.SelectedModelTypeFast, config.SelectedModel{Provider: "copilot", Model: "probe"})
	store.SetupAgents()

	conn, err := db.Connect(context.Background(), dataDir)
	require.NoError(t, err)
	// Runs after the Shutdown cleanup below (LIFO).
	t.Cleanup(func() { _ = db.Release(dataDir) })

	application, err := New(context.Background(), conn, store)
	require.NoError(t, err)
	// Failure-path cleanup; the explicit Shutdown below is idempotent with it.
	t.Cleanup(application.Shutdown)
	require.NotNil(t, application.AgentCoordinator)
	require.True(t, store.ConfigDiskSyncRunning(), "App.New must start the config disk-sync poller after InitCoderAgent")

	result := application.ShutdownWithResult()
	require.False(t, result.Forced)
	require.Empty(t, result.CleanupErrors)
	require.False(t, store.ConfigDiskSyncRunning(), "App shutdown must stop the config disk-sync poller")
}

func TestSubscribeModelsChangedCoalescesAndUnsubscribes(t *testing.T) {
	// Pure App literal: the subscription machinery must not need config,
	// a coordinator, or any other fixture.
	app := &App{}
	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	ch1 := app.SubscribeModelsChanged(ctx1)
	ch2 := app.SubscribeModelsChanged(ctx2)

	app.publishModelsChanged()
	// Non-blocking receive: each channel holds exactly one ping.
	select {
	case <-ch1:
	default:
		t.Fatal("ch1 must receive the first publish")
	}
	select {
	case <-ch2:
	default:
		t.Fatal("ch2 must receive the first publish")
	}
	// Two more publishes without consumption: buffer 1 coalesces them.
	app.publishModelsChanged()
	app.publishModelsChanged()
	app.publishModelsChanged()
	select {
	case <-ch1:
	default:
		t.Fatal("coalesced ping must be buffered")
	}
	select {
	case <-ch1:
		t.Fatal("coalescing must keep at most one buffered ping")
	default:
	}
	select {
	case <-ch2:
	default:
		t.Fatal("ch2 must still hold the coalesced ping")
	}

	// Cancel ctx1 and wait for the removal-and-close goroutine to run
	// before publishing, so the assertions are deterministic.
	cancel1()
	require.Eventually(t, func() bool {
		app.modelsSyncSubsMu.Lock()
		defer app.modelsSyncSubsMu.Unlock()
		return len(app.modelsSyncSubs) == 1
	}, time.Second, time.Millisecond)

	app.publishModelsChanged()
	select {
	case <-ch2:
	default:
		t.Fatal("ch2 must receive the ping after ch1 unsubscribed")
	}
	// After cancellation the subscription is closed: the receive terminates
	// immediately with ok=false (nothing was buffered after the unsubscribe).
	_, ok := <-ch1
	require.False(t, ok, "the cancelled subscription must be closed")
}

func TestSubscribeModelsChangedStopsOnAppShutdown(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	app := &App{}
	ch := app.SubscribeModelsChanged(context.Background())
	consumed := make(chan struct{})
	go func() {
		for range ch {
		}
		close(consumed)
	}()

	app.Shutdown()
	<-consumed
	require.Empty(t, app.modelsSyncSubs)
}

func TestSubscribeModelsChangedAfterShutdownIsClosed(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	app := &App{}
	app.Shutdown()

	ch := app.SubscribeModelsChanged(context.Background())
	_, ok := <-ch
	require.False(t, ok)
	require.Empty(t, app.modelsSyncSubs)
}

type gatedDoneContext struct {
	context.Context
	entered chan struct{}
	release chan struct{}
}

func (ctx gatedDoneContext) Done() <-chan struct{} {
	close(ctx.entered)
	<-ctx.release
	return ctx.Context.Done()
}

func TestSubscribeModelsChangedShutdownWaitsForInFlightNotification(t *testing.T) {
	ignoreCurrent := goleak.IgnoreCurrent()
	t.Cleanup(func() { goleak.VerifyNone(t, ignoreCurrent) })
	beforeJoin := make(chan struct{})
	modelsSyncBeforeJoinSeam = func() { close(beforeJoin) }
	t.Cleanup(func() { modelsSyncBeforeJoinSeam = nil })
	app := &App{}
	ctx := gatedDoneContext{
		Context: context.Background(),
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	ch := app.SubscribeModelsChanged(ctx)
	<-ctx.entered

	// The consumer is active but gated before draining the buffered delivery.
	// Shutdown may close the channel, but must preserve the accepted unread
	// ping, making its observable sequence exactly {true, false}.
	consumerReady := make(chan struct{})
	deliveryGate := make(chan struct{})
	consumerResult := make(chan []bool, 1)
	consumerDone := make(chan struct{})
	go func() {
		defer close(consumerDone)
		close(consumerReady)
		<-deliveryGate
		var results []bool
		for i := 0; i < 2; i++ {
			_, ok := <-ch
			results = append(results, ok)
		}
		consumerResult <- results
	}()
	<-consumerReady
	app.publishModelsChanged()

	shutdownDone := make(chan struct{})
	go func() {
		app.Shutdown()
		close(shutdownDone)
	}()
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() {
			close(ctx.release)
			close(deliveryGate)
		})
	}
	t.Cleanup(func() {
		release()
		<-shutdownDone
		<-consumerDone
	})

	// The seam confirms shutdown has closed subscriptions and reached the join;
	// the worker cannot finish while Done remains gated.
	<-app.modelsSyncStop
	<-beforeJoin
	select {
	case <-shutdownDone:
		t.Fatal("shutdown returned before the in-flight subscription worker was released")
	case <-time.After(100 * time.Millisecond):
	}
	release()
	<-shutdownDone
	require.Equal(t, []bool{true, false}, <-consumerResult,
		"shutdown must preserve an accepted unread ping before the closed-channel EOF")
}

func TestOnModelsChangedPublishesWithoutCoordinator(t *testing.T) {
	// A bare App literal has a nil AgentCoordinator: the callback must
	// still publish and must not panic on the nil guard.
	app := &App{}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ch := app.SubscribeModelsChanged(ctx)
	app.onModelsChangedFromPoll(config.ModelsChange{})
	select {
	case <-ch:
	default:
		t.Fatal("subscriber must receive the ping even with a nil AgentCoordinator")
	}
}

// TestSubscribeModelsChangedClosesOnCancel is P2-1's exit signal: the
// subscription channel is CLOSED once ctx cancellation removes it, so a
// `for range` consumer (the server's EventConfig forwarder) terminates
// without needing its own ctx branch. Revert-check: removing the close in
// SubscribeModelsChanged's removal goroutine leaves the channel open
// forever and this receive never reports ok=false.
func TestSubscribeModelsChangedClosesOnCancel(t *testing.T) {
	app := &App{}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ch := app.SubscribeModelsChanged(ctx)
	cancel()
	require.Eventually(t, func() bool {
		select {
		case _, ok := <-ch:
			return !ok
		default:
			return false
		}
	}, time.Second, time.Millisecond, "the subscription channel must be closed after ctx cancellation")
}

// TestAppShutdownJoinsConfigDiskSyncBeforeCleanupBatch (P2-3.6): shutdown
// must JOIN the config disk-sync poller (stopConfigDiskSync runs before the
// parallel cleanupFuncs batch, internal/app/app_lifecycle.go:339-344) before
// any cleanup func runs — the batch is where mcpOwner.Close lives
// (internal/app/app.go:491-495, app_lifecycle.go:347-368), and a poll-driven
// reload must never race a closing MCP owner.
//
// Revert-check: moving the stopConfigDiskSync call AFTER the cleanup batch
// (or removing it) leaves the blocked poller join out of the critical path —
// the cleanup batch starts during the 500ms window below and the first
// t.Fatal fires.
func TestAppShutdownJoinsConfigDiskSyncBeforeCleanupBatch(t *testing.T) {
	isolationTmp := t.TempDir()
	t.Setenv("XDG_DATA_HOME", isolationTmp)
	t.Setenv("RUSH_GLOBAL_DATA", isolationTmp)
	isolationConfigDir := filepath.Join(isolationTmp, "config")
	require.NoError(t, os.MkdirAll(isolationConfigDir, 0o755))
	t.Setenv("XDG_CONFIG_HOME", isolationConfigDir)
	t.Setenv("RUSH_GLOBAL_CONFIG", isolationConfigDir)
	t.Setenv("RUSH_PROVIDER_CACHE_ONLY", "1")

	dataDir := t.TempDir()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "not reached", http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)

	store, err := config.Init(dataDir, dataDir, false)
	require.NoError(t, err)
	store.Config().Providers.Set("copilot", config.ProviderConfig{
		ID:      "copilot",
		Type:    openaicompat.Name,
		BaseURL: srv.URL,
		APIKey:  "probe",
		OAuthToken: &oauth.Token{
			AccessToken:  "fixture-access",
			RefreshToken: "fixture-refresh",
			ExpiresAt:    time.Now().Add(time.Hour).Unix(),
		},
		Models: []catwalk.Model{{ID: "probe", Name: "probe", ContextWindow: 200000, DefaultMaxTokens: 1000}},
	})
	store.SetSelectedModelRuntime(config.SelectedModelTypeSmart, config.SelectedModel{Provider: "copilot", Model: "probe"})
	store.SetSelectedModelRuntime(config.SelectedModelTypeFast, config.SelectedModel{Provider: "copilot", Model: "probe"})
	store.SetupAgents()

	// Pre-start the poller with a BLOCKING Reload BEFORE New. StartConfigDiskSync
	// is idempotent (internal/config/store_config_disk_sync.go:85-87: a second
	// start returns early on configSyncStarted), so app.New's own start no-ops
	// and the App keeps OUR stub as the reload hook.
	reloadStarted := make(chan struct{})
	var reloadOnce sync.Once
	releaseReload := make(chan struct{})
	// The poller's first tick waits the production 5s disk-sync interval
	// before firing; shrink it to 25ms so the blocking Reload is reached
	// promptly. Restore is registered FIRST so the app's Shutdown and the
	// poller's StopConfigDiskSync cleanups run before the production
	// interval comes back.
	oldInterval := *cfgstore.ConfigDiskSyncInterval
	t.Cleanup(func() { *cfgstore.ConfigDiskSyncInterval = oldInterval })
	*cfgstore.ConfigDiskSyncInterval = 25 * time.Millisecond
	store.StartConfigDiskSync(config.ConfigDiskSyncOptions{
		Reload: func(context.Context) error {
			reloadOnce.Do(func() { close(reloadStarted) })
			<-releaseReload
			return nil
		},
	})

	conn, err := db.Connect(context.Background(), dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Release(dataDir) })

	application, err := New(context.Background(), conn, store)
	require.NoError(t, err)
	// Failure-path cleanup; ShutdownWithResult below is idempotent with it.
	t.Cleanup(application.Shutdown)
	var releaseReloadOnce sync.Once
	closeReload := func() { releaseReloadOnce.Do(func() { close(releaseReload) }) }
	// Registered after Shutdown, so it runs first: a failed ordering check
	// must not leave Shutdown joined on a blocked poller.
	t.Cleanup(closeReload)

	// Trigger a tick: a foreign process changes the global config behind the
	// App's back; the poller's first tick (random stagger, at most 5s apart)
	// hits the digest change and blocks inside the stub Reload.
	foreign, err := config.Init(dataDir, dataDir, false)
	require.NoError(t, err)
	require.NoError(t, foreign.UpdatePreferredModels(config.ScopeGlobal, map[config.SelectedModelType]config.SelectedModel{
		config.SelectedModelTypeSmart: {Provider: "copilot", Model: "probe"},
	}))
	require.Eventually(t, func() bool {
		select {
		case <-reloadStarted:
			return true
		default:
			return false
		}
	}, 15*time.Second, 10*time.Millisecond, "the poller's first tick must reach the blocking stub reload")

	// Ordering recorder: an in-package cleanup func that signals when the
	// parallel cleanup batch starts.
	batchStarted := make(chan struct{})
	var batchOnce sync.Once
	application.cleanupFuncs = append(application.cleanupFuncs, func(context.Context) error {
		batchOnce.Do(func() { close(batchStarted) })
		return nil
	})

	done := make(chan struct{})
	go func() {
		application.ShutdownWithResult()
		close(done)
	}()
	// While the poller is blocked in the stub, shutdown must be stuck in the
	// join: neither the cleanup batch nor completion may fire.
	select {
	case <-batchStarted:
		t.Fatal("the cleanup batch started before the config poller was joined")
	case <-done:
		t.Fatal("shutdown returned before the config poller was joined")
	case <-time.After(500 * time.Millisecond):
	}

	closeReload()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown did not complete after the poller was released")
	}
	// After done, the batch has already run: a non-blocking check suffices.
	select {
	case <-batchStarted:
	default:
		t.Fatal("the cleanup batch must run after the poller is joined")
	}
}

// TestConsentWatcherRevokeDrainsTurnStopsServerKeepsGlobalsAlive drives the
// watcher installed by App.New against a real consent record and live work.
// Revert-checks: moving the watcher start below IsConfigured (or removing
// it) fails the provider-less watcher assertion. An unconditional drain or
// retiring global MCP servers fails the respective keep-alive assertions.
// Removing the per-request admission wrap fails the pinned client's denial
// and lets the post-revoke probe reach the project server.
func TestConsentWatcherRevokeDrainsTurnStopsServerKeepsGlobalsAlive(t *testing.T) {
	ignoreCurrent := goleak.IgnoreCurrent()
	t.Cleanup(func() { goleak.VerifyNone(t, ignoreCurrent) })
	isolationTmp := t.TempDir()
	t.Setenv("XDG_DATA_HOME", isolationTmp)
	t.Setenv("RUSH_GLOBAL_DATA", isolationTmp)
	isolationConfigDir := filepath.Join(isolationTmp, "config")
	require.NoError(t, os.MkdirAll(isolationConfigDir, 0o755))
	t.Setenv("XDG_CONFIG_HOME", isolationConfigDir)
	t.Setenv("RUSH_GLOBAL_CONFIG", isolationConfigDir)
	t.Setenv("RUSH_PROVIDER_CACHE_ONLY", "1")
	t.Cleanup(config.SetProjectConsentRequired(true))

	ctx := context.Background()
	const within = 10 * time.Second
	newSSE := func(modelID string) (*httptest.Server, <-chan struct{}, func(), *atomic.Int64) {
		started, release := make(chan struct{}), make(chan struct{})
		var startedOnce, releaseOnce sync.Once
		var requests atomic.Int64
		unblock := func() { releaseOnce.Do(func() { close(release) }) }
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			if r.Method != http.MethodPost {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprintf(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":%q,\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"ok\"},\"finish_reason\":null}]}\n\n", modelID)
			w.(http.Flusher).Flush()
			startedOnce.Do(func() { close(started) })
			<-release
			_, _ = fmt.Fprintf(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":%q,\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":2,\"total_tokens\":7}}\n\n", modelID)
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		}))
		t.Cleanup(srv.Close)
		t.Cleanup(unblock)
		return srv, started, unblock, &requests
	}
	const projModel, globModel = "proj-model", "glob-model"
	project, projectStarted, releaseProject, projectRequests := newSSE(projModel)
	global, globalStarted, releaseGlobal, _ := newSSE(globModel)
	const projMCPName, globMCPName = "projmcp", "globmcp"
	globalMCPServer := modelmcp.NewServer(&modelmcp.Implementation{Name: globMCPName}, nil)
	globalMCP := httptest.NewServer(modelmcp.NewStreamableHTTPHandler(func(*http.Request) *modelmcp.Server {
		return globalMCPServer
	}, nil))
	t.Cleanup(globalMCP.Close)
	// The server side of a client session outlives the client's close: end it
	// before the leak check.
	t.Cleanup(func() {
		for session := range globalMCPServer.Sessions() {
			_ = session.Close()
		}
		globalMCP.CloseClientConnections()
	})
	exe, err := os.Executable()
	require.NoError(t, err)
	projectRoot, dataDir := t.TempDir(), t.TempDir()
	fixture, err := config.Init(projectRoot, dataDir, false)
	require.NoError(t, err)
	require.NoError(t, fixture.PersistMCPConfig(config.ScopeGlobal, globMCPName, config.MCPConfig{
		Type: config.MCPHttp, URL: globalMCP.URL, Timeout: 60,
	}))
	doc := fmt.Sprintf(`{
  "disable_default_providers": true,
  "providers": {"proj": {
    "id": "proj", "type": "openai-compat", "base_url": %q,
    "api_key": "k", "discover_models": false,
    "models": [{"id": %q, "context_window": 200000, "default_max_tokens": 1000}]
  }},
  "mcp": {"projmcp": {"type": "stdio", "command": %q,
    "args": ["-test.run=^TestConsentWatcherStdioHelper$"],
    "env": {"RUSH_TEST_CONSENT_WATCHER_STDIO": "1"}, "timeout": 60}}
}`, project.URL, projModel, filepath.ToSlash(exe))
	require.NoError(t, os.WriteFile(filepath.Join(projectRoot, "rush.json"), []byte(doc), 0o644))
	pending, err := config.PendingProjectCommands(projectRoot, dataDir)
	require.NoError(t, err)
	require.NotEmpty(t, pending)
	require.NoError(t, config.ApproveProjectCommands(projectRoot, dataDir, pending))
	store, err := config.Load(projectRoot, dataDir, false)
	require.NoError(t, err)
	projectProvider, ok := store.Config().Providers.Get("proj")
	require.True(t, ok)
	for name, gated := range map[string]bool{projMCPName: true, globMCPName: false} {
		definition, exists := store.MCPConfig(name)
		require.True(t, exists, name)
		require.Equal(t, gated, definition.LaunchAdmission() != nil, name)
	}

	// Exercise the IsConfigured early return with the same approved project.
	// This phase would fail even if the configured app below armed its watcher.
	func() {
		disabled := projectProvider
		disabled.Disable = true
		store.SetProviderRuntimeConfig("proj", disabled)
		require.False(t, store.Config().IsConfigured())
		conn, connectErr := db.Connect(ctx, dataDir)
		require.NoError(t, connectErr)
		defer func() { _ = db.Release(dataDir) }()
		providerless, newErr := New(ctx, conn, store)
		require.NoError(t, newErr)
		defer providerless.Shutdown()
		require.Nil(t, providerless.AgentCoordinator)
		require.NotNil(t, providerless.consentWatch, "a provider-less MCP app must arm consent watching")
		result := providerless.ShutdownWithResult()
		require.False(t, result.Forced)
		require.Empty(t, result.CleanupErrors)
	}()
	store.SetProviderRuntimeConfig("proj", projectProvider)
	store.Config().Providers.Set("glob", config.ProviderConfig{
		ID: "glob", Type: openaicompat.Name, BaseURL: global.URL, APIKey: "k",
		Models: []catwalk.Model{{ID: globModel, Name: globModel, ContextWindow: 200000, DefaultMaxTokens: 1000}},
	})
	store.SetSelectedModelRuntime(config.SelectedModelTypeSmart, config.SelectedModel{Provider: "proj", Model: projModel})
	store.SetSelectedModelRuntime(config.SelectedModelTypeFast, config.SelectedModel{Provider: "glob", Model: globModel})
	store.SetupAgents()
	require.NotNil(t, store.Config().ProviderAdmission("proj"))
	require.Nil(t, store.Config().ProviderAdmission("glob"))
	// Pin a real provider transport before revoke, so the probe below bypasses
	// the build-time gate and specifically checks the per-request boundary.
	pinnedClient, err := modelkit.ResolveProviderHTTPClient(store.Config(), projectProvider)
	require.NoError(t, err)
	if pinnedClient == nil {
		pinnedClient = http.DefaultClient
	}

	conn, err := db.Connect(ctx, dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Release(dataDir) })
	ticks := make(chan time.Time, 1)
	application, err := New(ctx, conn, store, func(o *newOptions) { o.consentTicks = ticks })
	require.NoError(t, err)
	t.Cleanup(application.Shutdown)
	t.Cleanup(releaseProject)
	t.Cleanup(releaseGlobal)
	require.NotNil(t, application.AgentCoordinator)
	require.NotNil(t, application.consentWatch)

	sess1, err := application.Sessions.Create(ctx, "Project turn")
	require.NoError(t, err)
	sess2, err := application.Sessions.Create(ctx, "Global turn")
	require.NoError(t, err)
	// A titled session with existing history suppresses background title
	// generation, so each started signal belongs to the actual smart turn.
	for _, id := range []string{sess1.ID, sess2.ID} {
		_, err := application.Messages.Create(ctx, id, message.CreateMessageParams{
			Role: message.User, Parts: []message.ContentPart{message.TextContent{Text: "seed"}},
		})
		require.NoError(t, err)
	}
	require.Eventually(t, func() bool {
		p, pok := mcp.GetState(projMCPName)
		g, gok := mcp.GetState(globMCPName)
		return pok && p.State == mcp.StateConnected && gok && g.State == mcp.StateConnected
	}, within, 10*time.Millisecond)

	projectDone := make(chan error, 1)
	type globalOutcome struct {
		result *fantasy.AgentResult
		err    error
	}
	globalDone := make(chan globalOutcome, 1)
	// Keep the unrelated config disk poller from reconciling MCP during
	// this test: the consent watcher alone must retire the project server.
	store.StopConfigDiskSync()
	waitStarted := func(name string, started <-chan struct{}) {
		t.Helper()
		select {
		case <-started:
		case <-time.After(within):
			t.Fatalf("%s turn did not dispatch", name)
		}
	}
	go func() {
		_, err := application.AgentCoordinator.Run(ctx, sess1.ID, "hi")
		projectDone <- err
	}()
	waitStarted("project", projectStarted)
	go func() {
		result, err := application.AgentCoordinator.RunWithOverrides(ctx, sess2.ID, "hi", &agent.ModelOverride{Provider: "glob", Model: globModel}, nil)
		globalDone <- globalOutcome{result: result, err: err}
	}()
	waitStarted("global", globalStarted)
	generation := store.Generation()

	removed, err := config.RevokeProjectCommands(projectRoot, dataDir)
	require.NoError(t, err)
	require.Positive(t, removed)
	// Drive the production worker after both requests and the revoke.
	ticks <- time.Now()
	select {
	case <-projectDone:
		// Cancellation may preserve partial output; assert that Run returned
		// while its HTTP handler was still blocked, not a particular error.
	case <-time.After(within):
		t.Fatal("watcher did not drain the project turn")
	}
	require.Eventually(t, func() bool {
		state, ok := mcp.GetState(projMCPName)
		return ok && state.State == mcp.StateDisabled && state.Client == nil
	}, within, 10*time.Millisecond, "watcher must retire the project MCP session")
	globalState, ok := mcp.GetState(globMCPName)
	require.True(t, ok)
	require.Equal(t, mcp.StateConnected, globalState.State)
	require.NotNil(t, globalState.Client)

	// The same-generation default pair was cached by the first Run. A
	// cache hit could only deny at dispatch, not during model resolution.
	require.Equal(t, generation, store.Generation(), "reload must not invalidate the pair")
	cacheCtx, cancelCache := context.WithTimeout(ctx, within)
	defer cancelCache()
	_, err = application.AgentCoordinator.Run(cacheCtx, sess1.ID, "after revoke")
	require.True(t, modelkit.IsProviderAdmissionDenied(err), "rebuild must deny: %v", err)
	require.ErrorContains(t, err, "failed to resolve session models: failed to build models:")

	select {
	case outcome := <-globalDone:
		t.Fatalf("global turn returned before release: %v", outcome.err)
	default:
	}
	releaseGlobal()
	select {
	case outcome := <-globalDone:
		require.NoError(t, outcome.err)
		require.NotNil(t, outcome.result)
		require.Equal(t, fantasy.FinishReasonStop, outcome.result.Response.FinishReason)
	case <-time.After(within):
		t.Fatal("global turn did not finish after release")
	}

	probeCtx, cancelProbe := context.WithTimeout(ctx, within)
	defer cancelProbe()
	probe, err := http.NewRequestWithContext(probeCtx, http.MethodGet, project.URL, nil)
	require.NoError(t, err)
	response, err := pinnedClient.Do(probe)
	if response != nil {
		_ = response.Body.Close()
	}
	require.True(t, modelkit.IsProviderAdmissionDenied(err), "pinned transport must reject the revoked request: %v", err)
	require.EqualValues(t, 1, projectRequests.Load(), "no new request may reach the project server after revoke")

	releaseProject()
	result := application.ShutdownWithResult()
	require.False(t, result.Forced)
	require.Empty(t, result.CleanupErrors)
}

// TestConsentWatcherStdioHelper is re-executed as the real project MCP child.
func TestConsentWatcherStdioHelper(t *testing.T) {
	if os.Getenv("RUSH_TEST_CONSENT_WATCHER_STDIO") != "1" {
		return
	}
	server := modelmcp.NewServer(&modelmcp.Implementation{Name: "projmcp"}, nil)
	modelmcp.AddTool(server, &modelmcp.Tool{Name: "echo"}, func(context.Context, *modelmcp.CallToolRequest, any) (*modelmcp.CallToolResult, any, error) {
		return &modelmcp.CallToolResult{Content: []modelmcp.Content{&modelmcp.TextContent{Text: "ok"}}}, nil, nil
	})
	if err := server.Run(context.Background(), &modelmcp.StdioTransport{}); err != nil && !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
}
