package nettransport

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/PHPCraftdream/rush/internal/config"
	session "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/gorilla/websocket"
)

const (
	responsesWSDefaultHandshakeTimeout = 20 * time.Second
	responsesWSMaxHandshakeTimeout     = 45 * time.Second
	responsesWSDefaultIOTimeout        = 30 * time.Second
	responsesWSMaxIOTimeout            = 60 * time.Second
	responsesWSDefaultFrameBytes       = 8 << 20
	responsesWSMaxFrameBytes           = 16 << 20
	responsesWSDefaultExchangeBytes    = 32 << 20
	responsesWSMaxExchangeBytes        = 64 << 20
)

type ResponsesWSSendState uint8

const (
	ResponsesWSSendNotSent ResponsesWSSendState = iota
	ResponsesWSSendPossiblySent
	ResponsesWSStreaming
	ResponsesWSCompleted
)

type ResponsesWSReadPolicy uint8

const (
	ResponsesWSReadBounded ResponsesWSReadPolicy = iota
	// ResponsesWSReadRequestContext delegates idle/hard-stop policy to the
	// caller's existing stream watchdog; owner shutdown still closes the wire.
	ResponsesWSReadRequestContext
)

type ResponsesWSOwner struct {
	AccountID      string
	AuthRevision   string
	ConversationID string
}

type ResponsesWSOptions struct {
	Protocol         string
	Endpoint         string
	AuthToken        string
	AuthHeaders      http.Header
	Headers          http.Header
	TLSClientConfig  *tls.Config
	Owner            ResponsesWSOwner
	Network          config.NetworkConfig
	HandshakeTimeout time.Duration
	IOTimeout        time.Duration
	ReadPolicy       ResponsesWSReadPolicy
	MaxFrameBytes    int64
	MaxExchangeBytes int64
	// StillCurrent is a non-blocking, memory-only ownership check.
	StillCurrent func() bool
	// CredentialCurrent is an optional credential-only check. When non-nil,
	// StillCurrent reports policy and network currency alone: a busy
	// connection survives sweeps on credential rotation, is retired at
	// Release, and is never reused. When nil, StillCurrent keeps its
	// combined credential-and-policy semantics.
	CredentialCurrent func() bool
	// Admit is an optional consent gate invoked with the caller's context
	// before the handshake dial; a denial is returned as-is. The same
	// callback gates every established on-wire write at the outbound
	// net.Conn with the current operation context.
	Admit func(context.Context) error
}

type ResponsesWSHandshakeError struct {
	Status int
}

func (e *ResponsesWSHandshakeError) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("responses websocket: handshake rejected with HTTP status %d", e.Status)
	}
	return "responses websocket: handshake failed"
}

type ResponsesWSError struct {
	state ResponsesWSSendState
	stage string
	cause error
	// peerClosed marks a close frame sent by the provider; sinceSent is the
	// time from the send to this failure (-1 when nothing was sent).
	peerClosed bool
	sinceSent  time.Duration
}

// ClosedBeforeAnyFrame reports a provider-initiated close that arrived within
// window of the send and before any frame of the exchange: a dead connection
// found at send time. The request produced nothing a caller could have seen,
// so replaying it once on a fresh connection has no client-visible effect.
func (e *ResponsesWSError) ClosedBeforeAnyFrame(window time.Duration) bool {
	return e.stage == "receive" && e.state == ResponsesWSSendPossiblySent && e.peerClosed && e.sinceSent >= 0 && e.sinceSent <= window
}

func (e *ResponsesWSError) Error() string {
	if errors.Is(e.cause, context.Canceled) {
		return fmt.Sprintf("responses websocket: %s canceled (%s)", e.stage, e.state)
	}
	if errors.Is(e.cause, context.DeadlineExceeded) {
		return fmt.Sprintf("responses websocket: %s deadline exceeded (%s)", e.stage, e.state)
	}
	return fmt.Sprintf("responses websocket: %s failed (%s); see Rush log for details", e.stage, e.state)
}

// ResponsesWSNoReplay hides provider/network retry classifications after send.
func ResponsesWSNoReplay(cause error) error {
	return &ResponsesWSError{state: ResponsesWSSendPossiblySent, stage: "response", cause: cause}
}

