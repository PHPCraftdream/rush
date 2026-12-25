package titlegen

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/contract/agentcall"
	session "github.com/PHPCraftdream/rush/internal/session/service"
)

type fakeSessions struct {
	session.Service

	mu         sync.Mutex
	getErr     error
	titleOnGet string
	gets       atomic.Int32
	renames    []string
}

func (f *fakeSessions) Get(ctx context.Context, id string) (session.Session, error) {
	f.gets.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getErr != nil {
		return session.Session{}, f.getErr
	}
	return session.Session{ID: id, Title: f.titleOnGet}, nil
}

func (f *fakeSessions) Rename(ctx context.Context, id, title string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.renames = append(f.renames, title)
	return nil
}

func (f *fakeSessions) IncrementCost(ctx context.Context, id string, delta float64) (session.Session, error) {
	return session.Session{}, nil
}

func (f *fakeSessions) renameTitles() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.renames...)
}

type errModel struct {
	blockStarted chan context.Context
	release      chan struct{}
	streamCalls  atomic.Int32
}

func (m *errModel) Stream(ctx context.Context, _ fantasy.Call) (fantasy.StreamResponse, error) {
	call := m.streamCalls.Add(1)
	if m.blockStarted != nil && call == 1 {
		m.blockStarted <- ctx
		<-m.release
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, errors.New("provider unavailable (fake)")
}

func (m *errModel) Generate(ctx context.Context, _ fantasy.Call) (*fantasy.Response, error) {
	return nil, errors.New("not used")
}

func (m *errModel) GenerateObject(context.Context, fantasy.ObjectCall) (*fantasy.ObjectResponse, error) {
	return nil, errors.New("not used")
}

func (m *errModel) StreamObject(context.Context, fantasy.ObjectCall) (fantasy.ObjectStreamResponse, error) {
	return nil, errors.New("not used")
}
func (m *errModel) Provider() string { return "fake" }
func (m *errModel) Model() string    { return "fake-model" }

type fakeHost struct {
	sess           *fakeSessions
	reg            *Registry
	wg             sync.WaitGroup
	maxDu          time.Duration
	runWgCalls     atomic.Int32
	registryBefore func()
}

func (h *fakeHost) Sessions() session.Service  { return h.sess }
func (h *fakeHost) MaxDuration() time.Duration { return h.maxDu }
func (h *fakeHost) RunWg() *sync.WaitGroup {
	h.runWgCalls.Add(1)
	return &h.wg
}

func (h *fakeHost) Registry() *Registry {
	if h.registryBefore != nil {
		h.registryBefore()
	}
	return h.reg
}

func testConfig() Config {
	m := agentcall.Model{Model: &errModel{}}
	return Config{SmartModel: m, FastModel: m}
}

func TestGenerateFallbackGetErrorNoWrite(t *testing.T) {
	sess := &fakeSessions{getErr: errors.New("db closed (fake)")}
	g := NewGen(&fakeHost{sess: sess, reg: NewRegistry(), maxDu: time.Hour})
	g.Generate(t.Context(), "sess-1", "hello world", testConfig())
	if got := len(sess.renameTitles()); got != 0 {
		t.Fatalf("fallback wrote %d renames after failed re-read, want 0 (fail-closed arm reverted?)", got)
	}
	if sess.gets.Load() == 0 {
		t.Fatalf("fallback never attempted the re-read")
	}
}

func TestGenerateFallbackEmptyTitleWritesDefault(t *testing.T) {
	sess := &fakeSessions{}
	g := NewGen(&fakeHost{sess: sess, reg: NewRegistry(), maxDu: time.Hour})
	g.Generate(t.Context(), "sess-1", "hello world", testConfig())
	titles := sess.renameTitles()
	if len(titles) != 1 {
		t.Fatalf("fallback wrote %d renames, want 1", len(titles))
	}
	if titles[0] != agentcall.DefaultSessionName {
		t.Fatalf("fallback wrote %q, want %q", titles[0], agentcall.DefaultSessionName)
	}
}

func TestGenerateFallbackTitleTakenNoWrite(t *testing.T) {
	sess := &fakeSessions{titleOnGet: "Real Title From Later Turn"}
	g := NewGen(&fakeHost{sess: sess, reg: NewRegistry(), maxDu: time.Hour})
	g.Generate(t.Context(), "sess-1", "hello world", testConfig())
	if got := sess.renameTitles(); len(got) != 0 {
		t.Fatalf("fallback overwrote existing title with %d renames (%v), want 0", len(got), got)
	}
}

// TestStartRegistersCancellableContext is the live-admission control: reverting
// Registry.register's terminal check must not break Start-before-CancelAll reaching the provider and being cancelled.
func TestStartRegistersCancellableContext(t *testing.T) {
	started := make(chan context.Context, 1)
	release := make(chan struct{})
	m := &errModel{blockStarted: started, release: release}
	cfg := Config{SmartModel: agentcall.Model{Model: m}, FastModel: agentcall.Model{Model: m}}
	sess := &fakeSessions{}
	h := &fakeHost{sess: sess, reg: NewRegistry(), maxDu: time.Hour}
	g := NewGen(h)

	genCtx, genCancel := context.WithCancel(t.Context())
	defer genCancel()
	done := g.Start(genCtx, true, "sess-1", "please title me", cfg)
	// closeRelease unblocks errModel.Stream exactly once; both the success
	// path (after the explicit CancelAll assertion) and the zero-trust
	// deferred cleanup go through it, so release can never be double-closed.
	var closeOnce sync.Once
	closeRelease := func() { closeOnce.Do(func() { close(release) }) }
	// Zero-trust cleanup on EVERY return path (any t.Fatalf below included):
	// CancelAll fires the still-registered title context so a wedged
	// Generate/fallback cannot run unbounded, closeRelease unblocks
	// errModel.Stream, and the generation's done channel is joined under a
	// bounded timeout that reports (t.Errorf, not Fatal) on failure. A nil
	// done (refused Start) has nothing to join.
	defer func() {
		h.reg.CancelAll()
		closeRelease()
		if done == nil {
			return
		}
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Errorf("cleanup: title goroutine did not exit within 5s of CancelAll + release")
		}
	}()
	if done == nil {
		t.Fatalf("Start returned nil for needsTitle=true")
	}

	var streamCtx context.Context
	select {
	case streamCtx = <-started:
	case <-time.After(5 * time.Second):
		t.Fatalf("title goroutine never reached the model stream")
	}
	if got := m.streamCalls.Load(); got != 1 {
		t.Fatalf("provider called %d times before CancelAll, want exactly 1", got)
	}
	select {
	case <-streamCtx.Done():
		t.Fatalf("title context cancelled before CancelAll")
	default:
	}

	genCancel()
	select {
	case <-streamCtx.Done():
		t.Fatalf("turn cancellation leaked into the detached title context")
	case <-time.After(20 * time.Millisecond):
	}

	h.reg.CancelAll()
	select {
	case <-streamCtx.Done():
	case <-time.After(5 * time.Second):
		t.Fatalf("Registry.CancelAll did not cancel the in-flight title context (no-op CancelAll or missing registration)")
	}

	closeRelease()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("title goroutine did not exit after release")
	}
	h.wg.Wait()
}

