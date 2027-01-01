package mcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

func TestOperationLeaseRetiresBlockedCallWithoutWriterConvoy(t *testing.T) {
	const name = "blocked-operation-lease"
	started := make(chan struct{})
	release := make(chan struct{})

	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	server := mcp.NewServer(&mcp.Implementation{Name: "lease-server"}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: "blocked"}, func(ctx context.Context, _ *mcp.CallToolRequest, _ any) (*mcp.CallToolResult, any, error) {
		close(started)
		select {
		case <-release:
			return &mcp.CallToolResult{}, nil, nil
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	})
	serverSession, err := server.Connect(context.Background(), serverTransport, nil)
	require.NoError(t, err)
	defer serverSession.Close()
	clientSession, err := mcp.NewClient(&mcp.Implementation{Name: "lease-client"}, nil).
		Connect(context.Background(), clientTransport, nil)
	require.NoError(t, err)
	defer clientSession.Close()

	owner, err := Acquire()
	require.NoError(t, err)
	defer func() { require.NoError(t, owner.Close(context.Background())) }()
	store := config.NewTestStore(&config.Config{MCP: config.MCPs{
		name: {Type: config.MCPStdio, Command: "unused"},
	}})
	session := &ClientSession{ClientSession: clientSession}
	sessions.Set(name, session)
	states.Set(name, ClientInfo{Name: name, State: StateConnected, Client: session})

	lease, err := getOrRenewClient(context.Background(), store, name)
	require.NoError(t, err)
	callDone := make(chan error, 1)
	go func() {
		_, callErr := lease.session.CallTool(lease.ctx, &mcp.CallToolParams{Name: "blocked"})
		callDone <- callErr
	}()
	<-started

	writerDone := make(chan struct{})
	go func() {
		serverLease := serverLeaseFor(name)
		serverLease.Lock()
		sessions.Del(name)
		retireMCPClient(name, session)
		serverLease.Unlock()
		close(writerDone)
	}()
	select {
	case <-writerDone:
	case <-time.After(time.Second):
		t.Fatal("writer remained behind an in-flight network operation")
	}

	close(release)
	select {
	case <-callDone:
	case <-time.After(time.Second):
		t.Fatal("blocked operation did not finish after retirement")
	}
	lease.close()
	require.Eventually(t, func() bool {
		session.operationMu.Lock()
		defer session.operationMu.Unlock()
		return session.retired && session.operationRefs == 0
	}, time.Second, time.Millisecond)
}

func TestCancelledFollowerLeavesOwnerInitReference(t *testing.T) {
	const name = "cancelled-follower"
	owner, err := Acquire()
	require.NoError(t, err)
	store := config.NewTestStore(&config.Config{MCP: config.MCPs{
		name: {Type: config.MCPStdio, Command: "unused"},
	}})
	session := &ClientSession{}
	sessions.Set(name, session)
	t.Cleanup(func() { sessions.Del(name) })
	lease := serverLeaseFor(name)
	lease.Lock()

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	_, err = getOrRenewClient(ctx, store, name)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	lease.Unlock()
	require.NoError(t, owner.Close(context.Background()))
}

func TestOperationLeaseDefersCloseUntilFinalReference(t *testing.T) {
	var closeCalls atomic.Int32
	session := &ClientSession{cancel: func() { closeCalls.Add(1) }}
	operationCtx, release, ok := session.acquireOperation(context.Background())
	require.True(t, ok)
	require.NoError(t, operationCtx.Err())
	require.False(t, session.retire())
	require.Zero(t, closeCalls.Load())

	var released sync.WaitGroup
	released.Add(1)
	go func() {
		defer released.Done()
		release()
	}()
	released.Wait()
	require.Eventually(t, func() bool { return closeCalls.Load() == 1 }, time.Second, time.Millisecond)
	require.True(t, session.retire())
}