func (e *ResponsesWSError) State() ResponsesWSSendState { return e.state }
func (e *ResponsesWSError) RetrySafe() bool             { return e.state == ResponsesWSSendNotSent }
func (e *ResponsesWSError) NoReplay() bool              { return e.state != ResponsesWSSendNotSent }
func (e *ResponsesWSError) Is(target error) bool {
	return (target == context.Canceled && errors.Is(e.cause, context.Canceled)) ||
		(target == context.DeadlineExceeded && errors.Is(e.cause, context.DeadlineExceeded))
}

func (s ResponsesWSSendState) String() string {
	switch s {
	case ResponsesWSSendNotSent:
		return "not_sent"
	case ResponsesWSSendPossiblySent:
		return "possibly_sent"
	case ResponsesWSStreaming:
		return "streaming"
	case ResponsesWSCompleted:
		return "completed"
	default:
		return "unknown"
	}
}

type responsesWSWire interface {
	WriteMessage(int, []byte) error
	ReadMessage() (int, []byte, error)
	SetWriteDeadline(time.Time) error
	SetReadDeadline(time.Time) error
	SetReadLimit(int64)
	Close() error
}

type ResponsesWSConn struct {
	wire             responsesWSWire
	owner            ResponsesWSOwner
	endpoint         string
	protocol         string
	ioTimeout        time.Duration
	readPolicy       ResponsesWSReadPolicy
	maxFrameBytes    int64
	maxExchangeBytes int64
	stateMu          sync.Mutex
	deltaMu          sync.Mutex
	delta            responsesWSDeltaState
	deltaEnabled     bool
	opMu             sync.Mutex
	state            ResponsesWSSendState
	exchangeBytes    int64
	active           bool
	guarded          *responsesWSCancelConn
	hasCompleted     bool
	closed           bool
	closeOnce        sync.Once
	created          time.Time
	sentAt           time.Time
	completedAt      time.Time
	idleBeforeSendMS int64
	exchanges        int
	deltaExchanges   int
	fullBytesTotal   int64
	wireBytesTotal   int64
	frameInfo        ResponsesWSFrameInfo
}