// Reverting Registry.register's terminal refusal makes this late Start reach
// the provider; its nil return, zero provider calls, and untouched RunWg accessor must then fail.
func TestStartAfterCancelAllIsRefused(t *testing.T) {
	m := &errModel{}
	cfg := Config{SmartModel: agentcall.Model{Model: m}, FastModel: agentcall.Model{Model: m}}
	h := &fakeHost{sess: &fakeSessions{}, reg: NewRegistry(), maxDu: time.Hour}
	g := NewGen(h)
	h.reg.CancelAll()

	done := g.Start(t.Context(), true, "sess-1", "please title me", cfg)
	if done != nil {
		t.Fatalf("Start after CancelAll returned a generation channel, want nil")
	}
	if got := m.streamCalls.Load(); got != 0 {
		t.Fatalf("provider called %d times after refused Start, want 0", got)
	}
	if got := h.runWgCalls.Load(); got != 0 {
		t.Fatalf("RunWg accessor called %d times after refused Start, want 0 (no wait-group registration)", got)
	}
}

// Reverting admission under the registry mutex makes register win before
// shutdown here; the provider call, non-nil return, or RunWg access then fails.
func TestStartRefusedWhenRegistryClosesBeforeRegister(t *testing.T) {
	m := &errModel{}
	cfg := Config{SmartModel: agentcall.Model{Model: m}, FastModel: agentcall.Model{Model: m}}
	r := NewRegistry()
	h := &fakeHost{sess: &fakeSessions{}, reg: r, maxDu: time.Hour}
	h.registryBefore = func() {
		h.registryBefore = nil
		r.CancelAll()
	}
	g := NewGen(h)

	done := g.Start(t.Context(), true, "sess-1", "please title me", cfg)
	if done != nil {
		t.Fatalf("Start whose Registry accessor closed registration returned a generation channel, want nil")
	}
	if got := m.streamCalls.Load(); got != 0 {
		t.Fatalf("provider called %d times after ordered refusal, want 0", got)
	}
	if got := h.runWgCalls.Load(); got != 0 {
		t.Fatalf("RunWg accessor called %d times after ordered refusal, want 0 (no wait-group registration)", got)
	}
}

