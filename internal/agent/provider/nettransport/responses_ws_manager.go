package nettransport

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"
)

// ResponsesWSManager owns sequential connections; busy leases are never shared.
// Its owner-bound sweeper retires idle or revoked connections, never active
// exchanges solely because they reached the planned reuse age.
type ResponsesWSManager struct {
	mu          sync.Mutex
	ctx         context.Context
	cancel      context.CancelFunc
	closed      bool
	limit       int
	now         func() time.Time
	occupancy   int
	done        chan struct{}
	dialWG      sync.WaitGroup
	entries     map[[32]byte]*responsesWSEntry
	unsupported map[[32]byte]time.Time
}

type responsesWSEntry struct {
	conn         *ResponsesWSConn
	conversation string
	protocol     string
	busy         bool
	created      time.Time
	used         time.Time
	maxAge       time.Duration
	cancel       context.CancelFunc
	valid        func() bool
	cred         func() bool
	reuse        bool
}

type ResponsesWSLease struct {
	manager *ResponsesWSManager
	key     [32]byte
	entry   *responsesWSEntry
	once    sync.Once
}

const ResponsesWSPlannedMaxAge = 20 * time.Minute

// responsesWSIdleRetire bounds how long a finished connection may wait for
// the next exchange. An idle connection is not read, so the provider's
// keepalive pings go unanswered and it closes the socket (observed: close
// 1011 "keepalive ping timeout" read right after a send on a reused
// connection); a connection is retired before that can happen.
const responsesWSIdleRetire = 15 * time.Second

func NewResponsesWSManager(parent context.Context, limit int) *ResponsesWSManager {
	if limit <= 0 {
		limit = 16
	}
	limit = min(limit, 128)
	ctx, cancel := context.WithCancel(parent)
	m := &ResponsesWSManager{
		ctx: ctx, cancel: cancel, limit: limit, now: time.Now,
		entries: make(map[[32]byte]*responsesWSEntry), unsupported: make(map[[32]byte]time.Time), done: make(chan struct{}),
	}
	go m.maintain()
	return m
}