func DialResponsesWebSocket(ctx context.Context, options ResponsesWSOptions) (*ResponsesWSConn, error) {
	if ctx == nil {
		return nil, errors.New("responses websocket: nil context")
	}
	if err := validateResponsesWSOptions(&options); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	endpoint, err := url.Parse(options.Endpoint)
	if err != nil || endpoint.Host == "" || endpoint.User != nil || endpoint.Fragment != "" || (endpoint.Scheme != "ws" && endpoint.Scheme != "wss") {
		return nil, errors.New("responses websocket: invalid endpoint")
	}

	var proxyDial dialFunc
	resolvedConfig, err := resolveConfig(options.Network)
	if err != nil {
		return nil, errors.New("responses websocket: invalid network policy")
	}
	if resolvedConfig.empty() {
		requestScheme := "http"
		if endpoint.Scheme == "wss" {
			requestScheme = "https"
		}
		request := &http.Request{URL: &url.URL{Scheme: requestScheme, Host: endpoint.Host}}
		proxyURL, proxyErr := http.ProxyFromEnvironment(request)
		if proxyErr != nil {
			return nil, errors.New("responses websocket: invalid environment proxy policy")
		}
		if proxyURL != nil {
			if proxyURL.Scheme != "http" && proxyURL.Scheme != "socks5" && proxyURL.Scheme != "socks5h" {
				return nil, errors.New("responses websocket: unsupported environment proxy policy")
			}
			proxyDial, err = proxyDialer(proxyURL)
			if err != nil {
				return nil, errors.New("responses websocket: invalid environment proxy policy")
			}
		}
	}
	if resolvedConfig.proxyURL != nil {
		proxyDial, err = proxyDialer(resolvedConfig.proxyURL)
		if err != nil {
			return nil, errors.New("responses websocket: invalid network policy")
		}
	}
	resolver, resolverTransports, err := buildResolver(resolvedConfig, proxyDial)
	if err != nil {
		return nil, errors.New("responses websocket: unable to build network policy")
	}
	defer func() {
		for _, transport := range resolverTransports {
			transport.CloseIdleConnections()
		}
	}()

	var dial dialFunc
	switch {
	case resolver != nil:
		dial = resolvedDialer(resolver, proxyDial)
	case proxyDial != nil:
		dial = proxyDial
	default:
		dial = func(ctx context.Context, network, address string) (net.Conn, error) {
			return (&net.Dialer{Timeout: transportDialTimeout}).DialContext(ctx, network, address)
		}
	}

	handshakeCtx, cancelHandshake := context.WithTimeout(ctx, options.HandshakeTimeout)
	defer cancelHandshake()
	var guarded *responsesWSCancelConn
	dialer := websocket.Dialer{
		HandshakeTimeout: options.HandshakeTimeout,
		Proxy:            nil,
		TLSClientConfig:  cloneResponsesWSTLS(options.TLSClientConfig),
		NetDialContext: func(dialCtx context.Context, network, address string) (net.Conn, error) {
			conn, dialErr := dial(dialCtx, network, address)
			if dialErr != nil {
				return nil, dialErr
			}
			guarded = newResponsesWSCancelConn(handshakeCtx, conn)
			guarded.setWriteGate(options.Admit)
			return guarded, nil
		},
	}
	header := options.Headers.Clone()
	if header == nil {
		header = make(http.Header)
	}
	for key, values := range options.AuthHeaders.Clone() {
		for _, value := range values {
			header.Add(key, value)
		}
	}
	if options.AuthToken != "" {
		header.Set("Authorization", "Bearer "+options.AuthToken)
	}
	if options.Admit != nil {
		if err := options.Admit(handshakeCtx); err != nil {
			return nil, err
		}
	}
	wire, response, dialErr := dialer.DialContext(handshakeCtx, endpoint.String(), header)
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}
	if dialErr != nil {
		if guarded != nil {
			_ = guarded.Close()
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if handshakeCtx.Err() != nil {
			return nil, context.DeadlineExceeded
		}
		if response != nil {
			return nil, &ResponsesWSHandshakeError{Status: response.StatusCode}
		}
		return nil, &ResponsesWSHandshakeError{}
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		_ = wire.Close()
		return nil, ctxErr
	}
	if guarded == nil || !guarded.keep() {
		_ = wire.Close()
		return nil, errors.New("responses websocket: connection canceled during handshake")
	}
	wire.SetReadLimit(options.MaxFrameBytes)
	return &ResponsesWSConn{
		wire:             wire,
		created:          time.Now(),
		owner:            options.Owner,
		endpoint:         options.Endpoint,
		protocol:         options.Protocol,
		ioTimeout:        options.IOTimeout,
		readPolicy:       options.ReadPolicy,
		maxFrameBytes:    options.MaxFrameBytes,
		maxExchangeBytes: options.MaxExchangeBytes,
		deltaEnabled:     responsesWSDeltaAllowed(options.Protocol, header),
		delta:            responsesWSDeltaState{requireStream: options.Protocol == "codex-responses"},
		guarded:          guarded,
	}, nil
}

func validateResponsesWSOptions(options *ResponsesWSOptions) error {
	if options.ReadPolicy > ResponsesWSReadRequestContext {
		return errors.New("responses websocket: invalid read policy")
	}
	if options.Protocol == "" || strings.ContainsAny(options.Protocol, "\r\n") || options.Endpoint == "" || options.Owner.AccountID == "" || options.Owner.AuthRevision == "" || options.Owner.ConversationID == "" {
		return errors.New("responses websocket: incomplete connection options")
	}
	if (options.AuthToken == "") == (len(options.AuthHeaders) == 0) {
		return errors.New("responses websocket: exactly one authentication method is required")
	}
	if options.AuthToken != "" && strings.ContainsAny(options.AuthToken, "\r\n") {
		return errors.New("responses websocket: invalid authentication headers")
	}
	if options.AuthHeaders.Get("Proxy-Authorization") != "" {
		return errors.New("responses websocket: invalid authentication headers")
	}
	if options.Headers.Get("Authorization") != "" || options.Headers.Get("Proxy-Authorization") != "" {
		return errors.New("responses websocket: authentication headers must use the auth fields")
	}
	if options.HandshakeTimeout < 0 || options.IOTimeout < 0 || options.MaxFrameBytes < 0 || options.MaxExchangeBytes < 0 {
		return errors.New("responses websocket: invalid connection bounds")
	}
	if options.HandshakeTimeout == 0 {
		options.HandshakeTimeout = responsesWSDefaultHandshakeTimeout
	}
	options.HandshakeTimeout = min(options.HandshakeTimeout, responsesWSMaxHandshakeTimeout)
	if options.IOTimeout == 0 {
		options.IOTimeout = responsesWSDefaultIOTimeout
	}
	options.IOTimeout = min(options.IOTimeout, responsesWSMaxIOTimeout)
	if options.MaxFrameBytes == 0 {
		options.MaxFrameBytes = responsesWSDefaultFrameBytes
	}
	if options.MaxFrameBytes > responsesWSMaxFrameBytes {
		options.MaxFrameBytes = responsesWSMaxFrameBytes
	}
	if options.MaxExchangeBytes == 0 {
		options.MaxExchangeBytes = responsesWSDefaultExchangeBytes
	}
	if options.MaxExchangeBytes > responsesWSMaxExchangeBytes {
		options.MaxExchangeBytes = responsesWSMaxExchangeBytes
	}
	if options.MaxExchangeBytes < options.MaxFrameBytes {
		options.MaxFrameBytes = options.MaxExchangeBytes
	}
	return nil
}