func TestRetiredSessionsCancelBeforeABlockedClose(t *testing.T) {
	owner, err := Acquire()
	require.NoError(t, err)

	releaseFirstClose := make(chan struct{})
	var releaseFirstOnce sync.Once
	releaseFirst := func() { releaseFirstOnce.Do(func() { close(releaseFirstClose) }) }
	firstCloseStarted := make(chan struct{})
	var closeStarts atomic.Int32
	owner.closer.mu.Lock()
	owner.closer.beforeClose = func(closeRequest) {
		closeStarts.Add(1)
	}
	owner.closer.mu.Unlock()
	defer func() {
		releaseFirst()
		owner.closer.mu.Lock()
		owner.closer.beforeClose = nil
		owner.closer.mu.Unlock()
		require.NoError(t, owner.Close(context.Background()))
	}()

	first := &ClientSession{
		cancel: func() {},
		terminal: func() {
			close(firstCloseStarted)
			<-releaseFirstClose
		},
	}
	lifecycleMu.Lock()
	owner.trackSessionLocked(first, "blocked-first")
	lifecycleMu.Unlock()
	retireMCPClient("blocked-first", first)
	select {
	case <-firstCloseStarted:
	case <-time.After(time.Second):
		t.Fatal("first retired session did not enter Close")
	}

	const laterCount = 3
	later := make([]*ClientSession, 0, laterCount)
	canceled := make([]chan struct{}, 0, laterCount)
	var laterCloseCalls atomic.Int32
	var laterCancelCalls atomic.Int32
	var laterCleanupCalls atomic.Int32
	for i := 0; i < laterCount; i++ {
		cancelled := make(chan struct{})
		cancelOnce := sync.Once{}
		session := &ClientSession{
			cancel: func() {
				laterCancelCalls.Add(1)
				cancelOnce.Do(func() { close(cancelled) })
			},
			terminal: func() { laterCloseCalls.Add(1) },
			cleanup:  func() { laterCleanupCalls.Add(1) },
		}
		lifecycleMu.Lock()
		owner.trackSessionLocked(session, "blocked-later")
		lifecycleMu.Unlock()
		later = append(later, session)
		canceled = append(canceled, cancelled)
		retireMCPClient("blocked-later", session)
	}

	for _, cancelled := range canceled {
		select {
		case <-cancelled:
		case <-time.After(time.Second):
			t.Fatal("retired session lifetime context was not canceled before enqueue")
		}
	}
	require.Equal(t, int32(1), closeStarts.Load(), "the blocked closer must remain serial")
	require.Equal(t, int32(laterCount), laterCancelCalls.Load())
	require.Zero(t, laterCloseCalls.Load(), "later Close calls must remain queued")
	require.Zero(t, laterCleanupCalls.Load(), "later cleanup must remain queued")
	for _, session := range later {
		select {
		case <-session.closedDone():
			t.Fatal("later session closed while the first Close was blocked")
		default:
		}
	}

	releaseFirst()
	for _, session := range later {
		select {
		case <-session.closedDone():
		case <-time.After(time.Second):
			t.Fatal("closer did not drain a later retired session")
		}
	}
	require.Equal(t, int32(laterCount), laterCloseCalls.Load())
}

func TestPinnedRetirementCancelsOnFinalReleaseBeforeBlockedClose(t *testing.T) {
	owner, err := Acquire()
	require.NoError(t, err)
	defer func() { require.NoError(t, owner.Close(context.Background())) }()

	canceled := make(chan struct{})
	closeStarted := make(chan struct{})
	releaseClose := make(chan struct{})
	var releaseOnce sync.Once
	releaseBarrier := func() { releaseOnce.Do(func() { close(releaseClose) }) }
	defer releaseBarrier()
	var cancelOnce sync.Once
	var cancelCalls atomic.Int32
	session := &ClientSession{
		cancel: func() {
			cancelCalls.Add(1)
			cancelOnce.Do(func() { close(canceled) })
		},
		terminal: func() {
			close(closeStarted)
			<-releaseClose
		},
	}
	lifecycleMu.Lock()
	owner.trackSessionLocked(session, "pinned-retirement")
	lifecycleMu.Unlock()

	_, release, usable := session.acquireOperation(context.Background())
	require.True(t, usable)
	require.False(t, session.retire())
	select {
	case <-canceled:
		t.Fatal("pinned retirement canceled the lifetime context")
	default:
	}

	released := make(chan struct{})
	go func() {
		release()
		close(released)
	}()
	select {
	case <-released:
	case <-time.After(time.Second):
		t.Fatal("final operation release waited for blocked Close")
	}
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("final operation release did not cancel the lifetime context")
	}
	require.Equal(t, int32(1), cancelCalls.Load())
	select {
	case <-closeStarted:
	case <-time.After(time.Second):
		t.Fatal("final operation release did not queue Close")
	}
	select {
	case <-session.closedDone():
		t.Fatal("blocked Close completed before its barrier was released")
	default:
	}
	releaseBarrier()
	select {
	case <-session.closedDone():
	case <-time.After(time.Second):
		t.Fatal("Close did not finish after its barrier was released")
	}
}

