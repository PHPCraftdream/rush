package titlegen

import (
	"context"
	"errors"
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
	if m.blockStarted != nil {
		if m.streamCalls.Add(1) == 1 {
			m.blockStarted <- ctx
			<-m.release
		}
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
	sess  *fakeSessions
	reg   *Registry
	wg    sync.WaitGroup
	maxDu time.Duration
}

func (h *fakeHost) Sessions() session.Service  { return h.sess }
func (h *fakeHost) MaxDuration() time.Duration { return h.maxDu }
func (h *fakeHost) RunWg() *sync.WaitGroup     { return &h.wg }
func (h *fakeHost) Registry() *Registry        { return h.reg }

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
	if done == nil {
		t.Fatalf("Start returned nil for needsTitle=true")
	}

	var streamCtx context.Context
	select {
	case streamCtx = <-started:
	case <-time.After(5 * time.Second):
		t.Fatalf("title goroutine never reached the model stream")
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

	close(release)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("title goroutine did not exit after release")
	}
	h.wg.Wait()
}