func cloneResponsesWSTLS(cfg *tls.Config) *tls.Config {
	if cfg == nil {
		return nil
	}
	return cfg.Clone()
}

func (c *ResponsesWSConn) Owner() ResponsesWSOwner { return c.owner }
func (c *ResponsesWSConn) Endpoint() string        { return c.endpoint }
func (c *ResponsesWSConn) Protocol() string        { return c.protocol }

func (c *ResponsesWSConn) State() ResponsesWSSendState {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	return c.state
}

func (c *ResponsesWSConn) Reusable() bool {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	return !c.closed && c.hasCompleted && c.state == ResponsesWSCompleted && !c.active
}

func (c *ResponsesWSConn) BeginExchange() error {
	c.opMu.Lock()
	defer c.opMu.Unlock()
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	if c.closed || c.active || (c.hasCompleted && c.state != ResponsesWSCompleted) || (!c.hasCompleted && c.state != ResponsesWSSendNotSent) {
		return errors.New("responses websocket: previous exchange is not complete")
	}
	c.state = ResponsesWSSendNotSent
	c.exchangeBytes = 0
	c.active = true
	c.exchanges++
	c.frameInfo = ResponsesWSFrameInfo{}
	return nil
}

func (c *ResponsesWSConn) SendRaw(ctx context.Context, frame []byte) error {
	c.opMu.Lock()
	defer c.opMu.Unlock()
	if ctx == nil {
		return c.fail("send", ResponsesWSSendNotSent, errors.New("invalid context"))
	}
	c.stateMu.Lock()
	state, closed, used := c.state, c.closed, c.exchangeBytes
	c.stateMu.Unlock()
	if closed || state != ResponsesWSSendNotSent || !c.isActive() {
		return c.fail("send", state, errors.New("invalid exchange state"))
	}
	if int64(len(frame)) > c.maxFrameBytes || used+int64(len(frame)) > c.maxExchangeBytes {
		return c.fail("send bounds", ResponsesWSSendNotSent, errors.New("frame exceeds bounds"))
	}
	if err := ctx.Err(); err != nil {
		return c.fail("send", ResponsesWSSendNotSent, err)
	}
	if err := c.wire.SetWriteDeadline(ioDeadline(ctx, c.ioTimeout)); err != nil {
		return c.fail("send", ResponsesWSSendNotSent, err)
	}
	c.deltaMu.Lock()
	wireFrame, _ := c.delta.prepare(frame, c.deltaEnabled)
	info := c.delta.last
	c.deltaMu.Unlock()
	stopClose := contextDeadlineFunc(ctx, func() { _ = c.Close() })
	defer stopClose()
	c.armWriteGate(ctx)
	defer c.disarmWriteGate()
	c.stateMu.Lock()
	if c.closed || c.state != ResponsesWSSendNotSent {
		state := c.state
		c.stateMu.Unlock()
		return c.fail("send", state, errors.New("invalid exchange state"))
	}
	c.state = ResponsesWSSendPossiblySent
	if info.Reason == ResponsesWSFullNoParent && c.exchanges <= 1 {
		info.Reason = ResponsesWSFullFirstExchange
	}
	c.frameInfo = info
	c.sentAt = time.Now()
	c.idleBeforeSendMS = -1
	if !c.completedAt.IsZero() {
		c.idleBeforeSendMS = c.sentAt.Sub(c.completedAt).Milliseconds()
	}
	c.fullBytesTotal += int64(info.FullBytes)
	c.wireBytesTotal += int64(info.WireBytes)
	if info.Mode == ResponsesWSFrameDelta {
		c.deltaExchanges++
	}
	if debugEnabled() {
		slog.Debug("responses websocket frame sent", c.diagAttrsLocked()...)
	}
	c.stateMu.Unlock()
	err := c.wire.WriteMessage(websocket.TextMessage, wireFrame)
	// A denial is returned raw even when Gorilla swallows the write error;
	// fail() deliberately has no Unwrap, so it must never carry the denial.
	if denial := c.writeDenial(); denial != nil {
		_ = c.Close()
		return denial
	}
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			err = ctxErr
		}
		return c.fail("send", ResponsesWSSendPossiblySent, err)
	}
	c.stateMu.Lock()
	c.exchangeBytes += int64(len(wireFrame))
	c.stateMu.Unlock()
	return nil
}

