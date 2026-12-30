package nettransport

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/kit/dev/testguard"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) { testguard.Main(m) }

// errResponsesWSAdmissionDeniedTest is the caller-owned consent denial these
// tests expect to be returned verbatim from the dial gate and from every
// established outbound write.
var errResponsesWSAdmissionDeniedTest = errors.New("consent denied by test gate")

func responsesWSTestOptions(rawURL string) ResponsesWSOptions {
	return ResponsesWSOptions{
		Protocol:    "responses=v1",
		Endpoint:    strings.Replace(rawURL, "http://", "ws://", 1),
		AuthHeaders: http.Header{"Authorization": []string{"Bearer responses-test-secret"}},
		Headers:     http.Header{"OpenAI-Beta": []string{"responses=v1"}},
		Owner:       ResponsesWSOwner{AccountID: "account-test", AuthRevision: "credential-revision-test", ConversationID: "conversation-test"},
	}
}

func responsesWSTestServer(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return server
}

func responsesWSUpgrade(t *testing.T, w http.ResponseWriter, r *http.Request) *websocket.Conn {
	t.Helper()
	conn, err := (&websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}).Upgrade(w, r, nil)
	if err != nil {
		t.Errorf("websocket upgrade: %v", err)
		return nil
	}
	return conn
}

func TestResponsesWSDialCancellationUnblocksHandshake(t *testing.T) {
	entered := make(chan struct{})
	server := responsesWSTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-r.Context().Done()
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := DialResponsesWebSocket(ctx, responsesWSTestOptions(server.URL))
		done <- err
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("handshake did not reach local endpoint")
	}
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("handshake did not return after cancellation")
	}
}

func TestResponsesWSRedirectDoesNotForwardAuthorization(t *testing.T) {
	var targetHits int
	var mu sync.Mutex
	target := responsesWSTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		targetHits++
		mu.Unlock()
		_, _ = w.Write([]byte("redirect target"))
	})
	redirect := responsesWSTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	})
	_, err := DialResponsesWebSocket(context.Background(), responsesWSTestOptions(redirect.URL))
	var handshake *ResponsesWSHandshakeError
	require.ErrorAs(t, err, &handshake)
	require.Equal(t, http.StatusFound, handshake.Status)
	mu.Lock()
	require.Zero(t, targetHits)
	mu.Unlock()
}

func TestResponsesWSProxyAndCustomDNSPolicy(t *testing.T) {
	dns := startDNSServer(t, loopbackIP)
	var wsRequests atomic.Int32
	target := responsesWSTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "Bearer responses-test-secret", r.Header.Get("Authorization"))
		require.Equal(t, "responses=v1", r.Header.Get("OpenAI-Beta"))
		conn := responsesWSUpgrade(t, w, r)
		if conn == nil {
			return
		}
		defer conn.Close()
		_, _, err := conn.ReadMessage()
		require.NoError(t, err)
		wsRequests.Add(1)
		require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte("raw reply")))
	})
	targetAddr := hostOnlyOfURL(t, target.URL)
	targetPort := requirePort(t, targetAddr)
	proxy := newResponsesWSTestProxy(t, map[string]string{
		dns.tcpAddr(): dns.tcpAddr(),
		net.JoinHostPort("127.0.0.1", strconv.Itoa(targetPort)): targetAddr,
	})
	options := responsesWSTestOptions("http://responses-dns.invalid:" + strconv.Itoa(targetPort) + "/v1/responses")
	options.Network = config.NetworkConfig{
		Proxy:     "http://proxy-user:proxy-pass@" + proxy.addr(),
		DNSServer: dns.tcpAddr(),
	}
	conn, err := DialResponsesWebSocket(context.Background(), options)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.BeginExchange())
	require.NoError(t, conn.SendRaw(context.Background(), []byte("raw request")))
	reply, err := conn.ReceiveRaw(context.Background())
	require.NoError(t, err)
	require.Equal(t, []byte("raw reply"), reply)
	require.NoError(t, conn.MarkCompleted())
	require.True(t, conn.Reusable())
	// A and AAAA each use a separate authenticated DNS tunnel before the WS tunnel.
	require.Equal(t, []string{dns.tcpAddr(), dns.tcpAddr(), net.JoinHostPort("127.0.0.1", strconv.Itoa(targetPort))}, proxy.authorities())
	proxyAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("proxy-user:proxy-pass"))
	require.Equal(t, []string{proxyAuth, proxyAuth, proxyAuth}, proxy.authValues())
	require.Contains(t, dns.names(), "responses-dns.invalid")
	require.Equal(t, int32(1), wsRequests.Load())
}

