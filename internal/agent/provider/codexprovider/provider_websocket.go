package codexprovider

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/provider/cliprovider"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/transportnote"
	"github.com/PHPCraftdream/rush/internal/config/domains/oauth"
	"github.com/PHPCraftdream/rush/internal/config/providers/discover"
	session "github.com/PHPCraftdream/rush/internal/session/service"
)

type WebSocketTransport string

const (
	WebSocketTransportAuto WebSocketTransport = "auto"
	WebSocketTransportHTTP WebSocketTransport = "http"
)

// WebSocketPolicy contains opaque ownership identity, not config dependencies.
type WebSocketPolicy struct {
	Transport       WebSocketTransport
	NetworkIdentity string
	Revision        uint64
}

type WebSocketExchangeError interface {
	error
	RetrySafe() bool
	NoReplay() bool
}

type WebSocketConnection interface {
	BeginExchange() error
	SendRaw(context.Context, []byte) error
	ReceiveRaw(context.Context) ([]byte, error)
	MarkCompleted() error
	Abort(error) error
	Close() error
}

type WebSocketLease interface {
	Conn() WebSocketConnection
	Release()
}

type WebSocketManager interface {
	Closed() bool
	InvalidateConversation(string)
	Acquire(context.Context, WebSocketRequest) (WebSocketLease, error)
	UnauthorizedHandshake(error) bool
}

type WebSocketRequest struct {
	Endpoint, AuthToken                     string
	Headers                                 http.Header
	AccountID, AuthRevision, ConversationID string
	Policy                                  WebSocketPolicy
	StillCurrent                            func() bool
	// CredentialCurrent reports credential-only currency; a busy lease whose
	// credential rotated survives sweeps and retires at Release.
	CredentialCurrent func() bool
	// Admit carries the consent gate bound to the snapshot that produced
	// Policy. The transport runs it at dial and at every established write;
	// a denial surfaces as the gate's original typed error. Nil allows.
	Admit func(context.Context) error
}

type websocketObjectAcceptanceKey struct{}

type websocketObjectAcceptance struct {
	mu       sync.Mutex
	resolveF func(bool)
	resolved bool
}

func (a *websocketObjectAcceptance) hold(resolve func(bool)) {
	a.mu.Lock()
	if a.resolved {
		a.mu.Unlock()
		resolve(false)
		return
	}
	previous := a.resolveF
	a.resolveF = resolve
	a.mu.Unlock()
	if previous != nil {
		previous(false)
	}
}

func (a *websocketObjectAcceptance) resolve(accepted bool) {
	a.mu.Lock()
	if a.resolved {
		a.mu.Unlock()
		return
	}
	a.resolved = true
	resolve := a.resolveF
	a.resolveF = nil
	a.mu.Unlock()
	if resolve != nil {
		resolve(accepted)
	}
}

// Config's OAuth tests consume this provider, so transport dependencies are injected.
type WebSocketOptions struct {
	Manager     WebSocketManager
	Current     func() (WebSocketPolicy, error)
	EncodeFrame func([]byte) ([]byte, error)
	HTTPClient  func() (*http.Client, error)
	// CurrentWithAdmission returns the policy AND its consent gate
	// atomically from one snapshot read, so the gate is bound to the exact
	// snapshot that produced the policy and can never be restamped from a
	// second read between the two. Optional: when nil (existing callback
	// test constructors), only Current is used and no gate is enforced
	// here. The gate does its own epoch+grants revalidation per call; it
	// must only run outside the manager mutex (StillCurrent stays
	// memory-only).
	CurrentWithAdmission func() (WebSocketPolicy, func(context.Context) error, error)
	// Endpoint is intentionally private: production always uses the Codex origin.
	endpoint string
}

// webSocketEarlyCloseWindow bounds how soon after the send a provider close
// still counts as a dead connection found at send time.
const webSocketEarlyCloseWindow = 2 * time.Second

func closedBeforeAnyFrame(err error) bool {
	var early interface {
		ClosedBeforeAnyFrame(time.Duration) bool
	}
	return errors.As(err, &early) && early.ClosedBeforeAnyFrame(webSocketEarlyCloseWindow)
}