func TestRenewalRetainsLeaseIdentityUntilAfterPublish(t *testing.T) {
	const name = "renewal-identity-barrier"
	beginReached := make(chan struct{})
	releaseBegin := make(chan struct{})
	publishReached := make(chan struct{})
	releasePublish := make(chan struct{})
	afterUnlockReached := make(chan *serverLease, 1)
	releaseAfterUnlock := make(chan struct{})
	endSnapshot := make(chan struct {
		lease *serverLease
		refs  int
	}, 1)
	oldTransport, oldClientTransport := mcp.NewInMemoryTransports()
	oldServer := mcp.NewServer(&mcp.Implementation{Name: "old-server"}, nil)
	oldServer.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, request mcp.Request) (mcp.Result, error) {
			if method == "ping" {
				return nil, context.Canceled
			}
			return next(ctx, method, request)
		}
	})
	oldServerSession, err := oldServer.Connect(context.Background(), oldTransport, nil)
	require.NoError(t, err)
	defer oldServerSession.Close()
	oldClient, err := mcp.NewClient(&mcp.Implementation{Name: "old-client"}, nil).
		Connect(context.Background(), oldClientTransport, nil)
	require.NoError(t, err)

	newServer := mcp.NewServer(&mcp.Implementation{Name: "new-server"}, nil)
	httpServer := newTestStreamableServer(t, newServer)
	store := persistedMCPStore(t, name, httpServer.URL, false)
	owner, err := Acquire()
	require.NoError(t, err)
	defer func() { require.NoError(t, owner.Close(context.Background())) }()
	old := &ClientSession{ClientSession: oldClient}
	sessions.Set(name, old)
	states.Set(name, ClientInfo{Name: name, State: StateConnected, Client: old})

	lease := serverLeaseFor(name)
	lease.Lock()
	lease.renewalBeginHook = func() {
		close(beginReached)
		<-releaseBegin
	}
	lease.renewalPublishHook = func() {
		close(publishReached)
		<-releasePublish
	}
	lease.renewalAfterPublishUnlockHook = func() {
		writerLease := serverLeaseFor(name)
		writerLease.Lock()
		writerLease.Unlock()
		afterUnlockReached <- writerLease
		<-releaseAfterUnlock
	}
	lease.renewalEndHook = func() {
		leases.mu.Lock()
		registered := leases.entries[name]
		refs := 0
		if registered != nil {
			refs = registered.refs
		}
		leases.mu.Unlock()
		endSnapshot <- struct {
			lease *serverLease
			refs  int
		}{lease: registered, refs: refs}
	}
	require.True(t, lease.registry.retain(lease))
	lease.Unlock()

	result := make(chan *clientLease, 1)
	errs := make(chan error, 1)
	go func() {
		client, renewErr := getOrRenewClient(context.Background(), store, name)
		if renewErr != nil {
			errs <- renewErr
			return
		}
		result <- client
	}()
	<-beginReached
	// The renewal now owns its identity and renewal refs. Release the setup
	// ref before any publish/unlock window is observed.
	lease.registry.release(lease)
	leases.mu.Lock()
	registered := leases.entries[name]
	refs := 0
	if registered != nil {
		refs = registered.refs
	}
	leases.mu.Unlock()
	require.Same(t, lease, registered)
	require.Equal(t, 3, refs)
	close(releaseBegin)
	<-publishReached
	leases.mu.Lock()
	registered = leases.entries[name]
	refs = 0
	if registered != nil {
		refs = registered.refs
	}
	leases.mu.Unlock()
	require.Same(t, lease, registered)
	// The setup ref is gone: only the operation, renewal, and candidate lock
	// transition refs are present before the writer is admitted.
	require.Equal(t, 3, refs)

	close(releasePublish)
	writerLease := <-afterUnlockReached
	leases.mu.Lock()
	registered = leases.entries[name]
	refs = 0
	if registered != nil {
		refs = registered.refs
	}
	leases.mu.Unlock()
	require.Same(t, lease, registered)
	require.Same(t, lease, writerLease)
	// The setup ref is gone and the lookup happened after publish Unlock:
	// operation and renewal refs are the only remaining production refs.
	require.Equal(t, 2, refs)
	close(releaseAfterUnlock)
	snapshot := <-endSnapshot
	require.Same(t, lease, snapshot.lease)
	require.Equal(t, 1, snapshot.refs, "the operation identity ref must survive endRenewal")
	select {
	case err := <-errs:
		t.Fatalf("renewal failed: %v", err)
	case renewed := <-result:
		renewed.close()
	}
	lease.mu.Lock()
	lease.renewalBeginHook = nil
	lease.renewalPublishHook = nil
	lease.renewalEndHook = nil
	lease.mu.Unlock()
	require.Eventually(t, func() bool {
		leases.mu.Lock()
		defer leases.mu.Unlock()
		return leases.entries[name] == nil && lease.refs == 0
	}, time.Second, time.Millisecond)
}