func TestResponsesWSBeforeSendCancellationIsRetrySafe(t *testing.T) {
	server := responsesWSTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		conn := responsesWSUpgrade(t, w, r)
		if conn != nil {
			defer conn.Close()
			_, _, _ = conn.ReadMessage()
		}
	})
	conn, err := DialResponsesWebSocket(context.Background(), responsesWSTestOptions(server.URL))
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.BeginExchange())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err = conn.SendRaw(ctx, []byte("not written"))
	var sendErr *ResponsesWSError
	require.ErrorAs(t, err, &sendErr)
	require.Equal(t, ResponsesWSSendNotSent, sendErr.State())
	require.True(t, sendErr.RetrySafe())
	require.False(t, sendErr.NoReplay())
	require.False(t, conn.Reusable())
}

func TestResponsesWSRawSendReceiveStateAndExplicitCompletion(t *testing.T) {
	requests := make(chan []byte, 1)
	server := responsesWSTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		conn := responsesWSUpgrade(t, w, r)
		if conn == nil {
			return
		}
		defer conn.Close()
		_, request, err := conn.ReadMessage()
		require.NoError(t, err)
		requests <- request
		require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed"}`)))
	})
	conn, err := DialResponsesWebSocket(context.Background(), responsesWSTestOptions(server.URL))
	require.NoError(t, err)
	defer conn.Close()
	require.False(t, conn.Reusable())
	require.NoError(t, conn.BeginExchange())
	frame := []byte(`{"type":"response.create","input":"opaque"}`)
	require.NoError(t, conn.SendRaw(context.Background(), frame))
	require.Equal(t, ResponsesWSSendPossiblySent, conn.State())
	require.Equal(t, frame, <-requests)
	received, err := conn.ReceiveRaw(context.Background())
	require.NoError(t, err)
	require.Equal(t, []byte(`{"type":"response.completed"}`), received)
	require.Equal(t, ResponsesWSStreaming, conn.State())
	require.NoError(t, conn.MarkCompleted())
	require.Equal(t, ResponsesWSCompleted, conn.State())
	require.True(t, conn.Reusable())
	require.NoError(t, conn.BeginExchange())
	require.False(t, conn.Reusable())
}

func TestResponsesWSFailedWriteIsAmbiguousAndNeverReplayable(t *testing.T) {
	wire := &responsesWSTestWire{writeErr: errors.New("synthetic partial write")}
	conn := newResponsesWSTestConn(wire, 64, 128)
	require.NoError(t, conn.BeginExchange())
	err := conn.SendRaw(context.Background(), []byte("frame"))
	var sendErr *ResponsesWSError
	require.ErrorAs(t, err, &sendErr)
	require.Equal(t, ResponsesWSSendPossiblySent, sendErr.State())
	require.False(t, sendErr.RetrySafe())
	require.True(t, sendErr.NoReplay())
	require.Equal(t, []byte("frame"), wire.written)
	require.True(t, wire.closed)
}