// streamWebSocket reports whether the WebSocket path handled the call. A server
// rejection of a chained frame's unknown parent, seen before any output, is
// retried once: the rejected connection is retired, so the next exchange opens
// a fresh connection whose first frame is necessarily a full one.
func (m *languageModel) streamWebSocket(ctx context.Context, payload []byte, userAgent string, yield func(fantasy.StreamPart) bool, obs *transportObservation) bool {
	handled, retryFull, usedAdmit := m.streamWebSocketOnce(ctx, payload, userAgent, yield, obs, true, nil)
	if !retryFull {
		return handled
	}
	obs.recovered++
	handled, _, _ = m.streamWebSocketOnce(ctx, payload, userAgent, yield, obs, false, usedAdmit)
	return handled
}

func (m *languageModel) streamWebSocketOnce(ctx context.Context, payload []byte, userAgent string, yield func(fantasy.StreamPart) bool, obs *transportObservation, allowRecovery bool, priorAdmit func(context.Context) error) (handled, retryFull bool, usedAdmit func(context.Context) error) {
	options := m.provider.websocket
	if options == nil || ctx.Value(cliprovider.TitleGenerationContextKey) == true {
		return false, false, nil
	}
	if options.Manager.Closed() {
		yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeError, Error: errors.New("openai-codex websocket owner closed")})
		return true, false, nil
	}
	conversation, _ := ctx.Value(cliprovider.SessionIDContextKey).(string)
	// A chain recovery re-admits the carried gate BEFORE recapturing, so a
	// reload between attempts can never restamp the gate from a newer
	// snapshot ahead of the check.
	if err := revalidateUsedAdmission(ctx, priorAdmit); err != nil {
		yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeError, Error: err})
		return true, false, nil
	}
	policy, usedAdmit, err := m.currentPolicyWithAdmission(options)
	if err != nil {
		options.Manager.InvalidateConversation(conversation)
		yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeError, Error: err})
		return true, false, nil
	}
	if policy.Transport == WebSocketTransportHTTP {
		options.Manager.InvalidateConversation(conversation)
		obs.useHTTP(fallbackPolicyHTTP)
		return false, false, nil
	}
	if conversation == "" {
		obs.useHTTP(fallbackNoConversation)
		return false, false, nil
	}
	frame, err := options.EncodeFrame(payload)
	if err != nil {
		obs.useHTTP(fallbackFrameEncode)
		return false, false, nil
	}
	used, ok := m.provider.source.Current()
	if !ok || strings.TrimSpace(used.AccessToken) == "" {
		options.Manager.InvalidateConversation(conversation)
		yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeError, Error: errors.New("openai-codex OAuth credentials unavailable")})
		return true, false, nil
	}
	acceptance, _ := ctx.Value(websocketObjectAcceptanceKey{}).(*websocketObjectAcceptance)
	lease := WebSocketLease(nil)
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			if policy, usedAdmit, err = m.currentPolicyWithAdmission(options); err != nil {
				options.Manager.InvalidateConversation(conversation)
				yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeError, Error: err})
				return true, false, nil
			}
			if policy.Transport == WebSocketTransportHTTP {
				obs.useHTTP(fallbackPolicyHTTP)
				return false, false, nil
			}
		}
		request := m.webSocketConnectionOptions(options, policy, used, conversation, userAgent)
		request.Admit = usedAdmit
		lease, err = options.Manager.Acquire(ctx, request)
		if err == nil {
			break
		}
		// Typed admission denial: terminal. It comes before the 401 refresh
		// and before any HTTP fallback, and the gate's original error is
		// surfaced unchanged. Any existing idle connection of the
		// conversation is retired so it cannot be reused under a denied
		// policy.
		if isAdmissionDenied(err) {
			options.Manager.InvalidateConversation(conversation)
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeError, Error: err})
			return true, false, nil
		}
		// Revalidate the used gate once before either fallback or the 401
		// refresh: Acquire can fail before its internal dial (busy
		// conversation, capacity, unsupported endpoint), so the dial-time
		// gate never ran, and the refresh itself must not proceed under a
		// denied policy.
		if admitErr := revalidateUsedAdmission(ctx, usedAdmit); admitErr != nil {
			options.Manager.InvalidateConversation(conversation)
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeError, Error: admitErr})
			return true, false, nil
		}
		if !options.Manager.UnauthorizedHandshake(err) {
			obs.useHTTP(fallbackAcquire)
			slog.Debug("responses transport: websocket unavailable, using http", "provider", Name, "reason", fallbackAcquire, "error", err.Error())
			return false, false, nil
		}
		if attempt != 0 {
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeError, Error: errors.New("openai-codex websocket authentication rejected")})
			return true, false, nil
		}
		// A refresh failure preserves its typed admission error; any other
		// failure keeps the historical generic authentication rejection.
		if refreshErr := m.provider.source.Refresh(ctx, used); refreshErr != nil {
			if isAdmissionDenied(refreshErr) {
				yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeError, Error: refreshErr})
				return true, false, nil
			}
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeError, Error: errors.New("openai-codex websocket authentication rejected")})
			return true, false, nil
		}
		// The refresh can take time: recheck the OLD gate before
		// recapturing a newer snapshot, so a denial observed while it ran is
		// terminal and never restamped ahead of the check.
		if admitErr := revalidateUsedAdmission(ctx, usedAdmit); admitErr != nil {
			options.Manager.InvalidateConversation(conversation)
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeError, Error: admitErr})
			return true, false, nil
		}
		current, exists := m.provider.source.Current()
		if !exists || strings.TrimSpace(current.AccessToken) == "" || reflect.DeepEqual(current, used) {
			options.Manager.InvalidateConversation(conversation)
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeError, Error: errors.New("openai-codex websocket credentials unavailable after refresh")})
			return true, false, nil
		}
		used = current
	}
	if lease == nil {
		obs.useHTTP(fallbackAcquire)
		return false, false, nil
	}
	held := false
	defer func() {
		if !held {
			lease.Release()
		}
	}()
	conn := lease.Conn()
	// Independent used-policy revalidation after acquisition, before the
	// freshness check and its mismatch fallback: a denial observed now is
	// terminal — close the connection (the deferred release covers the
	// lease) and surface the gate's typed error.
	if err = revalidateUsedAdmission(ctx, usedAdmit); err != nil {
		_ = conn.Close()
		yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeError, Error: err})
		return true, false, nil
	}
	current, exists := m.provider.source.Current()
	latestPolicy, policyErr := options.Current()
	if !exists || !reflect.DeepEqual(current, used) || policyErr != nil || !reflect.DeepEqual(policy, latestPolicy) {
		_ = conn.Close()
		obs.useHTTP(fallbackStaleCredentials)
		return false, false, nil
	}
	if err = conn.BeginExchange(); err != nil {
		_ = conn.Close()
		obs.useHTTP(fallbackBeginExchange)
		return false, false, nil
	}
	if err = conn.SendRaw(ctx, frame); err != nil {
		var send WebSocketExchangeError
		if errors.As(err, &send) && send.RetrySafe() {
			obs.useHTTP(fallbackSendNotSent)
			return false, false, nil
		}
		obs.useWebSocket(conn)
		yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeError, Error: err})
		return true, false, nil
	}
	obs.useWebSocket(conn)
	reportWebSocketConnectionAge(ctx, conn)
	state := newStreamState()
	state.observeDiagnostics(ctx)
	allAccepted, finishAccepted := true, false
	acceptPart := func(part fantasy.StreamPart) bool {
		accepted := yield(part)
		if !accepted {
			allAccepted = false
		}
		if part.Type == fantasy.StreamPartTypeFinish && accepted {
			finishAccepted = true
		}
		return accepted
	}
	for {
		raw, receiveErr := conn.ReceiveRaw(ctx)
		if receiveErr != nil {
			// A typed admission denial outranks the context failure and any
			// replay/recovery classification: it is surfaced as the gate's
			// original error, terminal, no recovery.
			if isAdmissionDenied(receiveErr) {
				_ = conn.Close()
				acceptPart(fantasy.StreamPart{Type: fantasy.StreamPartTypeError, Error: receiveErr})
				return true, false, nil
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				receiveErr = conn.Abort(ctxErr)
			} else if allowRecovery && !state.acceptedOutput && closedBeforeAnyFrame(receiveErr) {
				// The provider dropped the connection before any frame of this
				// exchange: nothing was generated or delivered, so resend once
				// on a fresh connection.
				slog.Warn("responses websocket closed by the provider before any frame, retrying once on a new connection", "provider", Name, "session_hash", session.HashID(conversation))
				_ = conn.Close()
				return false, true, usedAdmit
			}
			acceptPart(fantasy.StreamPart{Type: fantasy.StreamPartTypeError, Error: receiveErr})
			return true, false, nil
		}
		if err = state.consume(raw, acceptPart); err != nil {
			if errors.Is(err, errStreamStopped) {
				_ = conn.Abort(err)
				return true, false, nil
			}
			if allowRecovery && !state.acceptedOutput && webSocketChained(conn) && codexChainRejected(raw) && !PolicyRefusalEvent(raw) {
				// Nothing was generated or delivered: retire the connection
				// (clearing its chain state) and let the caller resend in full.
				slog.Debug("responses websocket chain rejected before output, retrying with a full frame", "provider", Name, "session_hash", session.HashID(conversation))
				_ = conn.Close()
				return false, true, usedAdmit
			}
			acceptPart(fantasy.StreamPart{Type: fantasy.StreamPartTypeError, Error: webSocketStreamFailure(conn, err, state.acceptedOutput)})
			return true, false, nil
		}
		if state.completed {
			// Incomplete responses cannot establish a reusable parent connection.
			var event struct {
				Type     string `json:"type"`
				Response struct {
					Status string `json:"status"`
				} `json:"response"`
			}
			_ = json.Unmarshal(raw, &event)
			if event.Type == "response.completed" && event.Response.Status != "completed" {
				acceptPart(fantasy.StreamPart{Type: fantasy.StreamPartTypeError, Error: conn.Abort(errors.New("invalid Codex terminal response"))})
				return true, false, nil
			}
			if event.Type == "response.incomplete" && event.Response.Status != "incomplete" {
				acceptPart(fantasy.StreamPart{Type: fantasy.StreamPartTypeError, Error: conn.Abort(errors.New("invalid Codex terminal response"))})
				return true, false, nil
			}
			if event.Type != "response.completed" && event.Type != "response.incomplete" {
				acceptPart(fantasy.StreamPart{Type: fantasy.StreamPartTypeError, Error: conn.Abort(errors.New("invalid Codex terminal response"))})
				return true, false, nil
			}
			state.finish(acceptPart)
			if event.Type == "response.incomplete" && event.Response.Status == "incomplete" {
				_ = conn.Close()
				return true, false, nil
			}
			if !allAccepted || !finishAccepted || ctx.Err() != nil {
				_ = conn.Close()
				return true, false, nil
			}
			if event.Type != "response.completed" || event.Response.Status != "completed" {
				_ = conn.Close()
				return true, false, nil
			}
			if acceptance != nil {
				acceptance.hold(func(accepted bool) {
					if accepted && ctx.Err() == nil {
						if err := conn.MarkCompleted(); err == nil {
							lease.Release()
							return
						}
					}
					_ = conn.Close()
					lease.Release()
				})
				held = true
			} else if err = conn.MarkCompleted(); err != nil {
				acceptPart(fantasy.StreamPart{Type: fantasy.StreamPartTypeError, Error: conn.Abort(err)})
			}
			return true, false, nil
		}
	}
}