func newTestStreamableServer(t *testing.T, server *mcp.Server) *httptest.Server {
	t.Helper()
	httpServer := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return server
	}, nil))
	cleanupTestMCPServer(t, server, httpServer)
	return httpServer
}

// pingBlockingSession publishes an in-memory server whose ping gets no answer
// while blockPing reports true. Its "blocked" tool runs until release closes.
func pingBlockingSession(t *testing.T, name string, blockPing func() bool, started, release chan struct{}) *ClientSession {
	t.Helper()
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	server := mcp.NewServer(&mcp.Implementation{Name: name}, nil)
	server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, request mcp.Request) (mcp.Result, error) {
			if method == "ping" && blockPing() {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return next(ctx, method, request)
		}
	})
	mcp.AddTool(server, &mcp.Tool{Name: "blocked"}, func(ctx context.Context, _ *mcp.CallToolRequest, _ any) (*mcp.CallToolResult, any, error) {
		close(started)
		select {
		case <-release:
			return &mcp.CallToolResult{}, nil, nil
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	})
	mcp.AddTool(server, &mcp.Tool{Name: "quick"}, func(context.Context, *mcp.CallToolRequest, any) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{}, nil, nil
	})
	serverSession, err := server.Connect(context.Background(), serverTransport, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = serverSession.Close() })
	clientSession, err := mcp.NewClient(&mcp.Implementation{Name: "ping-client"}, nil).
		Connect(context.Background(), clientTransport, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = clientSession.Close() })
	return &ClientSession{ClientSession: clientSession}
}

func TestUnansweredPingKeepsSessionWithRunningCall(t *testing.T) {
	const name = "busy-ping"
	started, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	releaseCall := func() { releaseOnce.Do(func() { close(release) }) }
	var busy atomic.Bool
	session := pingBlockingSession(t, name, busy.Load, started, release)

	owner, err := Acquire()
	require.NoError(t, err)
	defer func() { require.NoError(t, owner.Close(context.Background())) }()
	defer releaseCall()
	store := config.NewTestStore(&config.Config{MCP: config.MCPs{
		name: {Type: config.MCPStdio, Command: "unused", Timeout: 1},
	}})
	sessions.Set(name, session)
	states.Set(name, ClientInfo{Name: name, State: StateConnected, Client: session})

	first := make(chan error, 1)
	go func() {
		_, callErr := RunTool(context.Background(), store, name, "blocked", "{}")
		first <- callErr
	}()
	select {
	case <-started:
	case callErr := <-first:
		t.Fatalf("first call ended early: %v", callErr)
	case <-time.After(5 * time.Second):
		t.Fatal("first call did not start")
	}
	busy.Store(true)

	_, err = RunTool(context.Background(), store, name, "quick", "{}")
	require.NoError(t, err)
	current, ok := sessions.Get(name)
	require.True(t, ok)
	require.Same(t, session, current)

	releaseCall()
	select {
	case callErr := <-first:
		require.NoError(t, callErr)
	case <-time.After(5 * time.Second):
		t.Fatal("first call did not finish")
	}
}

