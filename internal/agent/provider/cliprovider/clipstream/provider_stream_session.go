package clipstream

import (
	"context"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"

	"charm.land/fantasy"
	"charm.land/fantasy/object"
	"github.com/PHPCraftdream/rush/internal/agent/provider/cliprovider/clipmcp"
	"github.com/PHPCraftdream/rush/internal/agent/provider/cliprovider/clipspec"
	"github.com/PHPCraftdream/rush/internal/agent/provider/cliprovider/cliptool"
	"github.com/PHPCraftdream/rush/internal/agent/safety/permission"
	"github.com/PHPCraftdream/rush/internal/config/providers/catalog"
	"github.com/PHPCraftdream/rush/internal/kit/sync/csync"
	session "github.com/PHPCraftdream/rush/internal/session/service"
)

// CLISessionEntry is a CLI session ID with the history that session holds (the
// last completed request and its answer): it resumes only a request that
// starts with exactly that. Exported because the facade's cliProvider owns the
// shared cliSessions map and passes it into NewModel (design §3.3 S3).
type CLISessionEntry struct {
	CLISessionID string
	Messages     int
	HistoryHash  uint64
	// CostUSD is the spend the session restores on resume.
	CostUSD float64
}

// CLISpec aliases the spec type from clipspec; the stream cluster touches it
// everywhere (design §3.4 S4).
type CLISpec = clipspec.CLISpec

// streamEvent is the Claude CLI stream-json envelope (moved from the facade
// alias to its clipspec home).
type streamEvent = clipspec.StreamEvent

// ── seam aliases copied verbatim from the facade (design §3.4 S4): the moved
// Stream code and its tests use the legacy unqualified names; every one is a
// never-reassigned type/value alias. ──
type (
	rushMCPServer = clipmcp.RushMCPServer
	mcpToolEvent  = clipmcp.MCPToolEvent
	ToolPolicy    = cliptool.ToolPolicy
	BridgeTool    = cliptool.BridgeTool
)

var (
	newRushMCPServer          = clipmcp.NewRushMCPServer
	sessionMCPName            = clipmcp.SessionMCPName
	registerQwenMCP           = clipmcp.RegisterQwenMCP
	deregisterQwenMCP         = clipmcp.DeregisterQwenMCP
	registerGeminiMCP         = clipmcp.RegisterGeminiMCP
	deregisterGeminiMCP       = clipmcp.DeregisterGeminiMCP
	rushMCPToolArgsWithPolicy = clipmcp.RushMCPToolArgsWithPolicy

	WithToolBridge          = cliptool.WithToolBridge
	ToolPolicyFrom          = cliptool.ToolPolicyFrom
	BuiltinBridgeTools      = cliptool.BuiltinBridgeTools
	applyRestrictedToolArgs = cliptool.ApplyRestrictedToolArgs
	policyBridgeTools       = cliptool.PolicyBridgeTools
	invocationToolBridge    = cliptool.InvocationToolBridge
	nativeAgentsBanned      = cliptool.NativeAgentsBanned

	SessionIDContextKey       = clipspec.SessionIDContextKey
	TitleGenerationContextKey = clipspec.TitleGenerationContextKey
	ReasoningEffortContextKey = clipspec.ReasoningEffortContextKey
	NonInteractiveContextKey  = clipspec.NonInteractiveContextKey
)

// ansiEscape matches ANSI/VT escape sequences injected by PTY drivers:
//   - CSI sequences: ESC [ <params> <letter>  (e.g. \x1b[2J, \x1b[?25h)
//   - OSC sequences: ESC ] <text> BEL         (e.g. \x1b]0;title\a)
//   - other two-char escapes: ESC <char>
//
// Also strips bare \r so JSON lines from PTY output parse cleanly.
//
// Moved verbatim from the facade (design §4.1: consumers are the stream loop
// and quota diagnostics).
var ansiEscape = regexp.MustCompile(`\x1b(?:\[[0-9;?]*[a-zA-Z]|\][^\x07]*\x07|[^\[])|\r`)