func (m *languageModel) currentPolicyWithAdmission(options *WebSocketOptions) (WebSocketPolicy, func(context.Context) error, error) {
	if options.CurrentWithAdmission != nil {
		return options.CurrentWithAdmission()
	}
	policy, err := options.Current()
	return policy, nil, err
}

// revalidateUsedAdmission runs the gate captured with the used policy. The
// gate re-checks its captured consent artefact (epoch and grants) per call;
// nil allows.
func revalidateUsedAdmission(ctx context.Context, admit func(context.Context) error) error {
	if admit == nil {
		return nil
	}
	return admit(ctx)
}

// admissionTerminal classifies consent admission denials structurally: the
// concrete error type lives in modelkit, which codexprovider cannot import
// (dependency cycle).
type admissionTerminal interface{ AdmissionTerminal() bool }

// isAdmissionDenied reports a terminal consent admission denial. Denials on
// the wire surface as the gate's original typed error, so classification is
// a pure errors.As.
func isAdmissionDenied(err error) bool {
	var terminal admissionTerminal
	return errors.As(err, &terminal) && terminal.AdmissionTerminal()
}

func (m *languageModel) webSocketConnectionOptions(options *WebSocketOptions, policy WebSocketPolicy, token oauth.Token, conversation, userAgent string) WebSocketRequest {
	endpoint := options.endpoint
	if endpoint == "" {
		endpoint = "wss://chatgpt.com/backend-api/codex/responses"
	}
	if strings.TrimSpace(userAgent) == "" {
		userAgent = "rush"
	}
	revision := sha256.Sum256([]byte(token.AccessToken))
	headers := http.Header{}
	headers.Set("OpenAI-Beta", "responses_websockets=2026-02-06")
	headers.Set("originator", "omp")
	headers.Set("version", discover.CodexClientVersion())
	headers.Set("User-Agent", userAgent)
	headers.Set("x-codex-routing-hint", "model="+m.modelID)
	headers.Set("conversation_id", conversation)
	headers.Set("session_id", conversation)
	headers.Set("x-client-request-id", conversation)
	if token.AccountID != "" {
		headers.Set("chatgpt-account-id", token.AccountID)
	}
	account := token.AccountID
	if account == "" {
		account = hex.EncodeToString(revision[:])
	}
	return WebSocketRequest{
		Endpoint: endpoint, AuthToken: token.AccessToken, Headers: headers, Policy: policy,
		// Credential rotation is not a policy change: StillCurrent reports
		// transport and network-identity currency alone; CredentialCurrent
		// sweeps/retires the lease on rotation without failing the exchange.
		StillCurrent: func() bool {
			latest, err := options.Current()
			return err == nil && latest.Transport == policy.Transport && latest.NetworkIdentity == policy.NetworkIdentity
		},
		CredentialCurrent: func() bool {
			current, ok := m.provider.source.Current()
			return ok && reflect.DeepEqual(current, token)
		},
		AccountID: account, AuthRevision: hex.EncodeToString(revision[:]) + ":" + strconv.FormatUint(policy.Revision, 10), ConversationID: conversation,
	}
}

