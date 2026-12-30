package responsesws

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"charm.land/fantasy"
	"charm.land/fantasy/providers/openai"
	"github.com/PHPCraftdream/rush/internal/agent/provider/cliprovider"
	"github.com/PHPCraftdream/rush/internal/agent/provider/codexprovider"
	"github.com/PHPCraftdream/rush/internal/agent/provider/nettransport"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/modelkit"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/transportnote"
	"github.com/PHPCraftdream/rush/internal/config"
	session "github.com/PHPCraftdream/rush/internal/session/service"
)

// The bridge retains fantasy v0.45.5's serializer, event parser and usage logic.
// No HTTP transport is modified; unsupported calls use the current HTTP client.
type PublicResponsesPolicy struct {
	Transport config.ResponsesTransport
	Network   config.NetworkConfig
	APIKey    string
	Headers   map[string]string
	Client    *http.Client
	Revision  uint64
	// Admit is the pinned use-time consent admission (resolved from the
	// exact snapshot that produced this policy). Nettransport runs it at
	// dial and at every established write; a denial is terminal for the
	// attempt: no HTTP fallback, no retry, and the denied transport closes
	// before its lease release evicts it from the pool.
	Admit func(context.Context) error
}

type publicResponsesClient struct {
	manager         *nettransport.ResponsesWSManager
	current         func(context.Context) (PublicResponsesPolicy, error)
	originalHeaders map[string]string
	valid           func(PublicResponsesPolicy) bool
	// Test-only endpoint; production eligibility is restricted to api.openai.com.
	endpoint string
}

type (
	publicResponsesAttemptKey struct{}
	publicResponsesAttempt    struct {
		sent      atomic.Bool
		mu        sync.Mutex
		body      *publicResponsesWSBody
		stop      func() bool
		resolved  bool
		stream    bool
		overrides map[string]bool
		// Consent denial latch: the first typed admission denial observed
		// anywhere in the attempt (dial gate, write gate, chain prefetch or
		// stream body). The public SDK may retry generic Do errors internally,
		// so the denial also cancels the attempt request context — a retried
		// Do fails its latch check (and its canceled context) instead of
		// dispatching the bridge again. cancel is immutable after setup and
		// invoked through the idempotent denialCancel flag, so resolve and a
		// concurrent denial never race on it.
		denyMu       sync.Mutex
		denied       error
		cancel       context.CancelFunc
		denialCancel atomic.Bool
	}
)

func newPublicResponsesAttempt(headers map[string]string, userAgent string, stream bool) *publicResponsesAttempt {
	a := &publicResponsesAttempt{stream: stream, overrides: make(map[string]bool)}
	for key := range headers {
		a.overrides[http.CanonicalHeaderKey(key)] = true
	}
	if userAgent != "" {
		a.overrides["User-Agent"] = true
	}
	return a
}

func (a *publicResponsesAttempt) own(ctx context.Context, body *publicResponsesWSBody) {
	a.mu.Lock()
	if a.resolved {
		a.mu.Unlock()
		_ = body.conn.Close()
		body.lease.Release()
		return
	}
	body.managed.Store(true)
	a.body = body
	a.mu.Unlock()
	stop := context.AfterFunc(ctx, func() { a.resolve(false) })
	a.mu.Lock()
	if a.resolved {
		a.mu.Unlock()
		stop()
		return
	}
	a.stop = stop
	a.mu.Unlock()
}

func (a *publicResponsesAttempt) resolve(accepted bool) {
	a.mu.Lock()
	if a.resolved {
		a.mu.Unlock()
		return
	}
	a.resolved = true
	body, stop := a.body, a.stop
	a.body, a.stop = nil, nil
	a.mu.Unlock()
	if stop != nil {
		stop()
	}
	if body != nil {
		if !accepted {
			_ = body.conn.Close()
		}
		body.resolve(accepted)
	}
	// Release the derived request context (no-op for HTTP-only attempts
	// without one). cancel fires the context AfterFunc asynchronously, so
	// resolve never re-enters under a.mu; cancelForDenial is idempotent.
	if a.cancel != nil {
		a.cancel()
	}
}