// Breaking edit: remove the reasonless transport hint from ResponsesWSError.Error.
func TestResponsesWSBrokenSocketErrorPointsToRushLog(t *testing.T) {
	server := responsesWSTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		conn := responsesWSUpgrade(t, w, r)
		if conn == nil {
			return
		}
		defer conn.Close()
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
		_ = conn.UnderlyingConn().Close()
	})
	conn, err := DialResponsesWebSocket(context.Background(), responsesWSTestOptions(server.URL))
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.BeginExchange())
	require.NoError(t, conn.SendRaw(context.Background(), []byte("request")))
	_, err = conn.ReceiveRaw(context.Background())
	var receiveErr *ResponsesWSError
	require.ErrorAs(t, err, &receiveErr)
	require.Contains(t, err.Error(), "responses websocket: receive failed (possibly_sent)")
	require.Contains(t, err.Error(), "; see Rush log for details")
}

func TestResponsesWSMidstreamDisconnectIsNoReplay(t *testing.T) {
	ready := make(chan struct{})
	server := responsesWSTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		conn := responsesWSUpgrade(t, w, r)
		if conn == nil {
			return
		}
		defer conn.Close()
		_, _, err := conn.ReadMessage()
		require.NoError(t, err)
		close(ready)
		require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte("first event")))
		_ = conn.UnderlyingConn().Close()
	})
	conn, err := DialResponsesWebSocket(context.Background(), responsesWSTestOptions(server.URL))
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.BeginExchange())
	require.NoError(t, conn.SendRaw(context.Background(), []byte("request")))
	<-ready
	first, err := conn.ReceiveRaw(context.Background())
	require.NoError(t, err)
	require.Equal(t, []byte("first event"), first)
	_, err = conn.ReceiveRaw(context.Background())
	var receiveErr *ResponsesWSError
	require.ErrorAs(t, err, &receiveErr)
	require.Equal(t, ResponsesWSStreaming, receiveErr.State())
	require.True(t, receiveErr.NoReplay())
	require.False(t, conn.Reusable())
}

func TestResponsesWSReadTimeoutIsBoundedAndNoReplay(t *testing.T) {
	server := responsesWSTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		conn := responsesWSUpgrade(t, w, r)
		if conn == nil {
			return
		}
		defer conn.Close()
		_, _, _ = conn.ReadMessage()
		// Hijacked request contexts do not observe client disconnects; read the socket.
		_, _, _ = conn.ReadMessage()
	})
	options := responsesWSTestOptions(server.URL)
	options.IOTimeout = 100 * time.Millisecond
	conn, err := DialResponsesWebSocket(context.Background(), options)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.BeginExchange())
	require.NoError(t, conn.SendRaw(context.Background(), []byte("request")))
	started := time.Now()
	_, err = conn.ReceiveRaw(context.Background())
	var receiveErr *ResponsesWSError
	require.ErrorAs(t, err, &receiveErr)
	require.True(t, receiveErr.NoReplay())
	require.Less(t, time.Since(started), 2*time.Second)
	require.False(t, conn.Reusable())
}