// testDisablePTY, when true, forces pipe mode regardless of spec. The
// clipstream test suite sets it on Windows, where go-pty's ConPTY path has
// an internal data race the -race detector flags. Always false in production.
//
// Moved verbatim from the facade's provider_detection.go: its only reader is
// the Stream PTY branch and its only writers are clipstream tests.
var testDisablePTY bool

// providerID is a local copy of the facade's ProviderID value
// (catalog.LocalCLIProviderID); cliModel.Provider reports it verbatim.
const providerID = catalog.LocalCLIProviderID

type procHandle struct {
	stdout    io.Reader
	usingPTY  bool
	kill      func()
	wait      func() (string, error)
	closeIO   func()
	drained   func()
	stderrRaw func() []byte
	cleanup   func()
}

// maxStderrCaptureBytes caps the pipe branch's cmd.Stderr diagnostic capture
// (provider_stream.go's stderrBuf): a runaway CLI's stderr would otherwise
// grow an unbounded bytes.Buffer for the whole stream.
// conservative budget — far above any useful error tail, far below a leak.
// stderrMarkerReserve is Bytes' worst-case truncation-marker prefix, so the
// marker+tail snapshot still fits the same budget.
const (
	maxStderrCaptureBytes = 256 * 1024
	stderrMarkerReserve   = 64
)

// stderrCapture is a simple bounded writer standing in for cmd.Stderr. Write
// always reports len(p) with a nil error (no short writes, so os/exec's copy
// loop never misbehaves); the buffer keeps the most recent max bytes,
// trimming the front in place before appending — never buffering past the
// budget — so resident memory stays within it for any input.
type stderrCapture struct {
	mu   sync.Mutex
	buf  []byte
	drop int64 // bytes trimmed off the front
}

func newStderrCapture() stderrCapture {
	return stderrCapture{buf: make([]byte, 0, maxStderrCaptureBytes)}
}

func (c *stderrCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := len(p)
	if c.drop == 0 && n <= maxStderrCaptureBytes-len(c.buf) {
		// Fast path: whole chunk fits without ever dropping.
		c.buf = append(c.buf, p...)
		return n, nil
	}
	limit := maxStderrCaptureBytes - stderrMarkerReserve
	if n >= limit {
		// Only the newest limit fits; nothing buffered is older.
		c.drop += int64(len(c.buf)) + int64(n-limit)
		c.buf = append(c.buf[:0], p[n-limit:]...)
		return n, nil
	}
	// Trim the existing front before appending so append stays within the
	// existing allocation and never grows past the budget.
	if excess := len(c.buf) + n - limit; excess > 0 {
		c.drop += int64(excess)
		copy(c.buf, c.buf[excess:])
		c.buf = c.buf[:len(c.buf)-excess]
	}
	c.buf = append(c.buf, p...)
	return n, nil
}

// Bytes returns the bounded snapshot (bytes.Buffer parity for
// procHandle.stderrRaw), prefixed with a truncation marker when dropped;
// marker + tail together never exceed the budget.
func (c *stderrCapture) Bytes() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.drop == 0 {
		out := make([]byte, len(c.buf))
		copy(out, c.buf)
		return out
	}
	marker := fmt.Sprintf("[%d bytes of stderr truncated]\n", c.drop)
	out := make([]byte, 0, len(marker)+len(c.buf))
	out = append(out, marker...)
	return append(out, c.buf...)
}

func (c *stderrCapture) String() string { return string(c.Bytes()) }

type scanResult struct {
	raw  []byte
	done bool
	err  error
}

type StreamResult struct {
	Stderr  string
	Err     error
	ScanErr error
}

const (
	maxRetainedOutputBytes = 1024 * 1024
	outputTruncationMarker = "\n...(output truncated; retained output capped)\n"
)