func (a *publicResponsesAttempt) close() { a.resolve(false) }

// latchDenial records the first typed consent denial of the attempt.
func (a *publicResponsesAttempt) latchDenial(err error) {
	if a == nil || err == nil {
		return
	}
	a.denyMu.Lock()
	if a.denied == nil {
		a.denied = err
	}
	a.denyMu.Unlock()
}

func (a *publicResponsesAttempt) latchedDenial() error {
	if a == nil {
		return nil
	}
	a.denyMu.Lock()
	defer a.denyMu.Unlock()
	return a.denied
}

// cancelForDenial cancels the attempt request context so the public SDK's
// internal retry of a generic Do error never re-dispatches the bridge.
// Idempotent; a.cancel is never reassigned after attemptContext setup.
func (a *publicResponsesAttempt) cancelForDenial() {
	if a == nil || a.cancel == nil || !a.denialCancel.CompareAndSwap(false, true) {
		return
	}
	a.cancel()
}

// publicResponsesProtocol identifies the public OpenAI WebSocket entries
// this bridge owns in the shared manager.
const publicResponsesProtocol = "public-openai-responses"

func NewPublicResponsesProvider(baseURL, apiKey string, headers map[string]string, manager *nettransport.ResponsesWSManager, endpoint string, current func(context.Context) (PublicResponsesPolicy, error), valid func(PublicResponsesPolicy) bool) (fantasy.Provider, error) {
	bridge := &publicResponsesClient{manager: manager, originalHeaders: headers, endpoint: endpoint, current: current, valid: valid}
	provider, err := newPublicResponsesSDKProvider(baseURL, apiKey, headers, bridge)
	if err != nil {
		return nil, err
	}
	return &publicResponsesProvider{Provider: provider}, nil
}

func newPublicResponsesSDKProvider(baseURL, apiKey string, headers map[string]string, client *publicResponsesClient) (fantasy.Provider, error) {
	opts := []openai.Option{openai.WithAPIKey(apiKey), openai.WithHeaders(headers), openai.WithUseResponsesAPI(), openai.WithHTTPClient(client)}
	if baseURL != "" {
		opts = append(opts, openai.WithBaseURL(baseURL))
	}
	return openai.New(opts...)
}

type publicResponsesProvider struct{ fantasy.Provider }

func (p *publicResponsesProvider) LanguageModel(ctx context.Context, id string) (fantasy.LanguageModel, error) {
	model, err := p.Provider.LanguageModel(ctx, id)
	if err != nil {
		return nil, err
	}
	return &publicResponsesModel{LanguageModel: model}, nil
}

type publicResponsesModel struct{ fantasy.LanguageModel }

// attemptContext derives a cancelable request context for the attempt: a
// consent denial cancels it, which both stops the public SDK's internal Do
// retry and lets canceled-context reads win over generic bridge errors.
func attemptContext(ctx context.Context, attempt *publicResponsesAttempt) context.Context {
	ctx, cancel := context.WithCancel(ctx)
	attempt.cancel = cancel
	return context.WithValue(ctx, publicResponsesAttemptKey{}, attempt)
}

func (m *publicResponsesModel) Generate(ctx context.Context, call fantasy.Call) (*fantasy.Response, error) {
	attempt := newPublicResponsesAttempt(call.Headers, call.UserAgent, false)
	// HTTP-only path: no derived request context, no cancel lifecycle.
	return m.LanguageModel.Generate(context.WithValue(ctx, publicResponsesAttemptKey{}, attempt), call)
}

func (m *publicResponsesModel) GenerateObject(ctx context.Context, call fantasy.ObjectCall) (*fantasy.ObjectResponse, error) {
	attempt := newPublicResponsesAttempt(call.Headers, call.UserAgent, false)
	return m.LanguageModel.GenerateObject(context.WithValue(ctx, publicResponsesAttemptKey{}, attempt), call)
}