func TestResponsesWSFrameAndExchangeBudgets(t *testing.T) {
	t.Run("outbound frame budget is retry-safe before write", func(t *testing.T) {
		wire := &responsesWSTestWire{}
		conn := newResponsesWSTestConn(wire, 4, 8)
		require.NoError(t, conn.BeginExchange())
		err := conn.SendRaw(context.Background(), []byte("12345"))
		var sendErr *ResponsesWSError
		require.ErrorAs(t, err, &sendErr)
		require.True(t, sendErr.RetrySafe())
		require.Empty(t, wire.written)
	})
	t.Run("inbound frame limit closes and forbids replay", func(t *testing.T) {
		server := responsesWSTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			conn := responsesWSUpgrade(t, w, r)
			if conn == nil {
				return
			}
			defer conn.Close()
			_, _, _ = conn.ReadMessage()
			_ = conn.WriteMessage(websocket.TextMessage, []byte("12345"))
		})
		options := responsesWSTestOptions(server.URL)
		options.MaxFrameBytes = 4
		options.MaxExchangeBytes = 8
		conn, err := DialResponsesWebSocket(context.Background(), options)
		require.NoError(t, err)
		defer conn.Close()
		require.NoError(t, conn.BeginExchange())
		require.NoError(t, conn.SendRaw(context.Background(), []byte("ok")))
		_, err = conn.ReceiveRaw(context.Background())
		var receiveErr *ResponsesWSError
		require.ErrorAs(t, err, &receiveErr)
		require.True(t, receiveErr.NoReplay())
	})
	t.Run("total inbound exchange budget", func(t *testing.T) {
		server := responsesWSTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			conn := responsesWSUpgrade(t, w, r)
			if conn == nil {
				return
			}
			defer conn.Close()
			_, _, _ = conn.ReadMessage()
			_ = conn.WriteMessage(websocket.TextMessage, []byte("1234"))
			_ = conn.WriteMessage(websocket.TextMessage, []byte("5678"))
		})
		options := responsesWSTestOptions(server.URL)
		options.MaxFrameBytes = 4
		options.MaxExchangeBytes = 6
		conn, err := DialResponsesWebSocket(context.Background(), options)
		require.NoError(t, err)
		defer conn.Close()
		require.NoError(t, conn.BeginExchange())
		require.NoError(t, conn.SendRaw(context.Background(), []byte("x")))
		_, err = conn.ReceiveRaw(context.Background())
		require.NoError(t, err)
		_, err = conn.ReceiveRaw(context.Background())
		var receiveErr *ResponsesWSError
		require.ErrorAs(t, err, &receiveErr)
		require.True(t, receiveErr.NoReplay())
	})
}

func TestResponsesWSAuthAndProtocolHeadersAreAdapterOwned(t *testing.T) {
	auth := http.Header{"Authorization": []string{"Bearer adapter-token"}, "X-Account": []string{"tenant-7"}}
	headers := make(http.Header)
	headers.Set("OpenAI-Beta", "responses=v2")
	options := ResponsesWSOptions{
		Protocol:    "responses-v2-opaque-protocol",
		Endpoint:    "ws://127.0.0.1/v1/responses",
		AuthHeaders: auth,
		Headers:     headers,
		Owner:       ResponsesWSOwner{AccountID: "tenant-7", AuthRevision: "rev-2", ConversationID: "conversation"},
	}
	require.NoError(t, validateResponsesWSOptions(&options))
	require.Equal(t, "Bearer adapter-token", auth.Get("Authorization"))
	require.Equal(t, "responses=v2", headers.Get("OpenAI-Beta"))
	require.Equal(t, "responses=v2", options.Headers.Get("OpenAI-Beta"))
}

func TestResponsesWSOptionsHaveHardUpperBounds(t *testing.T) {
	options := ResponsesWSOptions{
		Protocol:         "responses=v1",
		Endpoint:         "ws://127.0.0.1/",
		AuthToken:        "token",
		Owner:            ResponsesWSOwner{AccountID: "account", AuthRevision: "revision", ConversationID: "conversation"},
		HandshakeTimeout: time.Hour,
		IOTimeout:        time.Hour,
		MaxFrameBytes:    1 << 30,
		MaxExchangeBytes: 1 << 30,
	}
	require.NoError(t, validateResponsesWSOptions(&options))
	require.Equal(t, responsesWSMaxHandshakeTimeout, options.HandshakeTimeout)
	require.Equal(t, responsesWSMaxIOTimeout, options.IOTimeout)
	require.Equal(t, int64(responsesWSMaxFrameBytes), options.MaxFrameBytes)
	require.Equal(t, int64(responsesWSMaxExchangeBytes), options.MaxExchangeBytes)
}

type responsesWSTestWire struct {
	writeErr error
	written  []byte
	closed   bool
	read     [][]byte
}

func (w *responsesWSTestWire) WriteMessage(_ int, data []byte) error {
	w.written = append(w.written, data...)
	return w.writeErr
}

func (w *responsesWSTestWire) ReadMessage() (int, []byte, error) {
	if len(w.read) == 0 {
		return 0, nil, io.EOF
	}
	message := w.read[0]
	w.read = w.read[1:]
	return websocket.TextMessage, message, nil
}
func (*responsesWSTestWire) SetWriteDeadline(time.Time) error { return nil }
func (*responsesWSTestWire) SetReadDeadline(time.Time) error  { return nil }
func (*responsesWSTestWire) SetReadLimit(int64)               {}
func (w *responsesWSTestWire) Close() error {
	w.closed = true
	return nil
}

