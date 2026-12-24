package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/PHPCraftdream/rush/internal/serve/server/apiauth"
	wsproto "github.com/PHPCraftdream/rush/internal/serve/server/wire"
)

func TestServeWSMCPStateReceivePolicy(t *testing.T) {
	for _, tc := range []struct {
		name    string
		auth    *ClientAuth
		allowed bool
	}{
		{name: "ui", allowed: true},
		{name: "read", auth: NewClientAuth(apiauth.Principal{Scopes: []string{"read"}}, CommandPolicy{AllowAdmin: true})},
		{name: "admin listener disabled", auth: NewClientAuth(apiauth.Principal{Scopes: []string{"admin"}}, CommandPolicy{})},
		{name: "admin", auth: NewClientAuth(apiauth.Principal{Scopes: []string{"admin"}}, CommandPolicy{AllowAdmin: true}), allowed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &Client{auth: tc.auth}
			if got := client.mayReceive(wsproto.EventMCPState); got != tc.allowed {
				t.Fatalf("mayReceive(mcp_state) = %v, want %v", got, tc.allowed)
			}
			if !client.mayReceive(wsproto.EventSessionCreated) {
				t.Fatal("non-MCP event was filtered")
			}
		})
	}
}

func TestEnvelopeType(t *testing.T) {
	for _, tc := range []struct{ name, raw, want string }{
		{"broadcast shape", `{"type":"mcp_state","payload":{"a":1}}`, wsproto.EventMCPState},
		{"id first", `{"id":"1","type":"mcp_state"}`, wsproto.EventMCPState},
		{"type with escape uses the decoder", `{"type":"mcp_state"}`, wsproto.EventMCPState},
		{"payload containing the key", `{"payload":{"type":"mcp_state"},"type":"x"}`, "x"},
		{"not json", `nope`, ""},
		{"empty", ``, ""},
		{"no type", `{"payload":1}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := envelopeType([]byte(tc.raw)); got != tc.want {
				t.Fatalf("envelopeType(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

const configEnvelopeWithPaths = `{"id":"7","type":"config","payload":{"models":{},"providers":{},"cwd":"/home/me/project","contextPaths":["/home/me/AGENTS.md"],"skillsPaths":["/home/me/skills"],"theme":"dark","version":"1"}}`

func filterConfig(t *testing.T, auth *ClientAuth, raw string) map[string]json.RawMessage {
	t.Helper()
	out := auth.filter([]byte(raw), newLazyMeta([]byte(raw)))
	if out == nil {
		return nil
	}
	var envelope struct {
		ID      string                     `json:"id"`
		Type    string                     `json:"type"`
		Payload map[string]json.RawMessage `json:"payload"`
	}
	if err := json.Unmarshal(out, &envelope); err != nil {
		t.Fatalf("filtered envelope is not JSON: %v: %s", err, out)
	}
	if envelope.ID != "7" || envelope.Type != wsproto.EventConfig {
		t.Fatalf("envelope id/type changed: %+v", envelope)
	}
	return envelope.Payload
}

func TestConfigEventLocalPathsRequireConfigScope(t *testing.T) {
	for _, tc := range []struct {
		name      string
		scopes    []string
		wantPaths bool
	}{
		{"read", []string{"read"}, false},
		{"run", []string{"run"}, false},
		{"no scopes", nil, false},
		{"unknown scope", []string{"root"}, false},
		{"config", []string{"config"}, true},
		{"admin", []string{"admin"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := filterConfig(t, NewClientAuth(apiauth.Principal{Scopes: tc.scopes}, CommandPolicy{AllowAdmin: true}), configEnvelopeWithPaths)
			if payload == nil {
				t.Fatal("config event was dropped")
			}
			for _, key := range configLocalPathKeys {
				if _, present := payload[key]; present != tc.wantPaths {
					t.Errorf("scopes %v: %q present = %v, want %v", tc.scopes, key, present, tc.wantPaths)
				}
			}
			for _, key := range []string{"models", "providers", "theme", "version"} {
				if _, present := payload[key]; !present {
					t.Errorf("scopes %v: non-path field %q was removed", tc.scopes, key)
				}
			}
		})
	}
}

func TestConfigEventRedactionFailsClosedAndLeavesOtherEventsAlone(t *testing.T) {
	read := NewClientAuth(apiauth.Principal{Scopes: []string{"read"}}, CommandPolicy{})
	for _, bad := range []string{`{"type":"config","payload":"cwd"}`, `{"type":"config","payload":[1]}`} {
		if out := read.filter([]byte(bad), newLazyMeta([]byte(bad))); out != nil {
			t.Errorf("unparseable config payload leaked: %s", out)
		}
	}
	noPayload := `{"id":"7","type":"config"}`
	if out := read.filter([]byte(noPayload), newLazyMeta([]byte(noPayload))); !bytes.Equal(out, []byte(noPayload)) {
		t.Errorf("config envelope without payload changed: %s", out)
	}
	other := `{"type":"session_created","payload":{"cwd":"/home/me/keep"}}`
	if out := read.filter([]byte(other), newLazyMeta([]byte(other))); !bytes.Equal(out, []byte(other)) {
		t.Errorf("non-config event was modified: %s", out)
	}
}

// TestConfigWireReplyHidesLocalPathsFromReadToken drives the real wsproto.ConfigWire
// through Client.reply (the get_config path), so the redacted keys cannot
// drift from the struct's JSON names.
func TestConfigWireReplyHidesLocalPathsFromReadToken(t *testing.T) {
	wire := wsproto.ConfigWire{
		Models:       map[string]wsproto.ModelEntryWire{},
		Providers:    map[string]wsproto.ProviderWire{},
		ContextPaths: []string{"/home/me/AGENTS.md"},
		SkillsPaths:  []string{"/home/me/skills"},
		CWD:          "/home/me/project",
		Theme:        "dark",
	}
	for _, tc := range []struct {
		scopes    []string
		wantPaths bool
	}{{[]string{"read"}, false}, {[]string{"config"}, true}} {
		client := &Client{send: make(chan []byte, 1), auth: NewClientAuth(apiauth.Principal{Scopes: tc.scopes}, CommandPolicy{})}
		client.Reply("1", wsproto.EventConfig, wire, "")
		var body []byte
		select {
		case body = <-client.send:
		default:
			t.Fatalf("scopes %v: no reply queued", tc.scopes)
		}
		for _, leaked := range []string{"/home/me/project", "/home/me/AGENTS.md", "/home/me/skills"} {
			if got := bytes.Contains(body, []byte(leaked)); got != tc.wantPaths {
				t.Errorf("scopes %v: %q present = %v, want %v\n%s", tc.scopes, leaked, got, tc.wantPaths, body)
			}
		}
		if !bytes.Contains(body, []byte(`"theme":"dark"`)) {
			t.Errorf("scopes %v: theme missing: %s", tc.scopes, body)
		}
	}
}

func TestSkillsReplyHidesLocalPathsBelowConfigScope(t *testing.T) {
	snapshot := wsproto.SkillsSnapshot{
		Skills: []wsproto.SkillInfo{{Name: "review", Path: "/home/me/skills/review/SKILL.md"}},
		Paths:  []string{"/home/me/skills"},
	}
	for _, tc := range []struct {
		scopes    []string
		wantPaths bool
	}{{[]string{"read"}, false}, {[]string{"config"}, true}} {
		client := &Client{send: make(chan []byte, 1), auth: NewClientAuth(apiauth.Principal{Scopes: tc.scopes}, CommandPolicy{})}
		client.Reply("1", wsproto.EventSkills, snapshot, "")
		var body []byte
		select {
		case body = <-client.send:
		default:
			t.Fatalf("scopes %v: no reply queued", tc.scopes)
		}
		if got := bytes.Contains(body, []byte("/home/me/skills")); got != tc.wantPaths {
			t.Errorf("scopes %v: paths present = %v, want %v\n%s", tc.scopes, got, tc.wantPaths, body)
		}
		if !bytes.Contains(body, []byte(`"name":"review"`)) {
			t.Errorf("scopes %v: skill name missing: %s", tc.scopes, body)
		}
	}
}

// A policy listener whose Auth sets no principal must not hand out the
// unrestricted (built-in UI) connection.
func TestGateRefusesPolicyClientWithoutPrincipal(t *testing.T) {
	ctx := t.Context()
	h := NewHub()
	go h.Run(ctx)
	var workers sync.WaitGroup
	server := httptest.NewServer(NewGate(GateOptions{
		Hub: h, Ctx: ctx, Workers: &workers,
		CheckOrigin: func(*http.Request) bool { return true },
		OnIncoming:  func(context.Context, *Client, []byte) {},
	}))
	t.Cleanup(server.Close)

	conn, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	defer response.Body.Close()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, _, err = conn.ReadMessage()
	if !websocket.IsCloseError(err, websocket.ClosePolicyViolation) {
		t.Fatalf("read = %v, want a policy-violation close", err)
	}
}