type StreamSession struct {
	stream          fantasy.StreamResponse
	done            chan struct{}
	notify          chan struct{}
	mu              sync.Mutex
	lines           []scanResult
	output          []byte
	outputTruncated bool
	result          StreamResult
	stopOnce        sync.Once
	stopDone        chan struct{}
	proc            procHandle
}

func (s *StreamSession) Stream() fantasy.StreamResponse { return s.stream }
func (s *StreamSession) Done() <-chan struct{}          { return s.done }
func (s *StreamSession) Output() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]byte(nil), s.output...)
}

func (s *StreamSession) Wait(ctx context.Context) (StreamResult, error) {
	select {
	case <-s.done:
		return s.result, nil
	case <-ctx.Done():
		return StreamResult{}, ctx.Err()
	}
}

func (s *StreamSession) Stop(ctx context.Context) error {
	s.stopOnce.Do(func() {
		go func() { s.proc.kill(); close(s.stopDone) }()
	})
	select {
	case <-s.stopDone:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *StreamSession) kill() {
	s.stopOnce.Do(func() { go func() { s.proc.kill(); close(s.stopDone) }() })
}

func (s *StreamSession) legacyKill() {
	s.kill()
	<-s.stopDone
}

func (s *StreamSession) ready(index int) <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if index < len(s.lines) {
		ready := make(chan struct{})
		close(ready)
		return ready
	}
	return s.notify
}

func (s *StreamSession) next(ctx context.Context, index int) (scanResult, bool) {
	for {
		s.mu.Lock()
		if index < len(s.lines) {
			line := s.lines[index]
			s.lines[index].raw = nil // one consumer: do not hold the whole turn
			s.mu.Unlock()
			return line, true
		}
		notify := s.notify
		s.mu.Unlock()
		select {
		case <-notify:
		case <-ctx.Done():
			return scanResult{}, false
		}
	}
}

func newStreamSession(proc procHandle) *StreamSession {
	s := &StreamSession{done: make(chan struct{}), notify: make(chan struct{}), stopDone: make(chan struct{}), proc: proc}
	go func() {
		publish := func(line scanResult) {
			s.mu.Lock()
			s.lines = append(s.lines, line)
			close(s.notify)
			s.notify = make(chan struct{})
			s.mu.Unlock()
		}
		scanErr := scanLines(io.TeeReader(proc.stdout, streamCapture{s}), maxStreamLine,
			func(raw []byte) { publish(scanResult{raw: raw}) })
		publish(scanResult{done: true, err: scanErr})
		if scanErr != nil && !proc.usingPTY {
			s.kill()
			if closer, ok := proc.stdout.(io.Closer); ok {
				_ = closer.Close()
			}
		}
		if proc.drained != nil {
			proc.drained()
		}
		stderr, err := proc.wait()
		if proc.stderrRaw != nil {
			s.mu.Lock()
			s.appendOutput(proc.stderrRaw())
			s.mu.Unlock()
		}
		s.result = StreamResult{Stderr: stderr, Err: err, ScanErr: scanErr}
		if proc.cleanup != nil {
			proc.cleanup()
		}
		close(s.done)
	}()
	return s
}

type streamCapture struct{ session *StreamSession }

func (s *StreamSession) appendOutput(p []byte) {
	if s.outputTruncated || len(p) == 0 {
		return
	}
	marker := []byte(outputTruncationMarker)
	remaining := maxRetainedOutputBytes - len(s.output)
	if len(p) <= remaining {
		s.output = append(s.output, p...)
		return
	}

	// Reserve marker space, but retain as much as possible from this final
	// write rather than discarding the entire chunk that crossed the cap.
	keep := maxRetainedOutputBytes - len(marker)
	if len(s.output) > keep {
		s.output = s.output[:keep]
	}
	available := keep - len(s.output)
	if available > len(p) {
		available = len(p)
	}
	s.output = append(s.output, p[:available]...)
	s.output = append(s.output, marker...)
	s.outputTruncated = true
}