func TestUnansweredPingReplacesSessionThatOnlyProbesPin(t *testing.T) {
	const name = "idle-ping"
	session := pingBlockingSession(t, name, func() bool { return true }, make(chan struct{}), make(chan struct{}))
	httpServer := newTestStreamableServer(t, mcp.NewServer(&mcp.Implementation{Name: "replacement"}, nil))
	store := isolatedMCPStore(t)
	require.NoError(t, store.SetConfigField(config.ScopeGlobal, "mcp."+name, config.MCPConfig{
		Type: config.MCPHttp, URL: httpServer.URL, Timeout: 1,
	}))
	owner, err := Acquire()
	require.NoError(t, err)
	defer func() { require.NoError(t, owner.Close(context.Background())) }()
	sessions.Set(name, session)
	states.Set(name, ClientInfo{Name: name, State: StateConnected, Client: session})
	// What a concurrent health probe holds.
	_, releaseProbe, usable := session.acquireOperation(context.Background())
	require.True(t, usable)
	defer releaseProbe()

	lease, err := getOrRenewClient(context.Background(), store, name)
	require.NoError(t, err)
	defer lease.close()
	require.NotSame(t, session, lease.session)
}

// switchableServer serves MCP over HTTP and answers 503 while down is set.
func switchableServer(t *testing.T) (url string, down *atomic.Bool, refused *atomic.Int32) {
	t.Helper()
	down, refused = new(atomic.Bool), new(atomic.Int32)
	server := mcp.NewServer(&mcp.Implementation{Name: "switchable"}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: "quick"}, func(context.Context, *mcp.CallToolRequest, any) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{}, nil, nil
	})
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil)
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			refused.Add(1)
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	cleanupTestMCPServer(t, server, httpServer)
	return httpServer.URL, down, refused
}

func TestNextCallReconnectsAfterFailedRenewal(t *testing.T) {
	const name = "reconnect-after-renewal"
	url, down, _ := switchableServer(t)
	store := persistedMCPStore(t, name, url, false)
	owner, err := Acquire()
	require.NoError(t, err)
	defer func() { require.NoError(t, owner.Close(context.Background())) }()
	require.NoError(t, InitializeSingle(context.Background(), name, store))

	down.Store(true)
	_, err = RunTool(context.Background(), store, name, "quick", "{}")
	require.Error(t, err)
	require.False(t, hasSession(name))

	down.Store(false)
	_, err = RunTool(context.Background(), store, name, "quick", "{}")
	require.NoError(t, err)
}

// One-line break: pacing after success blocks the next failed-session reconnect.
func TestSuccessfulReconnectDoesNotPaceLaterFailure(t *testing.T) {
	const name = "reconnect-success-not-paced"
	url, down, _ := switchableServer(t)
	down.Store(true)
	store := persistedMCPStore(t, name, url, false)
	owner, err := Acquire()
	require.NoError(t, err)
	defer func() { require.NoError(t, owner.Close(context.Background())) }()
	require.Error(t, owner.InitializeSingle(context.Background(), name, store))

	down.Store(false)
	_, err = owner.RunTool(context.Background(), store, name, "quick", "{}")
	require.NoError(t, err)

	down.Store(true)
	_, err = owner.RunTool(context.Background(), store, name, "quick", "{}")
	require.Error(t, err)
	down.Store(false)
	_, err = owner.RunTool(context.Background(), store, name, "quick", "{}")
	require.NoError(t, err)
}

func TestReconnectAfterFailedStartIsPaced(t *testing.T) {
	const name = "reconnect-paced"
	url, down, refused := switchableServer(t)
	down.Store(true)
	store := persistedMCPStore(t, name, url, false)
	owner, err := Acquire()
	require.NoError(t, err)
	defer func() { require.NoError(t, owner.Close(context.Background())) }()
	require.Error(t, InitializeSingle(context.Background(), name, store))

	before := refused.Load()
	_, err = RunTool(context.Background(), store, name, "quick", "{}")
	require.ErrorContains(t, err, "not available")
	attempted := refused.Load()
	require.Greater(t, attempted, before, "the first call must try to reconnect")

	_, err = RunTool(context.Background(), store, name, "quick", "{}")
	require.ErrorContains(t, err, "not available")
	require.Equal(t, attempted, refused.Load(), "a second attempt must wait for the pause")
}