func (c *ResponsesWSConn) ReceiveRaw(ctx context.Context) ([]byte, error) {
	c.opMu.Lock()
	defer c.opMu.Unlock()
	if ctx == nil {
		return nil, c.fail("receive", c.State(), errors.New("invalid context"))
	}
	c.stateMu.Lock()
	state, closed := c.state, c.closed
	c.stateMu.Unlock()
	if closed || (state != ResponsesWSSendPossiblySent && state != ResponsesWSStreaming) || !c.isActive() {
		return nil, c.fail("receive", state, errors.New("invalid exchange state"))
	}
	if err := ctx.Err(); err != nil {
		return nil, c.fail("receive", state, err)
	}
	readDeadline := ioDeadline(ctx, c.ioTimeout)
	if c.readPolicy == ResponsesWSReadRequestContext {
		readDeadline, _ = ctx.Deadline()
	}
	if err := c.wire.SetReadDeadline(readDeadline); err != nil {
		return nil, c.fail("receive", state, err)
	}
	stopClose := contextDeadlineFunc(ctx, func() { _ = c.Close() })
	defer stopClose()
	c.armWriteGate(ctx)
	defer c.disarmWriteGate()
	messageType, raw, err := c.wire.ReadMessage()
	if denial := c.writeDenial(); denial != nil {
		_ = c.Close()
		return nil, denial
	}
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			err = ctxErr
		}
		return nil, c.fail("receive", c.State(), err)
	}
	if messageType != websocket.TextMessage && messageType != websocket.BinaryMessage {
		return nil, c.fail("receive", c.State(), errors.New("invalid message type"))
	}
	c.stateMu.Lock()
	c.state = ResponsesWSStreaming
	c.exchangeBytes += int64(len(raw))
	overBudget := c.exchangeBytes > c.maxExchangeBytes
	c.stateMu.Unlock()
	if int64(len(raw)) > c.maxFrameBytes || overBudget {
		return nil, c.fail("receive bounds", ResponsesWSStreaming, errors.New("frame exceeds bounds"))
	}
	c.deltaMu.Lock()
	c.delta.observe(raw)
	c.deltaMu.Unlock()
	return raw, nil
}

func (c *ResponsesWSConn) MarkCompleted() error {
	c.opMu.Lock()
	defer c.opMu.Unlock()
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	if c.closed || !c.active || (c.state != ResponsesWSSendPossiblySent && c.state != ResponsesWSStreaming) {
		return errors.New("responses websocket: exchange cannot be completed")
	}
	c.state = ResponsesWSCompleted
	c.active = false
	c.hasCompleted = true
	c.completedAt = time.Now()
	if debugEnabled() {
		slog.Debug("responses websocket exchange completed", append(c.diagAttrsLocked(), "exchange_ms", time.Since(c.sentAt).Milliseconds())...)
	}
	c.deltaMu.Lock()
	c.delta.commit()
	c.deltaMu.Unlock()
	return nil
}

// Abort retires a protocol-invalid exchange without exposing replayable causes.
func (c *ResponsesWSConn) Abort(cause error) error {
	return c.fail("protocol", c.State(), cause)
}