func (c streamCapture) Write(p []byte) (int, error) {
	c.session.mu.Lock()
	c.session.appendOutput(p)
	c.session.mu.Unlock()
	return len(p), nil
}

// ── moved verbatim from the facade (design §3.3 S3): cliModel and its
// non-Stream methods; Go forbids methods of one type in two packages. ──

type cliModel struct {
	streamProcess        func(bool, []string) procHandle
	streamVisibleCleanup func()
	spec                 CLISpec
	mcpProxy             cliptool.ExternalMCPProxy
	cliSessions          *csync.Map[string, CLISessionEntry]
	workingDir           string
	dataDir              string
	yoloFn               func() bool
	perms                permission.Service
	sessions             session.Service
}

// checkRunPolicy refuses a limited run on a CLI whose own tools cannot be
// removed (CLISpec.Confinable): they never reach Rush. restricted: the session's tool calls are restricted
// (see RunRestrictionReporter); limited: that, or a write scope.
func (m *cliModel) checkRunPolicy(ctx context.Context) (restricted, limited bool, err error) {
	sessionID, _ := ctx.Value(SessionIDContextKey).(string)
	if reporter, ok := m.perms.(permission.RunRestrictionReporter); ok {
		restricted = reporter.RunRestricted(sessionID)
	}
	limited = restricted || cliptool.WriteScoped(ctx)
	if !limited || m.spec.Confinable() {
		return restricted, limited, nil
	}
	return restricted, limited, fmt.Errorf("cliprovider: %s refused: this run's tools are limited (permissions.run.restrict, "+
		"a write scope, or an ask or readonly API token) and this CLI runs its own shell and file tools outside Rush; "+
		"select an API or claude CLI model for this role, or remove the limit", m.spec.ModelID)
}

// confineToRush drops the MCP servers of claude's own settings and, for a
// restricted session, its built-in tools (--tools).
func confineToRush(args []string, restricted bool) []string {
	if i := slices.Index(args, "--tools"); restricted && i >= 0 && i+1 < len(args) {
		args[i+1] = ""
	}
	return append(args, "--strict-mcp-config")
}

// followTurn makes claude's pre-approvals match what the server serves: no
// built-in the turn lacks, and Rush's `agent` when it holds it.
func followTurn(ctx context.Context, args []string, srv *rushMCPServer) []string {
	i := slices.Index(args, "--allowedTools")
	if i < 0 || i+1 >= len(args) {
		return args
	}
	allowed := slices.DeleteFunc(strings.Split(args[i+1], ","), func(name string) bool {
		wire, ours := strings.CutPrefix(name, "mcp__rush__")
		return name == "" || ours && !cliptool.TurnServes(ctx, wire)
	})
	if srv.Delegates() {
		allowed = append(allowed, "mcp__rush__"+cliptool.DelegationToolName)
	}
	args[i+1] = strings.Join(allowed, ",")
	return args
}

// turnBuiltins is qwen's pre-approval list of the fixed bridge tools.
func turnBuiltins(ctx context.Context) []BridgeTool {
	builtins, _ := BuiltinBridgeTools()
	return slices.DeleteFunc(builtins, func(tool BridgeTool) bool { return !cliptool.TurnServes(ctx, tool.WireName) })
}

// delegationTools is the qwen pre-approval of Rush's `agent` tool.
func delegationTools(srv *rushMCPServer) []BridgeTool {
	if !srv.Delegates() {
		return nil
	}
	return []BridgeTool{{WireName: cliptool.DelegationToolName}}
}