// Transport names and HTTP-fallback reasons reported by the transport record.
const (
	transportWebSocket = "websocket"
	transportHTTP      = "http"

	fallbackPolicyHTTP       = "policy_http"
	fallbackNoConversation   = "no_conversation"
	fallbackFrameEncode      = "frame_encode"
	fallbackAcquire          = "acquire_failed"
	fallbackStaleCredentials = "credentials_or_policy_changed"
	fallbackBeginExchange    = "exchange_state"
	fallbackSendNotSent      = "send_not_sent"
	fallbackChainRecovery    = "chain_recovery_unavailable"
)

// transportObservation collects one model call's transport facts so a
// WebSocket turn and an HTTP turn emit comparable debug records.
type transportObservation struct {
	started   time.Time
	model     string
	transport string
	fallback  string
	frame     []any
	recovered int
	outcome   string
	usage     fantasy.Usage
	hasUsage  bool
}

func newTransportObservation(model string) *transportObservation {
	return &transportObservation{started: time.Now(), model: model, transport: transportHTTP, outcome: "incomplete"}
}

// wrap records the terminal part of the stream without altering it.
func (o *transportObservation) wrap(yield func(fantasy.StreamPart) bool) func(fantasy.StreamPart) bool {
	return func(part fantasy.StreamPart) bool {
		switch part.Type {
		case fantasy.StreamPartTypeFinish:
			o.outcome, o.usage, o.hasUsage = "finished", part.Usage, true
		case fantasy.StreamPartTypeError:
			o.outcome = "error"
		}
		return yield(part)
	}
}