func newResponsesWSTestConn(wire responsesWSWire, frameLimit, exchangeLimit int64) *ResponsesWSConn {
	return &ResponsesWSConn{
		wire:             wire,
		ioTimeout:        time.Second,
		maxFrameBytes:    frameLimit,
		maxExchangeBytes: exchangeLimit,
		state:            ResponsesWSSendNotSent,
	}
}

type responsesWSTestProxy struct {
	ctx          context.Context
	listener     net.Listener
	mu           sync.Mutex
	routes       map[string]string
	authority    []string
	recordedAuth []string
}

func newResponsesWSTestProxy(t *testing.T, routes map[string]string) *responsesWSTestProxy {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	proxy := &responsesWSTestProxy{ctx: t.Context(), listener: listener, routes: routes}
	t.Cleanup(func() { _ = listener.Close() })
	go proxy.serve()
	return proxy
}

func (p *responsesWSTestProxy) addr() string { return p.listener.Addr().String() }

func (p *responsesWSTestProxy) authorities() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.authority...)
}

func (p *responsesWSTestProxy) authValues() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.recordedAuth...)
}

func (p *responsesWSTestProxy) serve() {
	for {
		client, err := p.listener.Accept()
		if err != nil {
			return
		}
		go p.handle(client)
	}
}

func (p *responsesWSTestProxy) handle(client net.Conn) {
	defer client.Close()
	reader := bufio.NewReader(client)
	request, err := http.ReadRequest(reader)
	if err != nil {
		return
	}
	if request.Method != http.MethodConnect {
		_, _ = io.WriteString(client, "HTTP/1.1 405 Method Not Allowed\r\n\r\n")
		return
	}
	p.mu.Lock()
	p.authority = append(p.authority, request.Host)
	p.recordedAuth = append(p.recordedAuth, request.Header.Get("Proxy-Authorization"))
	target := p.routes[request.Host]
	p.mu.Unlock()
	if target == "" {
		_, _ = io.WriteString(client, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
		return
	}
	upstream, err := (&net.Dialer{Timeout: time.Second}).DialContext(p.ctx, "tcp", target)
	if err != nil {
		_, _ = io.WriteString(client, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
		return
	}
	defer upstream.Close()
	if _, err := io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	go func() {
		_, _ = io.Copy(upstream, reader)
		_ = upstream.Close()
	}()
	_, _ = io.Copy(client, upstream)
}

// TestResponsesWSAdmitDeniesDialThenPermitsIndependentAttempt verifies the
// pre-dial consent gate: a denial is returned as-is before any dial, and an
// independent later attempt with a permitting gate reaches the endpoint.
func TestResponsesWSAdmitDeniesDialThenPermitsIndependentAttempt(t *testing.T) {
	var permit atomic.Bool
	var admissions, handshakes, frames atomic.Int32
	server := responsesWSTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		handshakes.Add(1)
		conn := responsesWSUpgrade(t, w, r)
		if conn == nil {
			return
		}
		defer conn.Close()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
			frames.Add(1)
			if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed"}`)); err != nil {
				return
			}
		}
	})
	options := responsesWSTestOptions(server.URL)
	options.Admit = func(context.Context) error {
		admissions.Add(1)
		if !permit.Load() {
			return errResponsesWSAdmissionDeniedTest
		}
		return nil
	}

	_, err := DialResponsesWebSocket(t.Context(), options)
	require.ErrorIs(t, err, errResponsesWSAdmissionDeniedTest)
	require.Same(t, err, errResponsesWSAdmissionDeniedTest, "denial must be returned raw, never wrapped")
	require.EqualValues(t, 1, admissions.Load())
	require.Zero(t, handshakes.Load(), "denied attempt must not dial")
	require.Zero(t, frames.Load(), "denied attempt must not write a frame")

	permit.Store(true)
	conn, err := DialResponsesWebSocket(t.Context(), options)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, conn.BeginExchange())
	require.NoError(t, conn.SendRaw(t.Context(), []byte(`{"type":"response.create"}`)))
	_, err = conn.ReceiveRaw(t.Context())
	require.NoError(t, err)
	require.NoError(t, conn.MarkCompleted())
	require.EqualValues(t, 3, admissions.Load()) // denied dial, allowed dial, allowed frame write
	require.EqualValues(t, 1, handshakes.Load())
	require.EqualValues(t, 1, frames.Load())
}

