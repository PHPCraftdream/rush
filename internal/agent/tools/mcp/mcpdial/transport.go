package mcpdial

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/kit/fs/home"
	"github.com/PHPCraftdream/rush/internal/kit/sys/env"
	"github.com/PHPCraftdream/rush/internal/kit/sys/platform"
	"github.com/PHPCraftdream/rush/internal/kit/sys/proctrack"
	"github.com/PHPCraftdream/rush/internal/kit/sys/shell"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const stdioStderrLimit = 32 << 10

func Cleanup(transport mcp.Transport) func() {
	var roundTripper http.RoundTripper
	switch transport := transport.(type) {
	case *mcp.StreamableClientTransport:
		if transport.HTTPClient != nil {
			roundTripper = transport.HTTPClient.Transport
		}
	case *mcp.SSEClientTransport:
		if transport.HTTPClient != nil {
			roundTripper = transport.HTTPClient.Transport
		}
	}
	owned, ok := roundTripper.(interface{ CloseIdleConnections() })
	if !ok {
		return nil
	}
	return owned.CloseIdleConnections
}

// MaybeStdioErr adds the server's stderr to an EOF error (node not found under
// npx and the like). The command is never run a second time: it may have side
// effects.
func MaybeStdioErr(err error, transport mcp.Transport) error {
	// The SDK reports a server that exited as a closed connection and keeps
	// the EOF only in the text.
	if !errors.Is(err, io.EOF) && !errors.Is(err, mcp.ErrConnectionClosed) {
		return err
	}
	ct, ok := transport.(*mcp.CommandTransport)
	if !ok {
		return err
	}
	capture, ok := ct.Command.Stderr.(*stderrCapture)
	if !ok {
		return err
	}
	if out := capture.String(); out != "" {
		err = errors.Join(err, fmt.Errorf("stderr: %s", out))
	}
	return err
}

// TrackStdio makes a started stdio server's group die with a stopped CLI.
func TrackStdio(transport mcp.Transport) {
	if ct, ok := transport.(*mcp.CommandTransport); ok && ct.Command.Process != nil {
		// Never released: an empty group is pruned by a later start.
		_ = proctrack.TrackCommandGroup(ct.Command.Process.Pid)
	}
}

func CreateTransport(ctx context.Context, m config.MCPConfig, resolver config.VariableResolver) (mcp.Transport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// MCP launch gate: every value expansion of this definition's fields is
	// admitted per command substitution (launchGateResolver), every HTTP
	// request of an http/sse transport is admitted per attempt (the round
	// tripper below), and the stdio process start is admitted immediately
	// before client.Connect in the session layer. The gate is the config's
	// own AuthorizeLaunch — consulted fresh, never cached, never package
	// state. A nil launch admission makes every gate a no-op.
	var gate func(ctx context.Context) error
	if m.LaunchAdmission() != nil {
		gate = m.AuthorizeLaunch
		if resolver != nil {
			resolver = launchGateResolver{VariableResolver: resolver, gate: gate}
		}
	}
	switch m.Type {
	case config.MCPStdio:
		command, err := config.ResolveValueContext(ctx, resolver, m.Command)
		if err != nil {
			return nil, fmt.Errorf("invalid mcp command: %w", err)
		}
		if strings.TrimSpace(command) == "" {
			return nil, fmt.Errorf("mcp stdio config requires a non-empty 'command' field")
		}
		args, err := m.ResolvedArgsContext(ctx, resolver)
		if err != nil {
			return nil, err
		}
		envs, err := m.ResolvedEnvContext(ctx, resolver)
		if err != nil {
			return nil, err
		}
		cmd := platform.Command(ctx, home.Long(command), args...)
		// .env secrets reach a server only through its own "env" entries.
		inherited, withheld := env.WithoutDotenv(os.Environ())
		if len(withheld) > 0 {
			slog.Info("MCP stdio server does not inherit .env variables; list them in its \"env\" to pass them",
				"command", command, "names", withheld)
		}
		cmd.Env = append(inherited, envs...)
		cmd.Stderr = &stderrCapture{secrets: stdioSecrets(m, command, args, envs)}
		// Run the child in its own process group and kill the whole group when
		// the session context is cancelled. A stdio server often spawns its own
		// children (signal-mcp launches signal-cli); os/exec's default
		// cancellation kills only the direct child, orphaning the rest with
		// PPID 1 — production accumulated 15+ such zombies over two days.
		configureStdioProcess(cmd)
		return &mcp.CommandTransport{
			Command: cmd,
		}, nil
	case config.MCPHttp:
		url, err := m.ResolvedURLContext(ctx, resolver)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(url) == "" {
			return nil, fmt.Errorf("mcp http config requires a non-empty 'url' field")
		}
		headers, err := m.ResolvedHeadersContext(ctx, resolver)
		if err != nil {
			return nil, err
		}
		transport, err := cloneHTTPTransport()
		if err != nil {
			return nil, err
		}
		client := &http.Client{
			Transport: &headerRoundTripper{
				headers:   headers,
				ctx:       ctx,
				transport: transport,
				gate:      gate,
			},
			CheckRedirect: checkMCPRedirect,
		}
		return &mcp.StreamableClientTransport{
			Endpoint:   url,
			HTTPClient: client,
		}, nil
	case config.MCPSSE:
		url, err := m.ResolvedURLContext(ctx, resolver)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(url) == "" {
			return nil, fmt.Errorf("mcp sse config requires a non-empty 'url' field")
		}
		headers, err := m.ResolvedHeadersContext(ctx, resolver)
		if err != nil {
			return nil, err
		}
		transport, err := cloneHTTPTransport()
		if err != nil {
			return nil, err
		}
		client := &http.Client{
			Transport: &headerRoundTripper{
				headers:   headers,
				ctx:       ctx,
				transport: transport,
				gate:      gate,
			},
			CheckRedirect: checkMCPRedirect,
		}
		return &mcp.SSEClientTransport{
			Endpoint:   url,
			HTTPClient: client,
		}, nil
	default:
		return nil, fmt.Errorf("unsupported mcp type: %s", m.Type)
	}
}

func checkMCPRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	if len(via) == 0 {
		return nil
	}
	original := via[0].URL
	if !strings.EqualFold(req.URL.Scheme, original.Scheme) || !strings.EqualFold(req.URL.Hostname(), original.Hostname()) || effectivePort(req.URL) != effectivePort(original) {
		return fmt.Errorf("mcp: refusing cross-origin redirect from %s to %s", original.Redacted(), req.URL.Redacted())
	}
	return nil
}

func effectivePort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	switch u.Scheme {
	case "http":
		return "80"
	case "https":
		return "443"
	default:
		return ""
	}
}

type headerRoundTripper struct {
	headers   map[string]string
	ctx       context.Context
	transport *http.Transport
	// gate admits every actual HTTP request — the initial handshake and
	// every SSE reopen alike — fresh at use time. nil means ungated.
	gate func(ctx context.Context) error

	// Per-attempt denial state, owned by this transport: the MCP SDK can
	// flatten a per-request error into a generic connect failure, so the
	// concrete typed denial (ErrMCPLaunchDenied-wrapped) is kept here and
	// remains retrievable via LaunchDenial for exactly this attempt.
	denyMu       sync.Mutex
	launchDenial error
}

// LaunchDenial reports the last concrete launch-admission denial recorded
// by transport's HTTP round tripper, or nil. It is per-transport state: a
// fresh CreateTransport attempt starts clean and re-authorizes fresh.
func LaunchDenial(transport mcp.Transport) error {
	var rt *headerRoundTripper
	switch t := transport.(type) {
	case *mcp.StreamableClientTransport:
		if t.HTTPClient != nil {
			rt, _ = t.HTTPClient.Transport.(*headerRoundTripper)
		}
	case *mcp.SSEClientTransport:
		if t.HTTPClient != nil {
			rt, _ = t.HTTPClient.Transport.(*headerRoundTripper)
		}
	}
	if rt == nil {
		return nil
	}
	rt.denyMu.Lock()
	defer rt.denyMu.Unlock()
	return rt.launchDenial
}

// launchGateResolver carries the MCP launch admission into every value
// expansion: each $(...) inside command/args/env/url/headers runs through
// shell.ExpandValue with the gate bound to its context, admitted per
// substitution. Attempt-local state only — no package or sibling scope.
type launchGateResolver struct {
	config.VariableResolver
	gate func(ctx context.Context) error
}