func (m *publicResponsesModel) Stream(ctx context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
	attempt := newPublicResponsesAttempt(call.Headers, call.UserAgent, true)
	stream, err := m.LanguageModel.Stream(attemptContext(ctx, attempt), call)
	if err != nil {
		attempt.close()
		return nil, guardPublicResponsesError(attempt, err)
	}
	return func(yield func(fantasy.StreamPart) bool) {
		accepted := false
		defer func() { attempt.resolve(accepted && ctx.Err() == nil) }()
		finished := false
		for part := range stream {
			if finished {
				return
			}
			if part.Type == fantasy.StreamPartTypeError {
				part.Error = guardPublicResponsesError(attempt, part.Error)
			}
			if part.Type == fantasy.StreamPartTypeFinish {
				finished = true
			}
			if !yield(part) {
				return
			}
			if part.Type == fantasy.StreamPartTypeError {
				return
			}
		}
		// The SDK may terminate the iterator without yielding an error part
		// after the reader latched a consent denial; surface it once here —
		// an error part already yielded returned above, so no double-yield.
		if denial := attempt.latchedDenial(); denial != nil {
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeError, Error: denial})
			return
		}
		accepted = finished
	}, nil
}

func (m *publicResponsesModel) StreamObject(ctx context.Context, call fantasy.ObjectCall) (fantasy.ObjectStreamResponse, error) {
	attempt := newPublicResponsesAttempt(call.Headers, call.UserAgent, true)
	stream, err := m.LanguageModel.StreamObject(attemptContext(ctx, attempt), call)
	if err != nil {
		attempt.close()
		return nil, guardPublicResponsesError(attempt, err)
	}
	return func(yield func(fantasy.ObjectStreamPart) bool) {
		accepted := false
		defer func() { attempt.resolve(accepted && ctx.Err() == nil) }()
		finished := false
		for part := range stream {
			if finished {
				return
			}
			if part.Type == fantasy.ObjectStreamPartTypeError {
				part.Error = guardPublicResponsesError(attempt, part.Error)
			}
			if part.Type == fantasy.ObjectStreamPartTypeFinish {
				finished = true
			}
			if !yield(part) {
				return
			}
			if part.Type == fantasy.ObjectStreamPartTypeError {
				return
			}
		}
		// Same clean-EOF denial surfacing as the stream wrapper.
		if denial := attempt.latchedDenial(); denial != nil {
			yield(fantasy.ObjectStreamPart{Type: fantasy.ObjectStreamPartTypeError, Error: denial})
			return
		}
		accepted = finished
	}, nil
}

// publicResponsesRejection marks a server rejection: its replay verdict is set,
// and re-wrapping it would hide the server's text.
type publicResponsesRejection struct{ error }

func (e *publicResponsesRejection) Unwrap() error { return e.error }

// publicResponsesAdmissionDenied reports the typed consent denial: the
// terminal *modelkit.ProviderAdmissionError as returned raw by the dial
// gate and (unwrapped from fail) by SendRaw/ReceiveRaw write-gate denials.
func publicResponsesAdmissionDenied(err error) (*modelkit.ProviderAdmissionError, bool) {
	if err == nil {
		return nil, false
	}
	var denial *modelkit.ProviderAdmissionError
	if errors.As(err, &denial) {
		return denial, true
	}
	return nil, false
}

// denyAttempt latches the typed denial, cancels the attempt request context
// (stopping the public SDK's internal Do retry) and returns it as the
// terminal error. It never falls back.
func denyAttempt(attempt *publicResponsesAttempt, denial *modelkit.ProviderAdmissionError) error {
	attempt.latchDenial(denial)
	attempt.cancelForDenial()
	return denial
}

func guardPublicResponsesError(attempt *publicResponsesAttempt, err error) error {
	// A consent denial is terminal wherever it surfaced: latch the typed
	// denial (so a later SDK-converted error still classifies) and return
	// it unwrapped, before any replay/no-replay masking.
	if denial, ok := publicResponsesAdmissionDenied(err); ok {
		attempt.latchDenial(denial)
		return denial
	}
	if denial := attempt.latchedDenial(); denial != nil {
		return denial
	}
	var rejection *publicResponsesRejection
	if errors.As(err, &rejection) {
		return rejection
	}
	if err != nil && attempt.sent.Load() {
		return nettransport.ResponsesWSNoReplay(err)
	}
	return err
}