// responsesWSAdmitMarkerKey tags the SendRaw operation context so the gate can
// prove it runs with the current exchange's context, not the dialing one.
type responsesWSAdmitMarkerKey struct{}

// TestResponsesWSManagerReuseRunsCurrentLeaseAdmitAndRetiresOnDenial verifies
// that a pooled connection's established writes run the current lease's Admit
// callback (not the dialing one) with the current operation context, that a
// revoked consent denies the write without the frame reaching the wire, that
// the original denial is returned raw, and that the connection is retired.
func TestResponsesWSManagerReuseRunsCurrentLeaseAdmitAndRetiresOnDenial(t *testing.T) {
	m, options, handshakes, requests := responsesWSManagerFixture(t, 1)
	var permit atomic.Bool
	permit.Store(true)
	gateEvents := make(chan string, 16)
	newGate := func(tag string) func(context.Context) error {
		return func(ctx context.Context) error {
			marker, _ := ctx.Value(responsesWSAdmitMarkerKey{}).(string)
			gateEvents <- tag + ":" + marker
			if !permit.Load() {
				return errResponsesWSAdmissionDeniedTest
			}
			return nil
		}
	}
	options.Admit = newGate("dial")

	first, err := m.Acquire(t.Context(), options, 0)
	require.NoError(t, err)
	pooled := first.Conn()
	require.NoError(t, pooled.BeginExchange())
	require.NoError(t, pooled.SendRaw(t.Context(), []byte(`{"type":"response.create"}`)))
	_, err = pooled.ReceiveRaw(t.Context())
	require.NoError(t, err)
	require.NoError(t, pooled.MarkCompleted())
	first.Release()
	require.True(t, pooled.Reusable(), "completed exchange must be pooled for reuse")
	require.EqualValues(t, 1, handshakes.Load())
	require.EqualValues(t, 1, requests.Load())

	// A distinct closure for the reused lease: if the write still ran the
	// dialing callback, the "reuse:second-send" event below could not appear.
	reused := options
	reused.Admit = newGate("reuse")
	second, err := m.Acquire(t.Context(), reused, 0)
	require.NoError(t, err)
	require.Same(t, pooled, second.Conn())

	permit.Store(false)
	require.NoError(t, second.Conn().BeginExchange())
	sendCtx := context.WithValue(t.Context(), responsesWSAdmitMarkerKey{}, "second-send")
	err = second.Conn().SendRaw(sendCtx, []byte(`{"type":"response.create"}`))
	require.Same(t, err, errResponsesWSAdmissionDeniedTest, "denial must be returned raw from SendRaw, never wrapped")
	require.EqualValues(t, 1, requests.Load(), "denied write must not reach the wire")
	require.False(t, second.Conn().Reusable(), "denied connection must be retired")
	second.Release()

	// A later attempt with consent restored dials a fresh connection.
	permit.Store(true)
	third, err := m.Acquire(t.Context(), reused, 0)
	require.NoError(t, err)
	require.NotSame(t, pooled, third.Conn())
	require.NoError(t, third.Conn().BeginExchange())
	require.NoError(t, third.Conn().SendRaw(t.Context(), []byte(`{"type":"response.create"}`)))
	_, err = third.Conn().ReceiveRaw(t.Context())
	require.NoError(t, err)
	require.NoError(t, third.Conn().MarkCompleted())
	third.Release()
	require.EqualValues(t, 2, handshakes.Load())
	require.EqualValues(t, 2, requests.Load())

	close(gateEvents)
	var events []string
	for event := range gateEvents {
		events = append(events, event)
	}
	require.Equal(t, []string{
		"dial:",             // dial admission of the first attempt
		"dial:",             // first established write, dialing lease callback
		"reuse:second-send", // second write: current lease callback, current operation context
		"reuse:",            // dial admission of the fresh attempt
		"reuse:",            // established write on the fresh connection
	}, events)
}