func (r launchGateResolver) ResolveValueContext(ctx context.Context, value string) (string, error) {
	if shell.HasCommandSubstitution(value) {
		// The gate is consulted fresh here too — the production shell context
		// may not yet carry the gate, and a second fresh check is harmless.
		if err := r.gate(ctx); err != nil {
			return "", err
		}
	}
	return config.ResolveValueContext(shell.WithLaunchGate(ctx, r.gate), r.VariableResolver, value)
}

func cloneHTTPTransport() (*http.Transport, error) {
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		return base.Clone(), nil
	}
	dialer := &net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
	}, nil
}

func (rt *headerRoundTripper) CloseIdleConnections() {
	if rt.transport != nil {
		rt.transport.CloseIdleConnections()
	}
}

type ownerResponseBody struct {
	io.ReadCloser
	stop   func() bool
	cancel context.CancelFunc
	once   sync.Once
}

func (b *ownerResponseBody) release() {
	b.once.Do(func() {
		b.stop()
		b.cancel()
	})
}

func (b *ownerResponseBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil {
		b.release()
	}
	return n, err
}

func (b *ownerResponseBody) Close() error {
	b.release()
	return b.ReadCloser.Close()
}

func (rt *headerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if rt.transport == nil {
		return nil, errors.New("mcp http transport is not initialized")
	}
	if rt.gate != nil {
		if err := rt.gate(req.Context()); err != nil {
			rt.denyMu.Lock()
			rt.launchDenial = err
			rt.denyMu.Unlock()
			return nil, err
		}
	}
	for k, v := range rt.headers {
		req.Header.Set(k, v)
	}
	if rt.ctx != nil {
		var connMu sync.Mutex
		var requestConn net.Conn
		canceled := false
		ctx := httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
			GotConn: func(info httptrace.GotConnInfo) {
				connMu.Lock()
				defer connMu.Unlock()
				requestConn = info.Conn
				if canceled {
					_ = info.Conn.Close()
				}
			},
		})
		ctx, cancel := context.WithCancel(ctx)
		req = req.WithContext(ctx)
		legacyCancel := make(chan struct{})
		req.Cancel = legacyCancel
		var cancelOnce sync.Once
		cancelRequest := func() {
			cancelOnce.Do(func() {
				connMu.Lock()
				canceled = true
				if requestConn != nil {
					_ = requestConn.Close()
				}
				connMu.Unlock()
				close(legacyCancel)
				cancel()
				// The MCP SDK deliberately detaches its connection context from
				// Connect's context. CancelRequest is retained here as an explicit
				// transport fence for an HTTP request that is blocked before it has
				// produced a response body; context cancellation alone is not
				// sufficient for every Windows net/http transport path.
				rt.transport.CancelRequest(req)
			})
		}
		stop := context.AfterFunc(rt.ctx, cancelRequest)
		resp, err := rt.transport.RoundTrip(req)
		if err != nil {
			stop()
			cancelRequest()
			return nil, err
		}
		if resp.Body == nil {
			stop()
			cancelRequest()
			return resp, nil
		}
		resp.Body = &ownerResponseBody{
			ReadCloser: resp.Body,
			stop:       stop,
			cancel:     cancel,
		}
		return resp, nil
	}
	return rt.transport.RoundTrip(req)
}

func Timeout(m config.MCPConfig) time.Duration {
	return time.Duration(cmp.Or(m.Timeout, 15)) * time.Second
}

// stderrCapture keeps a bounded prefix of a stdio server's stderr. Write never
// fails: a failed write would break the pipe of a live server.
type stderrCapture struct {
	mu        sync.Mutex
	buf       []byte
	truncated bool
	secrets   []string
}

func (c *stderrCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	keep := min(len(p), stdioStderrLimit-len(c.buf))
	c.buf = append(c.buf, p[:keep]...)
	c.truncated = c.truncated || keep < len(p)
	return len(p), nil
}

// String returns the kept output with secrets masked and control bytes replaced.
func (c *stderrCapture) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	masked := maskSecrets(string(c.buf), c.secrets, c.truncated)
	out := make([]byte, len(masked))
	for i, b := range []byte(masked) {
		if b == '\t' || b == '\r' || b == '\n' || (b >= 0x20 && b != 0x7f) {
			out[i] = b
			continue
		}
		out[i] = '?'
	}
	if c.truncated {
		return string(out) + " [truncated]"
	}
	return string(out)
}