// Acquire reserves before dialing so concurrent handshakes count toward the bound.
// maxAge is a local reuse budget, not a claim about the server's lifetime.
func (m *ResponsesWSManager) Acquire(ctx context.Context, options ResponsesWSOptions, maxAge time.Duration) (*ResponsesWSLease, error) {
	if err := validateResponsesWSOptions(&options); err != nil {
		return nil, err
	}
	if ctx == nil {
		return nil, errors.New("responses websocket: nil context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if maxAge <= 0 || maxAge > ResponsesWSPlannedMaxAge {
		maxAge = ResponsesWSPlannedMaxAge
	}
	key, err := responsesWSConnectionKey(options)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	now := m.now()
	if m.closed || m.ctx.Err() != nil {
		m.mu.Unlock()
		return nil, errors.New("responses websocket: manager closed")
	}
	m.sweepLocked(now)
	if now.Before(m.unsupported[key]) {
		m.mu.Unlock()
		return nil, errors.New("responses websocket: endpoint capability unavailable")
	}
	if e := m.entries[key]; e != nil {
		if e.busy {
			m.mu.Unlock()
			return nil, errors.New("responses websocket: conversation connection busy")
		}
		e.busy = true
		m.mu.Unlock()
		// Reinstall the current lease's callback under conn.opMu, outside the
		// pool lock; the gate itself runs later at each outbound write.
		e.conn.setWriteGate(options.Admit)
		return &ResponsesWSLease{manager: m, key: key, entry: e}, nil
	}
	// A credential or network change retires the previous conversation connection.
	for k, e := range m.entries {
		if e.conversation == options.Owner.ConversationID && e.protocol == options.Protocol {
			if e.busy {
				m.mu.Unlock()
				return nil, errors.New("responses websocket: conversation connection busy")
			}
			m.removeLocked(k, e)
		}
	}
	if m.occupancy >= m.limit {
		var oldestKey [32]byte
		var oldest *responsesWSEntry
		for k, e := range m.entries {
			// A gated Acquire denies at its dial-time admission gate; evicting an
			// unrelated protocol's idle entry before that gate would make the
			// denial itself disrupt foreign pool reuse. Skip other-protocol
			// candidates when a gate is present: if no admissible candidate
			// remains, capacity is reported and the caller's fallback recheck
			// surfaces the denial. Ungated Acquires keep the global LRU.
			if !e.busy && (options.Admit == nil || e.protocol == options.Protocol) && (oldest == nil || e.used.Before(oldest.used)) {
				oldestKey, oldest = k, e
			}
		}
		if oldest == nil {
			m.mu.Unlock()
			return nil, errors.New("responses websocket: connection capacity reached")
		}
		m.removeLocked(oldestKey, oldest)
	}
	dialCtx, cancel := context.WithCancel(ctx)
	e := &responsesWSEntry{conversation: options.Owner.ConversationID, protocol: options.Protocol, busy: true, created: now, used: now, maxAge: maxAge, cancel: cancel, valid: options.StillCurrent, cred: options.CredentialCurrent, reuse: options.TLSClientConfig == nil}
	m.entries[key] = e
	m.occupancy++
	m.dialWG.Add(1)
	m.mu.Unlock()
	defer m.dialWG.Done()

	stop := context.AfterFunc(m.ctx, cancel)
	defer func() { stop(); cancel() }()
	conn, dialErr := DialResponsesWebSocket(dialCtx, options)
	m.mu.Lock()
	defer m.mu.Unlock()
	if dialErr != nil {
		m.occupancy--
		if m.entries[key] == e {
			delete(m.entries, key)
		}
		var handshake *ResponsesWSHandshakeError
		if errors.As(dialErr, &handshake) && (handshake.Status == http.StatusNotFound || handshake.Status == http.StatusMethodNotAllowed || handshake.Status == http.StatusUpgradeRequired) && !m.closed {
			if len(m.unsupported) >= m.limit {
				for k := range m.unsupported {
					delete(m.unsupported, k)
					break
				}
			}
			m.unsupported[key] = m.now().Add(5 * time.Minute)
		}
		return nil, dialErr
	}
	if m.closed || m.entries[key] != e || ctx.Err() != nil {
		m.occupancy--
		_ = conn.Close()
		if m.entries[key] == e {
			delete(m.entries, key)
		}
		return nil, errors.New("responses websocket: lease invalidated during handshake")
	}
	e.conn = conn
	return &ResponsesWSLease{manager: m, key: key, entry: e}, nil
}

func responsesWSConnectionKey(o ResponsesWSOptions) ([32]byte, error) {
	// Hash credentials and policy, never retain them in map keys or diagnostics.
	value := struct {
		Protocol, Endpoint, Token string
		Owner                     ResponsesWSOwner
		Auth, Headers             http.Header
		Network                   any
		TLS                       any
		Handshake, IO             time.Duration
		Frame, Exchange           int64
		ReadPolicy                ResponsesWSReadPolicy
	}{o.Protocol, o.Endpoint, o.AuthToken, o.Owner, o.AuthHeaders, o.Headers, o.Network, nil, o.HandshakeTimeout, o.IOTimeout, o.MaxFrameBytes, o.MaxExchangeBytes, o.ReadPolicy}
	// TLS configurations cannot be compared safely. Connections with custom TLS
	// are not pooled; the handshake still uses a clone of the supplied policy.
	if o.TLSClientConfig != nil {
		var nonce [32]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			return [32]byte{}, errors.New("responses websocket: unable to isolate TLS policy")
		}
		value.TLS = nonce
	}
	data, err := json.Marshal(value)
	if err != nil {
		return [32]byte{}, errors.New("responses websocket: invalid connection identity")
	}
	return sha256.Sum256(data), nil
}

func (l *ResponsesWSLease) Conn() *ResponsesWSConn { return l.entry.conn }