func (c *publicResponsesClient) Do(original *http.Request) (*http.Response, error) {
	conversation, _ := original.Context().Value(cliprovider.SessionIDContextKey).(string)
	// A previously latched consent denial is terminal: refuse any further
	// bridge dispatch for this attempt (the public SDK's internal retry of
	// the canceled request lands here).
	attempt, _ := original.Context().Value(publicResponsesAttemptKey{}).(*publicResponsesAttempt)
	if denial := attempt.latchedDenial(); denial != nil {
		attempt.cancelForDenial()
		return nil, denial
	}
	policy, err := c.current(original.Context())
	if err != nil {
		c.manager.InvalidateConversationProtocol(conversation, publicResponsesProtocol)
		return nil, err
	}
	request := original.Clone(original.Context())
	request.Header = c.requestHeaders(original.Header, policy, attempt)
	// wsEligible turns true only after full WS eligibility is verified and
	// the frame is ready, just before open(); fallbacks before that point
	// (policy_http, title, ineligible, frame_too_large) keep the existing
	// pure-HTTP behavior.
	wsEligible := false
	fallback := func(reason string) (*http.Response, error) {
		// A WS-eligible request revalidates the USED policy's consent gate
		// before any HTTP fallback (non-typed Acquire errors, post-acquire
		// mismatch): a more recent snapshot must not restamp this request's
		// gate, and a revoked verdict is terminal — no HTTP fallback.
		if wsEligible && policy.Admit != nil {
			if admitErr := policy.Admit(original.Context()); admitErr != nil {
				if denial, denied := publicResponsesAdmissionDenied(admitErr); denied {
					// Terminal denial: retire this provider's pooled connections
					// for the conversation (busy or idle) so none survives under
					// a denied policy, without touching other protocols.
					c.manager.InvalidateConversationProtocol(conversation, publicResponsesProtocol)
					return nil, denyAttempt(attempt, denial)
				}
			}
		}
		logPublicResponsesFallback(original.Context(), conversation, reason, attempt)
		if c.manager.Closed() {
			return nil, errors.New("responses websocket: owner closed")
		}
		if err := request.Context().Err(); err != nil {
			return nil, err
		}
		latest, err := c.current(request.Context())
		if err != nil {
			c.manager.InvalidateConversationProtocol(conversation, publicResponsesProtocol)
			return nil, err
		}
		request.Header = c.requestHeaders(original.Header, latest, attempt)
		if latest.Client == nil {
			return http.DefaultClient.Do(request)
		}
		return latest.Client.Do(request)
	}
	if policy.Transport == config.ResponsesTransportHTTP {
		c.manager.InvalidateConversationProtocol(conversation, publicResponsesProtocol)
		return fallback("policy_http")
	}
	if attempt == nil || !attempt.stream || conversation == "" || request.Context().Value(cliprovider.TitleGenerationContextKey) == true || request.Method != http.MethodPost || request.URL.Scheme != "https" || request.URL.Host != "api.openai.com" || request.URL.Path != "/v1/responses" || request.URL.RawQuery != "" {
		return fallback("ineligible_request")
	}
	if request.Body == nil {
		return fallback("ineligible_request")
	}
	payload, err := io.ReadAll(io.LimitReader(request.Body, (8<<20)+1))
	if err != nil {
		_ = request.Body.Close()
		return nil, err
	}
	if len(payload) > 8<<20 {
		// Preserve unread bytes for the unchanged HTTP path, without buffering them.
		request.Body = &publicResponsesJoinedBody{Reader: io.MultiReader(bytes.NewReader(payload), request.Body), closer: request.Body}
		return fallback("frame_too_large")
	}
	_ = request.Body.Close()
	request.Body = io.NopCloser(bytes.NewReader(payload))
	frame, err := nettransport.ResponsesWSFullFrame(payload)
	if err != nil {
		return fallback("frame_encode")
	}
	headers := request.Header.Clone()
	auth := headers.Get("Authorization")
	if auth == "" {
		return fallback("no_authorization")
	}
	headers.Del("Authorization")
	for _, key := range []string{"Content-Type", "Content-Length", "Accept", "Connection", "Upgrade"} {
		headers.Del(key)
	}
	endpoint := c.endpoint
	if endpoint == "" {
		endpoint = "wss://api.openai.com/v1/responses"
	}
	revision := sha256.Sum256([]byte(auth))
	owner := hex.EncodeToString(revision[:])
	// WS eligibility verified and frame ready: later fallbacks (acquire
	// failures, post-acquire mismatch) revalidate the pinned gate.
	wsEligible = true
	// open leases a connection and sends the frame. Chain recovery runs it a
	// second time, on a fresh connection, so its first frame is a full one.
	open := func() (*nettransport.ResponsesWSLease, *nettransport.ResponsesWSConn, string, error) {
		lease, err := c.manager.Acquire(request.Context(), nettransport.ResponsesWSOptions{
			Protocol: publicResponsesProtocol, Endpoint: endpoint, ReadPolicy: nettransport.ResponsesWSReadRequestContext,
			AuthHeaders: http.Header{"Authorization": []string{auth}}, Headers: headers, Network: policy.Network,
			StillCurrent: func() bool { return c.valid == nil || c.valid(policy) }, Admit: policy.Admit,
			Owner: nettransport.ResponsesWSOwner{AccountID: owner, AuthRevision: owner + ":" + strconv.FormatUint(policy.Revision, 10), ConversationID: conversation},
		}, nettransport.ResponsesWSPlannedMaxAge)
		if err != nil {
			if denial, denied := publicResponsesAdmissionDenied(err); denied {
				c.manager.InvalidateConversationProtocol(conversation, publicResponsesProtocol)
				return nil, nil, "", denyAttempt(attempt, denial)
			}
			slog.Debug("responses transport: websocket unavailable, using http", "provider", "openai", "reason", "acquire_failed", "error", err.Error())
			return nil, nil, "acquire_failed", nil
		}
		conn := lease.Conn()
		latest, policyErr := c.current(request.Context())
		if policyErr != nil || latest.Revision != policy.Revision || latest.APIKey != policy.APIKey || latest.Transport != policy.Transport || latest.Network != policy.Network || !maps.Equal(latest.Headers, policy.Headers) {
			_ = conn.Close()
			lease.Release()
			return nil, nil, "credentials_or_policy_changed", nil
		}
		if err = conn.BeginExchange(); err != nil {
			_ = conn.Close()
			lease.Release()
			return nil, nil, "exchange_state", nil
		}
		if err = conn.SendRaw(request.Context(), frame); err != nil {
			lease.Release()
			// A consent denial at the write gate is terminal: no fallback, no
			// retry — the low-level deny already closed the connection and the
			// release evicts it from the pool.
			if denial, denied := publicResponsesAdmissionDenied(err); denied {
				return nil, nil, "", denyAttempt(attempt, denial)
			}
			var send *nettransport.ResponsesWSError
			if errors.As(err, &send) && send.RetrySafe() {
				return nil, nil, "send_not_sent", nil
			}
			attempt.sent.Store(true)
			return nil, nil, "", err
		}
		attempt.sent.Store(true)
		return lease, conn, "", nil
	}
	lease, conn, reason, err := open()
	if err != nil {
		return nil, err
	}
	if reason != "" {
		return fallback(reason)
	}
	var first []byte
	hasFirst, recovered := false, false
	if conn.Chained() {
		// A chained frame's unknown parent is rejected before any generation.
		// Read the first event here so that rejection is recovered with a full
		// frame instead of reaching the SDK as a failed turn.
		first, err = conn.ReceiveRaw(request.Context())
		hasFirst = true
		if err != nil {
			lease.Release()
			if denial, denied := publicResponsesAdmissionDenied(err); denied {
				return nil, denyAttempt(attempt, denial)
			}
			if ctxErr := request.Context().Err(); ctxErr != nil {
				return nil, nettransport.ResponsesWSNoReplay(ctxErr)
			}
			return nil, err
		}
		if nettransport.ResponsesWSChainRejected(first) && !codexprovider.PolicyRefusalEvent(first) {
			slog.Debug("responses websocket chain rejected before output, retrying with a full frame", "provider", "openai", "session_hash", session.HashID(conversation))
			_ = conn.Close()
			lease.Release()
			attempt.sent.Store(false)
			first, hasFirst, recovered = nil, false, true
			if lease, conn, reason, err = open(); err != nil {
				return nil, err
			}
			if reason != "" {
				return fallback(reason)
			}
		}
	}
	logPublicResponsesExchange(conversation, conn, recovered)
	body := &publicResponsesWSBody{ctx: request.Context(), lease: lease, conn: conn, first: first, hasFirst: hasFirst}
	attempt.own(request.Context(), body)
	return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: body, Request: request}, nil
}