// TestResponsesWSReceiveControlWritesDeniedByConsent verifies that Gorilla
// control responses emitted inside ReadMessage (pong for a server ping, the
// close echo for a server close) run the consent gate: after revocation the
// control write is denied, no control frame is echoed to the server, the same
// denial is returned raw from ReceiveRaw (even if Gorilla swallows the denied
// pong error and returns a buffered text message), and the connection is
// retired.
func TestResponsesWSReceiveControlWritesDeniedByConsent(t *testing.T) {
	cases := []struct {
		name    string
		control int
		payload []byte
	}{
		{name: "ping", control: websocket.PingMessage, payload: []byte("consent-ping")},
		{name: "close", control: websocket.CloseMessage, payload: websocket.FormatCloseMessage(websocket.CloseNormalClosure, "consent-close")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			echo := make(chan int, 4)
			handlerExited := make(chan struct{})
			server := responsesWSTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				defer close(handlerExited)
				conn := responsesWSUpgrade(t, w, r)
				if conn == nil {
					return
				}
				defer conn.Close()
				// Record the control frames the client actually echoes back; the
				// custom close handler returning nil also stops Gorilla's own
				// automatic close echo, so only a real client close can appear.
				conn.SetPongHandler(func(string) error {
					echo <- websocket.PongMessage
					return nil
				})
				conn.SetCloseHandler(func(int, string) error {
					echo <- websocket.CloseMessage
					return nil
				})
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
				if err := conn.WriteControl(tc.control, tc.payload, time.Now().Add(time.Second)); err != nil {
					return
				}
				if tc.control == websocket.PingMessage {
					// A valid text after the ping: even when Gorilla swallows the
					// denied pong write and returns this buffered message instead,
					// the client must still report the denial, not the message.
					if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed"}`)); err != nil {
						return
					}
				}
				for {
					if _, _, err := conn.ReadMessage(); err != nil {
						return
					}
				}
			})
			var permit atomic.Bool
			permit.Store(true)
			options := responsesWSTestOptions(server.URL)
			options.IOTimeout = 2 * time.Second
			options.Admit = func(context.Context) error {
				if !permit.Load() {
					return errResponsesWSAdmissionDeniedTest
				}
				return nil
			}
			conn, err := DialResponsesWebSocket(t.Context(), options)
			require.NoError(t, err)
			t.Cleanup(func() { _ = conn.Close() })
			require.NoError(t, conn.BeginExchange())
			require.NoError(t, conn.SendRaw(t.Context(), []byte(`{"type":"response.create"}`)))
			permit.Store(false)
			_, err = conn.ReceiveRaw(t.Context())
			require.Same(t, err, errResponsesWSAdmissionDeniedTest, "same denial must be returned raw from ReceiveRaw")
			require.False(t, conn.Reusable(), "denied control write must retire the connection")
			// The handler exits once the denied write tears down the wire; after
			// that, no further client frame could arrive, so the barrier makes
			// the no-echo assertion deterministic.
			select {
			case <-handlerExited:
			case <-time.After(2 * time.Second):
				t.Fatal("server handler did not observe the denied teardown")
			}
			// The denial must have stopped the pong (ping case) or the close
			// echo (close case) from ever being written.
			select {
			case messageType := <-echo:
				t.Fatalf("consent-denied connection wrote a control frame (type %d)", messageType)
			default:
			}
		})
	}
}