// answerModel answers every request with the same text and usage, and keeps
// the prompts it was sent.
type answerModel struct {
	errModel
	text    string
	mu      sync.Mutex
	prompts []fantasy.Prompt
}

func (m *answerModel) Stream(_ context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
	m.mu.Lock()
	m.prompts = append(m.prompts, call.Prompt)
	m.mu.Unlock()
	return func(yield func(fantasy.StreamPart) bool) {
		if m.text != "" {
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextStart, ID: "0"})
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextDelta, ID: "0", Delta: m.text})
			yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextEnd, ID: "0"})
		}
		yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonStop, Usage: fantasy.Usage{InputTokens: 1_000_000}})
	}, nil
}

type costSessions struct {
	fakeSessions
	cost float64
}

func (c *costSessions) IncrementCost(_ context.Context, _ string, delta float64) (session.Session, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cost += delta
	return session.Session{}, nil
}

type costHost struct {
	fakeHost
	costs *costSessions
}

func (h *costHost) Sessions() session.Service { return h.costs }

func priced(m fantasy.LanguageModel) agentcall.Model {
	model := agentcall.Model{Model: m}
	model.CatwalkCfg.CostPer1MIn = 1
	return model
}

// Break: call g.charge only for the attempt that yields a title.
func TestGenerateChargesFailedAttempt(t *testing.T) {
	sess := &costSessions{}
	g := NewGen(&costHost{fakeHost: fakeHost{reg: NewRegistry(), maxDu: time.Hour}, costs: sess})
	g.Generate(t.Context(), "sess-1", "hello", Config{FastModel: priced(&answerModel{}), SmartModel: priced(&answerModel{text: "Title"})})
	if sess.cost != 2 {
		t.Fatalf("cost = %v, want 2: both answered attempts are paid", sess.cost)
	}
}

// Break: put userPrompt into the request unclipped.
func TestGenerateClipsTheRequest(t *testing.T) {
	model := &answerModel{text: "Title"}
	g := NewGen(&costHost{fakeHost: fakeHost{reg: NewRegistry(), maxDu: time.Hour}, costs: &costSessions{}})
	g.Generate(t.Context(), "sess-1", strings.Repeat("ж", maxTitlePromptRunes)+"TAIL", Config{FastModel: priced(model), SmartModel: priced(model)})
	var sent strings.Builder
	for _, msg := range model.prompts[0] {
		for _, part := range msg.Content {
			if text, ok := fantasy.AsMessagePart[fantasy.TextPart](part); ok {
				sent.WriteString(text.Text)
			}
		}
	}
	if got := strings.Count(sent.String(), "ж"); got != maxTitlePromptRunes || strings.Contains(sent.String(), "TAIL") {
		t.Fatalf("sent %d request runes, want the first %d only", got, maxTitlePromptRunes)
	}
}