func (o *transportObservation) useHTTP(reason string) {
	if o == nil {
		return
	}
	o.transport, o.fallback, o.frame = transportHTTP, reason, nil
}

func (o *transportObservation) useWebSocket(conn WebSocketConnection) {
	if o == nil {
		return
	}
	o.transport, o.fallback = transportWebSocket, ""
	if source, ok := conn.(interface{ FrameAttrs() []any }); ok {
		o.frame = source.FrameAttrs()
	}
}

// streamDiagnostics carries the caller-installed stream diagnostics
// callbacks: a provider lifecycle event-kind recorder and a websocket
// connection-age recorder. Private context state; the provider takes no
// dependency on the agent root's stall machinery.
type streamDiagnostics struct {
	onEvent                  func(string)
	onWebSocketConnectionAge func(time.Duration)
}

type streamDiagnosticsKey struct{}

// WithStreamDiagnostics returns a context carrying stream diagnostics
// callbacks. onEvent receives provider lifecycle event kinds exactly as
// they are consumed ("provider_response_created",
// "provider_response_in_progress", "provider_response_queued");
// onWebSocketConnectionAge receives the websocket connection's reported
// age (FrameAttrs conn_age_ms) once per stream, or is never called when no
// websocket connection was used. Both callbacks are optional (nil).
func WithStreamDiagnostics(ctx context.Context, onEvent func(string), onWebSocketConnectionAge func(time.Duration)) context.Context {
	if onEvent == nil && onWebSocketConnectionAge == nil {
		return ctx
	}
	return context.WithValue(ctx, streamDiagnosticsKey{}, &streamDiagnostics{
		onEvent:                  onEvent,
		onWebSocketConnectionAge: onWebSocketConnectionAge,
	})
}