// Release retains only an accepted terminal exchange. All other paths retire it.
func (l *ResponsesWSLease) Release() {
	l.once.Do(func() {
		m := l.manager
		m.mu.Lock()
		defer m.mu.Unlock()
		e := l.entry
		if m.entries[l.key] != e {
			return
		}
		e.busy = false
		e.used = m.now()
		if m.closed || !e.reuse || e.conn == nil || !e.conn.Reusable() || e.used.Sub(e.created) >= e.maxAge || (e.cred != nil && !e.cred()) || (e.valid != nil && !e.valid()) {
			m.removeLocked(l.key, e)
		}
	})
}

func (m *ResponsesWSManager) Closed() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.closed || m.ctx.Err() != nil
}

func (m *ResponsesWSManager) InvalidateConversation(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for key, e := range m.entries {
		if e.conversation == id {
			m.removeLocked(key, e)
		}
	}
}

// InvalidateConversationProtocol retires only the entries of one protocol
// for a conversation, busy or idle. A terminal denial in one provider must
// not retire an unrelated connection another protocol holds for the same
// conversation.
func (m *ResponsesWSManager) InvalidateConversationProtocol(id, protocol string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for key, e := range m.entries {
		if e.conversation == id && e.protocol == protocol {
			m.removeLocked(key, e)
		}
	}
}

func (m *ResponsesWSManager) removeLocked(key [32]byte, e *responsesWSEntry) {
	delete(m.entries, key)
	if e.cancel != nil {
		e.cancel()
	}
	if e.conn != nil {
		if e.busy {
			// Closing a leased connection fails its in-flight exchange.
			slog.Warn("responses websocket retired during an active exchange", "protocol", e.protocol, "age_seconds", max(0, m.now().Sub(e.created).Seconds()), "send_state", e.conn.State().String())
		}
		slog.Debug("responses websocket retired", "protocol", e.protocol, "age_seconds", max(0, m.now().Sub(e.created).Seconds()), "planned_seconds", e.maxAge.Seconds(), "send_state", e.conn.State().String(), "learning_reason", "not_enabled")
		_ = e.conn.Close()
		m.occupancy--
	}
}

// setWriteGate installs the lease's consent callback on the guarded
// connection; conn.opMu serializes it with SendRaw/ReceiveRaw.
func (c *ResponsesWSConn) setWriteGate(gate func(context.Context) error) {
	c.opMu.Lock()
	defer c.opMu.Unlock()
	if c.guarded != nil {
		c.guarded.setWriteGate(gate)
	}
}

// armWriteGate binds the current operation context to the gate; only
// SendRaw/ReceiveRaw call it while holding conn.opMu.
func (c *ResponsesWSConn) armWriteGate(ctx context.Context) {
	if c.guarded != nil {
		c.guarded.armWriteGate(ctx)
	}
}

func (c *ResponsesWSConn) disarmWriteGate() {
	if c.guarded != nil {
		c.guarded.disarmWriteGate()
	}
}

// writeDenial peeks at a consent denial recorded during the current
// operation without clearing it, even when Gorilla replaced the underlying
// write error or reported success. Only disarmWriteGate clears the latch,
// so cleanup writes (for example a TLS close alert) keep failing denied.
func (c *ResponsesWSConn) writeDenial() error {
	if c.guarded == nil {
		return nil
	}
	return c.guarded.peekDenial()
}

func (c *responsesWSCancelConn) setWriteGate(gate func(context.Context) error) {
	c.mu.Lock()
	c.gate = gate
	c.gateCtx = nil
	c.mu.Unlock()
}

func (c *responsesWSCancelConn) armWriteGate(ctx context.Context) {
	c.mu.Lock()
	c.gateCtx = ctx
	c.mu.Unlock()
}

func (c *responsesWSCancelConn) disarmWriteGate() {
	c.mu.Lock()
	c.gateCtx = nil
	c.denied = nil
	c.mu.Unlock()
}

func (c *responsesWSCancelConn) peekDenial() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.denied
}