// logPublicResponsesFallback and logPublicResponsesExchange emit the same
// transport fields the Codex provider reports, so turns can be compared. Both
// also leave the promptcache transport side note before any DEBUG output or
// suppression, so the agent's INFO cache line can join these facts — but only
// for a TURN's own streaming exchange: title generation shares the session id
// (and may take an earlier fallback such as policy_http before the ineligible
// check), and its fallback must not replace a note the turn left or left
// behind for its later usage line.
func logPublicResponsesFallback(ctx context.Context, conversation, reason string, attempt *publicResponsesAttempt) {
	if attempt == nil || !attempt.stream || ctx.Value(cliprovider.TitleGenerationContextKey) == true {
		slog.Debug("responses transport exchange", "provider", "openai", "session_hash", session.HashID(conversation), "transport", "http", "http_fallback_reason", reason)
		return
	}
	transportnote.NoteTransport(session.HashID(conversation), transportnote.TransportObs{
		Transport: transportnote.TransportHTTPFallback, FallbackReason: reason, At: time.Now(),
	})
	slog.Debug("responses transport exchange", "provider", "openai", "session_hash", session.HashID(conversation), "transport", "http", "http_fallback_reason", reason)
}

func logPublicResponsesExchange(conversation string, conn *nettransport.ResponsesWSConn, recovered bool) {
	note := transportnote.TransportObsFromFrameAttrs(conn.FrameAttrs(), time.Now())
	transportnote.NoteTransport(session.HashID(conversation), note)
	if !slog.Default().Enabled(context.Background(), slog.LevelDebug) {
		return
	}
	recoveries := 0
	if recovered {
		recoveries = 1
	}
	attrs := []any{"provider", "openai", "session_hash", session.HashID(conversation), "transport", "websocket", "chain_recoveries", recoveries}
	slog.Debug("responses transport exchange", append(attrs, conn.FrameAttrs()...)...)
}