// qwenToolIdleEnv raises qwen's 5-minute idle limit on an MCP call to its
// one-hour maximum, unless the user set one.
func qwenToolIdleEnv(env []string, spec CLISpec) []string {
	const name = "QWEN_CODE_MCP_TOOL_IDLE_TIMEOUT_MS"
	if _, set := os.LookupEnv(name); set || !spec.QwenMCPIntegration {
		return env
	}
	return append(env, name+"=3600000")
}

// banNativeAgents removes claude's helper tools (Task, Agent).
func banNativeAgents(args []string) []string {
	helpers := []string{"Task", "Agent"}
	denied := false
	for i := 0; i+1 < len(args); i++ {
		switch args[i] {
		case "--tools", "--allowedTools":
			args[i+1] = strings.Join(slices.DeleteFunc(strings.Split(args[i+1], ","), func(name string) bool {
				return slices.Contains(helpers, name)
			}), ",")
		case "--disallowedTools":
			args[i+1] += "," + strings.Join(helpers, ",")
			denied = true
		}
	}
	if !denied {
		args = append(args, "--disallowedTools", strings.Join(helpers, ","))
	}
	return args
}

// banUnbridgedWebFetch: without the Rush bridge nothing else limits claude's
// built-in tools.
func banUnbridgedWebFetch(spec CLISpec, args []string, bridged bool) []string {
	if bridged || cliFailureName(spec) != "claude" {
		return args
	}
	// A second flag of the same name would replace the first value.
	if i := slices.Index(args, "--disallowedTools"); i >= 0 && i+1 < len(args) {
		args[i+1] += ",WebFetch"
		return args
	}
	return append(args, "--disallowedTools", "WebFetch")
}

func (m *cliModel) Provider() string { return providerID }
func (m *cliModel) Model() string    { return m.spec.ModelID }

func (m *cliModel) GenerateObject(ctx context.Context, call fantasy.ObjectCall) (*fantasy.ObjectResponse, error) {
	return object.GenerateWithTool(ctx, m, call)
}

func (m *cliModel) StreamObject(ctx context.Context, call fantasy.ObjectCall) (fantasy.ObjectStreamResponse, error) {
	return object.StreamWithTool(ctx, m, call)
}

func (m *cliModel) Generate(ctx context.Context, call fantasy.Call) (*fantasy.Response, error) {
	var text strings.Builder
	var usage fantasy.Usage
	stream, err := m.Stream(ctx, call)
	if err != nil {
		return nil, err
	}
	for part := range stream {
		if part.Type == fantasy.StreamPartTypeError {
			return nil, part.Error
		}
		if part.Type == fantasy.StreamPartTypeTextDelta {
			text.WriteString(part.Delta)
		}
		if part.Type == fantasy.StreamPartTypeFinish {
			usage = part.Usage
		}
	}
	return &fantasy.Response{
		Content:      fantasy.ResponseContent{fantasy.TextContent{Text: text.String()}},
		FinishReason: fantasy.FinishReasonStop,
		Usage:        usage,
	}, nil
}

// NewModel builds the clipstream CLI model for one spec (design §3.3 S3).
// The facade's LanguageModel delegates here; cliSessions is the provider-wide
// session map the facade constructs in New (construction order unchanged:
// spec -> ExternalMCPProxy -> cliSessions map).
func NewModel(spec clipspec.CLISpec, workingDir, dataDir string, yoloFn func() bool, perms permission.Service, sessions session.Service, mcpProxy cliptool.ExternalMCPProxy, cliSessions *csync.Map[string, CLISessionEntry]) fantasy.LanguageModel {
	return &cliModel{
		spec:        spec,
		workingDir:  workingDir,
		dataDir:     dataDir,
		yoloFn:      yoloFn,
		perms:       perms,
		sessions:    sessions,
		mcpProxy:    mcpProxy,
		cliSessions: cliSessions,
	}
}

func (m *cliModel) Stream(ctx context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
	s, err := m.StartStream(ctx, call)
	if err != nil {
		return nil, err
	}
	return s.Stream(), nil
}