func (c *ResponsesWSConn) isActive() bool {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	return c.active
}

func (c *ResponsesWSConn) Close() error {
	var closeErr error
	c.closeOnce.Do(func() {
		c.stateMu.Lock()
		c.closed = true
		c.stateMu.Unlock()
		c.deltaMu.Lock()
		c.delta.clear()
		c.deltaMu.Unlock()
		closeErr = c.wire.Close()
	})
	return closeErr
}

func (c *ResponsesWSConn) fail(stage string, state ResponsesWSSendState, cause error) error {
	c.stateMu.Lock()
	if c.state > state {
		state = c.state
	}
	attrs := c.diagAttrsLocked()
	closedBefore := c.closed
	idleMS := c.idleBeforeSendMS
	sinceSent := time.Duration(-1)
	if !c.sentAt.IsZero() {
		sinceSent = time.Since(c.sentAt)
	}
	sinceSentMS := sinceSent.Milliseconds()
	if sinceSent < 0 {
		sinceSentMS = -1
	}
	c.stateMu.Unlock()
	c.deltaMu.Lock()
	c.delta.clear()
	c.deltaMu.Unlock()
	_ = c.Close()
	closeStatus := 0
	var closeError *websocket.CloseError
	if errors.As(cause, &closeError) {
		closeStatus = closeError.Code
	}
	attrs = append(attrs, "stage", stage, "send_state", state.String(), "close_status", closeStatus)
	if errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded) {
		slog.Debug("responses websocket exchange failed", attrs...)
	} else {
		// The returned error hides the cause by design; the log keeps it.
		slog.Warn("responses websocket exchange failed", append(attrs, "cause", diagCause(cause), "cause_type", fmt.Sprintf("%T", cause), "closed_locally", closedBefore, "since_sent_ms", sinceSentMS, "idle_before_send_ms", idleMS)...)
	}
	return &ResponsesWSError{state: state, stage: stage, cause: cause, peerClosed: closeError != nil && !closedBefore, sinceSent: sinceSent}
}

func ioDeadline(ctx context.Context, timeout time.Duration) time.Time {
	deadline := time.Now().Add(timeout)
	if callerDeadline, ok := ctx.Deadline(); ok && callerDeadline.Before(deadline) {
		return callerDeadline
	}
	return deadline
}

func contextDeadlineFunc(ctx context.Context, setDeadline func()) func() {
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(done)
		setDeadline()
	})
	return func() {
		if !stop() {
			<-done
		}
	}
}

type responsesWSCancelConn struct {
	net.Conn
	ctx       context.Context
	mu        sync.Mutex
	stop      chan struct{}
	stopOnce  sync.Once
	closeOnce sync.Once
	detached  bool
	aborted   bool
	gate      func(context.Context) error
	gateCtx   context.Context
	denied    error
}

func newResponsesWSCancelConn(ctx context.Context, conn net.Conn) *responsesWSCancelConn {
	guarded := &responsesWSCancelConn{Conn: conn, ctx: ctx, stop: make(chan struct{})}
	go func() {
		select {
		case <-ctx.Done():
			guarded.mu.Lock()
			if !guarded.detached {
				guarded.aborted = true
				guarded.mu.Unlock()
				guarded.closeUnderlying()
				return
			}
			guarded.mu.Unlock()
		case <-guarded.stop:
		}
	}()
	return guarded
}

func (c *responsesWSCancelConn) keep() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.aborted || c.ctx.Err() != nil {
		c.aborted = true
		return false
	}
	c.detached = true
	c.stopOnce.Do(func() { close(c.stop) })
	return true
}

func (c *responsesWSCancelConn) Close() error {
	c.mu.Lock()
	c.detached = true
	c.stopOnce.Do(func() { close(c.stop) })
	c.mu.Unlock()
	return c.closeUnderlying()
}

func (c *responsesWSCancelConn) closeUnderlying() error {
	var err error
	c.closeOnce.Do(func() { err = c.Conn.Close() })
	return err
}

// Frame modes reported by ResponsesWSFrameInfo.
const (
	ResponsesWSFrameFull  = "full"
	ResponsesWSFrameDelta = "delta"
)