func (c *publicResponsesClient) requestHeaders(original http.Header, policy PublicResponsesPolicy, attempt *publicResponsesAttempt) http.Header {
	headers := original.Clone()
	protected := func(key string) bool { return attempt != nil && attempt.overrides[http.CanonicalHeaderKey(key)] }
	for key := range c.originalHeaders {
		if !protected(key) {
			headers.Del(key)
		}
	}
	if !protected("Authorization") {
		headers.Set("Authorization", "Bearer "+policy.APIKey)
	}
	for key, value := range policy.Headers {
		if protected(key) {
			continue
		}
		headers.Del(key)
		if value != "" {
			headers.Set(key, value)
		}
	}
	return headers
}

type publicResponsesJoinedBody struct {
	io.Reader
	closer io.Closer
}

func (b *publicResponsesJoinedBody) Close() error { return b.closer.Close() }

// Read performs one bounded frame read at a time: no producer goroutine and no
// unbounded queue. The SDK's consumer directly supplies backpressure.
type publicResponsesWSBody struct {
	ctx       context.Context
	lease     *nettransport.ResponsesWSLease
	conn      *nettransport.ResponsesWSConn
	mu        sync.Mutex
	buffer    []byte
	first     []byte // event already read by Do, consumed before the wire
	hasFirst  bool
	terminal  bool
	output    bool // an event past the lifecycle ones arrived
	completed bool
	resolved  bool
	managed   atomic.Bool
	closed    atomic.Bool
}