// streamDiagnosticsFromContext loads the diagnostics state, or nil.
func streamDiagnosticsFromContext(ctx context.Context) *streamDiagnostics {
	d, _ := ctx.Value(streamDiagnosticsKey{}).(*streamDiagnostics)
	return d
}

// reportWebSocketConnectionAge reports the connection's FrameAttrs
// conn_age_ms through the diagnostics callback once per stream. Reuses the
// existing optional FrameAttrs interface; no nettransport API is added.
func reportWebSocketConnectionAge(ctx context.Context, conn WebSocketConnection) {
	diag := streamDiagnosticsFromContext(ctx)
	if diag == nil || diag.onWebSocketConnectionAge == nil {
		return
	}
	source, ok := conn.(interface{ FrameAttrs() []any })
	if !ok {
		return
	}
	attrs := source.FrameAttrs()
	for i := 0; i+1 < len(attrs); i += 2 {
		if key, _ := attrs[i].(string); key != "conn_age_ms" {
			continue
		}
		switch ms := attrs[i+1].(type) {
		case int64:
			diag.onWebSocketConnectionAge(time.Duration(ms) * time.Millisecond)
		case int:
			diag.onWebSocketConnectionAge(time.Duration(ms) * time.Millisecond)
		case time.Duration:
			diag.onWebSocketConnectionAge(ms)
		}
		return
	}
}

// noteTransport leaves the promptcache side note for this request so the
// agent's INFO cache line can join the cache outcome with transport facts.
// It runs before any DEBUG suppression, deriving transport, fallback reason
// and the session hash from the same facts the DEBUG record uses.
func (o *transportObservation) noteTransport(sessionHash string) {
	if o == nil {
		return
	}
	note := transportnote.TransportObs{Transport: transportnote.TransportHTTP, At: time.Now()}
	if o.transport == transportWebSocket {
		note = transportnote.TransportObsFromFrameAttrs(o.frame, note.At)
	} else if o.fallback != "" {
		note.Transport, note.FallbackReason = transportnote.TransportHTTPFallback, o.fallback
	}
	transportnote.NoteTransport(sessionHash, note)
}

// log emits the record; usage counters are the provider-reported ones, so a
// zero cached_tokens is "reported zero" only when has_usage is true.
func (o *transportObservation) log(ctx context.Context) {
	if o == nil {
		return
	}
	conversation, _ := ctx.Value(cliprovider.SessionIDContextKey).(string)
	sessionHash := session.HashID(conversation)
	// Title-generation calls are cosmetic side calls: their websocket path is
	// already disabled (streamWebSocketOnce's TitleGenerationContextKey
	// guard), so this observation is always plain HTTP and would overwrite
	// the real turn's side note for the same session hash. Skip the note
	// only — the DEBUG record below is untouched, so title calls stay as
	// observable as normal turns.
	if ctx.Value(cliprovider.TitleGenerationContextKey) != true {
		o.noteTransport(sessionHash)
	}
	if !slog.Default().Enabled(ctx, slog.LevelDebug) {
		return
	}
	attrs := []any{
		"provider", Name, "model", o.model,
		"session_hash", sessionHash,
		"transport", o.transport,
		"http_fallback_reason", o.fallback,
		"chain_recoveries", o.recovered,
		"outcome", o.outcome,
		"has_usage", o.hasUsage,
		"input_tokens", o.usage.InputTokens,
		"cache_read_tokens", o.usage.CacheReadTokens,
		"elapsed_ms", time.Since(o.started).Milliseconds(),
	}
	slog.Debug("responses transport exchange", append(attrs, o.frame...)...)
}

// codexChainRejected reports a server rejection of an unknown
// previous_response_id that carries no output, so the request was not processed.
func codexChainRejected(data []byte) bool {
	var event map[string]json.RawMessage
	if json.Unmarshal(data, &event) != nil {
		return false
	}
	kind := rawString(event["type"])
	if (kind != "error" && kind != "response.failed") || codexEventHasOutput(event) {
		return false
	}
	var failure struct {
		Code     string       `json:"code"`
		Error    codexFailure `json:"error"`
		Response struct {
			Error codexFailure `json:"error"`
		} `json:"response"`
	}
	if json.Unmarshal(data, &failure) != nil {
		return false
	}
	const code = "previous_response_not_found"
	if kind == "response.failed" {
		return failure.Response.Error.Code == code
	}
	return failure.Error.Code == code || failure.Code == code
}

func webSocketChained(conn WebSocketConnection) bool {
	chained, ok := conn.(interface{ Chained() bool })
	return ok && chained.Chained()
}