// Reasons a frame stayed full. They describe the local decision only.
const (
	ResponsesWSFullDisabled        = "delta_disabled"
	ResponsesWSFullTooLarge        = "frame_too_large"
	ResponsesWSFullUnparseable     = "unparseable"
	ResponsesWSFullIneligible      = "ineligible_request"
	ResponsesWSFullFirstExchange   = "first_exchange"
	ResponsesWSFullNoParent        = "no_parent"
	ResponsesWSFullOptionsChanged  = "options_changed"
	ResponsesWSFullOverBudget      = "over_budget"
	ResponsesWSFullHistoryDiverged = "history_diverged"
	ResponsesWSFullNotSmaller      = "not_smaller"
)

// ResponsesWSFrameInfo records why one exchange used a full or delta frame.
// Sizes are bytes on the wire; InputItems/WireItems are -1 when the request
// was not parsed. DivergedAt is the index of the first history item that broke
// the chain, or -1.
type ResponsesWSFrameInfo struct {
	Mode       string
	Reason     string
	FullBytes  int
	WireBytes  int
	InputItems int
	WireItems  int
	DivergedAt int
}

func newResponsesWSFrameInfo(frameBytes int) ResponsesWSFrameInfo {
	return ResponsesWSFrameInfo{Mode: ResponsesWSFrameFull, FullBytes: frameBytes, WireBytes: frameBytes, InputItems: -1, WireItems: -1, DivergedAt: -1}
}

// ResponsesWSChainRejected reports whether raw is a server error event saying
// the previous_response_id of a chained frame is unknown. Such a rejection is
// issued before any generation, so a full frame may be sent on a fresh connection.
func ResponsesWSChainRejected(raw []byte) bool {
	var event struct {
		Type     string                `json:"type"`
		Code     string                `json:"code"`
		Error    struct{ Code string } `json:"error"`
		Response struct {
			Error struct{ Code string } `json:"error"`
		} `json:"response"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &event) != nil {
		return false
	}
	const code = "previous_response_not_found"
	switch event.Type {
	case "error":
		return event.Error.Code == code || event.Code == code
	case "response.failed":
		return event.Response.Error.Code == code
	}
	return false
}

// Chained reports whether the current or last frame sent was a delta.
func (c *ResponsesWSConn) Chained() bool {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	return c.frameInfo.Mode == ResponsesWSFrameDelta
}

// FrameInfo returns the frame decision of the current or last exchange.
func (c *ResponsesWSConn) FrameInfo() ResponsesWSFrameInfo {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	return c.frameInfo
}

// FrameAttrs returns structured log fields describing this connection's
// current exchange: the frame decision and cumulative per-connection counters.
func (c *ResponsesWSConn) FrameAttrs() []any {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	return c.frameAttrsLocked()
}

func (c *ResponsesWSConn) frameAttrsLocked() []any {
	info := c.frameInfo
	attrs := []any{
		"exchange_seq", c.exchanges,
		"conn_age_ms", time.Since(c.created).Milliseconds(),
		"frame_mode", info.Mode,
		"frame_reason", info.Reason,
		"frame_full_bytes", info.FullBytes,
		"frame_wire_bytes", info.WireBytes,
		"input_items", info.InputItems,
		"wire_items", info.WireItems,
		"diverged_at", info.DivergedAt,
		"conn_delta_exchanges", c.deltaExchanges,
		"conn_full_bytes_total", c.fullBytesTotal,
		"conn_wire_bytes_total", c.wireBytesTotal,
	}
	if info.Mode == ResponsesWSFrameDelta {
		attrs = append(attrs, "delta_items", info.WireItems)
	}
	return attrs
}

// diagAttrsLocked adds the connection identity to the frame fields. The
// session is reported as a hash only; callers hold stateMu.
func (c *ResponsesWSConn) diagAttrsLocked() []any {
	return append([]any{"protocol", c.protocol, "session_hash", session.HashID(c.owner.ConversationID)}, c.frameAttrsLocked()...)
}

// diagCause bounds the cause text kept in the log.
func diagCause(cause error) string {
	if cause == nil {
		return ""
	}
	text := cause.Error()
	if len(text) > 300 {
		text = text[:300]
	}
	return text
}

func debugEnabled() bool {
	return slog.Default().Enabled(context.Background(), slog.LevelDebug)
}