// Write guards every outbound byte after the handshake; Gorilla funnels all
// writes (message frames, pongs, close frames, protocol-error frames emitted
// inside ReadMessage) through this net.Conn. Under TLS each record write
// lands here separately, so the gate is per record, possibly finer than a
// frame. Once denied, every further write of the operation fails with the
// latched denial without re-running admission.
func (c *responsesWSCancelConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	gate, gateCtx, denied := c.gate, c.gateCtx, c.denied
	c.mu.Unlock()
	if denied != nil {
		return 0, denied
	}
	if gate != nil && gateCtx != nil {
		if err := gate(gateCtx); err != nil {
			c.mu.Lock()
			c.denied = err
			c.mu.Unlock()
			_ = c.closeUnderlying()
			return 0, err
		}
	}
	return c.Conn.Write(p)
}

func (m *ResponsesWSManager) maintain() {
	defer close(m.done)
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-m.ctx.Done():
			m.shutdown()
			return
		case <-ticker.C:
			m.mu.Lock()
			m.sweepLocked(m.now())
			m.mu.Unlock()
		}
	}
}

func (m *ResponsesWSManager) sweepLocked(now time.Time) {
	for key, expiry := range m.unsupported {
		if !now.Before(expiry) {
			delete(m.unsupported, key)
		}
	}
	for key, e := range m.entries {
		policyCurrent := e.valid == nil || e.valid()
		credentialCurrent := e.cred == nil || e.cred()
		if !policyCurrent || !credentialCurrent {
			// A credential rotation never fails an active exchange: the entry is
			// retired at Release and never reused. A policy or network change
			// still retires a busy connection here, with the active warning.
			if e.busy && policyCurrent {
				e.reuse = false // Latched: a credential that turns current again before Release must not revive it.
				continue
			}
			m.removeLocked(key, e)
			continue
		}
		if !e.busy && (now.Sub(e.used) >= responsesWSIdleRetire || now.Sub(e.created) >= e.maxAge || e.conn == nil || !e.conn.Reusable()) {
			m.removeLocked(key, e)
		}
	}
}

func (m *ResponsesWSManager) shutdown() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return
	}
	m.closed = true
	m.cancel()
	for key, e := range m.entries {
		m.removeLocked(key, e)
	}
	clear(m.unsupported)
}

func (m *ResponsesWSManager) Close() error {
	m.shutdown()
	<-m.done
	m.dialWG.Wait()
	return nil
}

// ResponsesWSFullFrame preserves the pinned provider's JSON values, without
// float64 conversion. Server-stored chaining and background work stay on HTTP.
func ResponsesWSFullFrame(payload []byte) ([]byte, error) {
	return responsesWSFullFrame(payload, false)
}

// Codex keeps stream:true, unlike public OpenAI's WebSocket protocol.
// openai/codex 37103d7f01e82162472c6fba7b4088d5a1303321:
// codex-rs/codex-api/src/common.rs ResponseCreateWsRequest.
func ResponsesWSCodexFullFrame(payload []byte) ([]byte, error) {
	return responsesWSFullFrame(payload, true)
}

func responsesWSFullFrame(payload []byte, codex bool) ([]byte, error) {
	if len(payload) > responsesWSDefaultFrameBytes {
		return nil, errors.New("responses websocket: request exceeds frame budget")
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(payload, &body); err != nil || body == nil {
		return nil, errors.New("responses websocket: invalid request object")
	}
	if !bytes.Equal(bytes.TrimSpace(body["stream"]), []byte("true")) {
		return nil, errors.New("responses websocket: streaming request required")
	}
	for _, key := range []string{"store", "background"} {
		value := bytes.TrimSpace(body[key])
		if len(value) != 0 && !bytes.Equal(value, []byte("false")) && !bytes.Equal(value, []byte("null")) {
			return nil, errors.New("responses websocket: unsupported request mode")
		}
	}
	if value := bytes.TrimSpace(body["previous_response_id"]); len(value) != 0 && !bytes.Equal(value, []byte("null")) && !bytes.Equal(value, []byte(`""`)) {
		return nil, errors.New("responses websocket: stored chaining unsupported")
	}
	if _, exists := body["type"]; exists {
		return nil, errors.New("responses websocket: request type already set")
	}
	if !codex {
		delete(body, "stream")
	}
	delete(body, "background")
	body["type"] = json.RawMessage(`"response.create"`)
	return json.Marshal(body)
}
