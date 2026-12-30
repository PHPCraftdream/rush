package requestlimit

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/fantasy"
	"charm.land/fantasy/providers/openaicompat"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/contract/agentcall"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/exec/drainctl"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/provauth"
	"github.com/PHPCraftdream/rush/internal/kit/dev/testguard"
	"github.com/PHPCraftdream/rush/internal/kit/diag/log"
)

// Breaking line: tests touch the guarded global config directory.
func TestMain(m *testing.M) {
	testguard.Main(m)
}

type lockedBuffer struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	written chan struct{}
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n, err := b.buf.Write(p)
	if b.written != nil {
		select {
		case b.written <- struct{}{}:
		default:
		}
	}
	return n, err
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func isolateRequestLimits(t *testing.T) {
	t.Helper()
	root := t.TempDir()
	configDir, dataDir := filepath.Join(root, "config"), filepath.Join(root, "data")
	for key, value := range map[string]string{
		"RUSH_GLOBAL_CONFIG": configDir, "XDG_CONFIG_HOME": configDir,
		"RUSH_GLOBAL_DATA": dataDir, "XDG_DATA_HOME": dataDir,
	} {
		t.Setenv(key, value)
	}
	for _, dir := range []string{configDir, dataDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
}

func newLimitedModel(t *testing.T, server *httptest.Server, waitHooks ...func()) fantasy.LanguageModel {
	t.Helper()
	inner, err := openaicompat.New(
		openaicompat.WithBaseURL(server.URL),
		openaicompat.WithAPIKey("synthetic-key"),
		openaicompat.WithHTTPClient(server.Client()),
	)
	if err != nil {
		t.Fatal(err)
	}
	wrapped := NewProvider(inner, "limited-provider", "openai-compatible", 1).(*provider)
	if len(waitHooks) > 0 && waitHooks[0] != nil {
		wrapped.onWait = func(context.Context, string) { waitHooks[0]() }
	}
	model, err := wrapped.LanguageModel(t.Context(), "synthetic-model")
	if err != nil {
		t.Fatal(err)
	}
	return model
}

func isStreamRequest(r *http.Request) bool {
	var request struct {
		Stream bool `json:"stream"`
	}
	return json.NewDecoder(r.Body).Decode(&request) == nil && request.Stream
}

func chatCompletion(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprint(w, `{"id":"completion","object":"chat.completion","created":1,"model":"synthetic-model","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
}

func streamUntilRequestEnds(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = fmt.Fprintln(w, `data: {"id":"chunk","object":"chat.completion.chunk","created":1,"model":"synthetic-model","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"},"finish_reason":null}]}`)
	_, _ = fmt.Fprintln(w)
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
	<-r.Context().Done()
}

// Breaking line: the real provider queue pauses the durable stall clock and reports waits.
func TestProviderWaitPausesStallSamplerAndReportsSink(t *testing.T) {
	isolateRequestLimits(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	t0 := time.Now()
	setClock := drainctl.InstallFakeStallNow(t)
	setClock(t0)
	stall := drainctl.NewStallClockForTest(t, "request-wait-stall", nil)
	stall.SetPhase("provider", "synthetic-model", "")
	log.SetLogDirForTest(t, t.TempDir())
	t.Cleanup(drainctl.StallWaitDumps)

	var sink lockedBuffer
	sink.written = make(chan struct{}, 1)
	var bumps atomic.Int32
	bumpedAgain := make(chan struct{}, 1)
	ctx = agentcall.WithRateLimitNotifySink(ctx, &sink)
	ctx = provauth.WithWatchdogBump(ctx, func() {
		if bumps.Add(1) >= 4 { // Two per refusal at first, then one per poll.
			select {
			case bumpedAgain <- struct{}{}:
			default:
			}
		}
	})
	ctx = drainctl.WithStallPause(ctx, stall.SetPaused)

	requestSeen := make(chan struct{}, 1)
	allowFirstResponse := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestSeen <- struct{}{}
		select {
		case <-allowFirstResponse:
		case <-r.Context().Done():
			return
		}
		chatCompletion(w)
	}))
	defer server.Close()
	first, second := newLimitedModel(t, server), newLimitedModel(t, server)
	firstDone := make(chan error, 1)
	go func() { _, err := first.Generate(ctx, fantasy.Call{}); firstDone <- err }()
	select {
	case <-requestSeen:
	case <-ctx.Done():
		t.Fatalf("first request did not reach server: %v", ctx.Err())
	}
	secondDone := make(chan error, 1)
	go func() { _, err := second.Generate(ctx, fantasy.Call{}); secondDone <- err }()
	select {
	case <-sink.written:
	case <-ctx.Done():
		t.Fatalf("provider wait did not report contention: %v", ctx.Err())
	}
	select {
	case <-bumpedAgain:
	case <-ctx.Done():
		t.Fatalf("contended waiter did not periodically bump watchdog: %v", ctx.Err())
	}

	setClock(t0.Add(20 * time.Minute))
	drainctl.StallSamplerCheck("request-wait-stall", stall)
	if drainctl.StallLastWarnNanosForTest(stall) != 0 {
		t.Fatal("stall sampler fired during paused provider wait")
	}
	if !strings.Contains(sink.String(), "Waiting for provider limited-provider request slot") {
		t.Fatalf("provider wait sink = %q", sink.String())
	}
	close(allowFirstResponse)
	for name, done := range map[string]<-chan error{"first": firstDone, "second": secondDone} {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("%s request: %v", name, err)
			}
		case <-ctx.Done():
			t.Fatalf("%s request did not finish: %v", name, ctx.Err())
		}
	}
	setClock(t0.Add(29 * time.Minute))
	drainctl.StallSamplerCheck("request-wait-stall", stall)
	if drainctl.StallLastWarnNanosForTest(stall) != 0 {
		t.Fatal("stall sampler fired before ten active minutes after resume")
	}
	setClock(t0.Add(31 * time.Minute))
	drainctl.StallSamplerCheck("request-wait-stall", stall)
	if drainctl.StallLastWarnNanosForTest(stall) == 0 {
		t.Fatal("stall sampler did not resume after provider wait")
	}
}

// Breaking line: false returns and panics from a real stream both release its provider lease.
func TestStreamBreakAndPanicReleaseRealProviderSlot(t *testing.T) {
	for _, tc := range []struct {
		name  string
		panic bool
	}{
		{name: "break"},
		{name: "panic", panic: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateRequestLimits(t)
			ctx, cancelTest := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancelTest()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if isStreamRequest(r) {
					streamUntilRequestEnds(w, r)
					return
				}
				chatCompletion(w)
			}))
			defer server.Close()
			streamModel := newLimitedModel(t, server)
			waiting := make(chan struct{}, 1)
			follower := newLimitedModel(t, server, func() { waiting <- struct{}{} })
			streamCtx, cancelStream := context.WithCancel(ctx)
			defer cancelStream()
			stream, err := streamModel.Stream(streamCtx, fantasy.Call{})
			if err != nil {
				t.Fatal(err)
			}
			followerDone := make(chan error, 1)
			go func() { _, err := follower.Generate(ctx, fantasy.Call{}); followerDone <- err }()
			select {
			case <-waiting:
			case <-ctx.Done():
				t.Fatalf("follower did not contend for stream slot: %v", ctx.Err())
			}

			if tc.panic {
				func() {
					defer func() {
						if recover() == nil {
							t.Error("stream callback did not panic")
						}
					}()
					stream(func(fantasy.StreamPart) bool { panic("callback panic") })
				}()
			} else {
				stream(func(fantasy.StreamPart) bool { return false })
			}
			select {
			case err := <-followerDone:
				if err != nil {
					t.Fatalf("follower after stream %s: %v", tc.name, err)
				}
			case <-ctx.Done():
				t.Fatalf("follower did not acquire released stream slot: %v", ctx.Err())
			}
			cancelStream()
		})
	}
}

// Breaking line: cancellation releases a stream lease when its iterator is never called.
func TestCancellationBeforeStreamIterationReleasesRealProviderSlot(t *testing.T) {
	isolateRequestLimits(t)
	ctx, cancelTest := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelTest()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isStreamRequest(r) {
			streamUntilRequestEnds(w, r)
			return
		}
		chatCompletion(w)
	}))
	defer server.Close()
	streamModel := newLimitedModel(t, server)
	waiting := make(chan struct{}, 1)
	follower := newLimitedModel(t, server, func() { waiting <- struct{}{} })
	streamCtx, cancelStream := context.WithCancel(ctx)
	_, err := streamModel.Stream(streamCtx, fantasy.Call{})
	if err != nil {
		t.Fatal(err)
	}
	// Breaking line: do not invoke the iterator; AfterFunc must release the held slot.
	done := make(chan error, 1)
	go func() { _, err := follower.Generate(ctx, fantasy.Call{}); done <- err }()
	select {
	case <-waiting:
	case <-ctx.Done():
		t.Fatalf("follower did not contend for stream slot: %v", ctx.Err())
	}
	cancelStream()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("follower after stream cancellation: %v", err)
		}
	case <-ctx.Done():
		t.Fatalf("follower did not acquire canceled stream slot: %v", ctx.Err())
	}
}

// Breaking line: unlimited provider limits preserve the original provider value.
func TestUnlimitedProviderReturnsInnerProvider(t *testing.T) {
	isolateRequestLimits(t)
	inner, err := openaicompat.New(openaicompat.WithAPIKey("synthetic-key"))
	if err != nil {
		t.Fatal(err)
	}
	if provider := NewProvider(inner, "not-configured", "openai-compatible", 0); provider != inner {
		t.Fatal("unlimited provider was wrapped")
	}
}