func (b *publicResponsesWSBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(p) == 0 {
		return 0, nil
	}
	if b.closed.Load() {
		if err := b.ctx.Err(); err != nil {
			return 0, nettransport.ResponsesWSNoReplay(err)
		}
		return 0, io.ErrClosedPipe
	}
	if len(b.buffer) == 0 {
		if b.terminal {
			return 0, io.EOF
		}
		raw := b.first
		hadFirst := b.hasFirst
		b.first, b.hasFirst = nil, false
		if !hadFirst {
			var err error
			raw, err = b.conn.ReceiveRaw(b.ctx)
			if err != nil {
				// A consent denial surfacing on the established wire (write
				// gate on pongs/control frames) is terminal: latch it before
				// any context-canceled masking. denyAttempt is async-safe.
				if denial, denied := publicResponsesAdmissionDenied(err); denied {
					attempt, _ := b.ctx.Value(publicResponsesAttemptKey{}).(*publicResponsesAttempt)
					return 0, denyAttempt(attempt, denial)
				}
				if ctxErr := b.ctx.Err(); ctxErr != nil {
					return 0, nettransport.ResponsesWSNoReplay(ctxErr)
				}
				return 0, err
			}
		}
		var event struct {
			Type     string `json:"type"`
			Response struct {
				Status string `json:"status"`
			} `json:"response"`
		}
		if json.Unmarshal(raw, &event) != nil || event.Type == "" || strings.ContainsAny(event.Type, "\r\n") {
			return 0, b.conn.Abort(errors.New("invalid Responses event"))
		}
		switch event.Type {
		case "response.created", "response.in_progress", "response.queued", "error", "response.failed":
		default:
			b.output = true
		}
		switch event.Type {
		case "error", "response.failed":
			if !b.output { // a refusal before any output is safe to send again
				if refusal := codexprovider.PublicResponsesRefusal(raw, "https://api.openai.com/v1/responses"); refusal != nil {
					_ = b.conn.Close()
					return 0, &publicResponsesRejection{refusal}
				}
			}
			terminal := b.conn.Abort(errors.New("responses server rejected exchange"))
			return 0, &publicResponsesRejection{codexprovider.PublicResponsesFailure(terminal, raw, "https://api.openai.com/v1/responses")}
		case "response.completed":
			if event.Response.Status != "completed" {
				return 0, b.conn.Abort(errors.New("invalid Responses completion"))
			}
			b.completed = true
			b.terminal = true
		case "response.incomplete":
			if event.Response.Status != "incomplete" {
				return 0, b.conn.Abort(errors.New("invalid Responses incomplete status"))
			}
			b.terminal = true
			_ = b.conn.Close()
		}
		b.buffer = append([]byte("event: "+event.Type+"\ndata: "), raw...)
		b.buffer = append(b.buffer, '\n', '\n')
	}
	n := copy(p, b.buffer)
	b.buffer = b.buffer[n:]
	return n, nil
}

func (b *publicResponsesWSBody) Close() error {
	b.closed.Store(true)
	if b.managed.Load() {
		return nil
	}
	// An unmanaged Close abandons the exchange. Close the wire before acquiring
	// the parser lock because Read may be blocked in ReceiveRaw.
	_ = b.conn.Close()
	b.mu.Lock()
	if b.resolved {
		b.mu.Unlock()
		return nil
	}
	b.resolved = true
	b.mu.Unlock()
	b.lease.Release()
	return nil
}

func (b *publicResponsesWSBody) resolve(accepted bool) {
	b.mu.Lock()
	if b.resolved {
		b.mu.Unlock()
		return
	}
	accepted = accepted && b.completed && b.terminal && len(b.buffer) == 0 && b.ctx.Err() == nil
	b.resolved = true
	b.mu.Unlock()
	b.finish(accepted)
}

func (b *publicResponsesWSBody) finish(accepted bool) {
	b.mu.Lock()
	completed := b.completed && b.terminal && len(b.buffer) == 0 && b.ctx.Err() == nil
	b.mu.Unlock()
	if accepted && completed {
		if err := b.conn.MarkCompleted(); err == nil {
			b.lease.Release()
			return
		}
	}
	_ = b.conn.Close()
	b.lease.Release()
}
