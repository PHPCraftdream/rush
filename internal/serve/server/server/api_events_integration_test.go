package server

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent"
	appPkg "github.com/PHPCraftdream/rush/internal/app"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/store/message"
)

type apiEventsIntegrationCoordinator struct {
	agent.Coordinator
	app     *appPkg.App
	started chan struct{}
	release chan struct{}
}

func (c *apiEventsIntegrationCoordinator) ReserveExclusive(ctx context.Context, _ string) (context.Context, uint64, context.CancelFunc, bool) {
	reserved, cancel := context.WithCancel(ctx)
	return reserved, 1, cancel, true
}

func (*apiEventsIntegrationCoordinator) ReleaseExclusive(string, uint64, context.CancelFunc) {}
func (*apiEventsIntegrationCoordinator) ResetAutoResumeCounter(string)                       {}
func (*apiEventsIntegrationCoordinator) IsSessionBusy(string) bool                           { return false }
func (*apiEventsIntegrationCoordinator) Cancel(string)                                       {}

func (c *apiEventsIntegrationCoordinator) RunWithReservedOwnership(ctx context.Context, sessionID, prompt string, _ uint64, _ context.CancelFunc, onHandoff func(), _, _ *agent.ModelOverride, _ ...message.Attachment) (*fantasy.AgentResult, error) {
	if onHandoff != nil {
		onHandoff()
	}
	if _, err := c.app.Messages.Create(ctx, sessionID, message.CreateMessageParams{Role: message.Assistant, Parts: []message.ContentPart{message.TextContent{Text: "coordinator emitted: " + prompt}}}); err != nil {
		return nil, err
	}
	c.started <- struct{}{}
	select {
	case <-c.release:
		return nil, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type apiEventsIntegrationFrame struct {
	id    string
	type_ string
	data  json.RawMessage
}

// apiEventsIntegrationSeen records what one event stream carried (frame id,
// type, payload size, arrival time) and how it ended. It is failure-only
// evidence: nothing is printed unless a wait on the stream failed or the
// test failed.
type apiEventsIntegrationSeen struct {
	mu      sync.Mutex
	opened  time.Time
	url     string
	lastID  string
	frames  []string
	ended   string
	endedAt int64
}

// apiEventsIntegrationSeenByStream maps the frames channel of a stream to its record.
var apiEventsIntegrationSeenByStream sync.Map

func (s *apiEventsIntegrationSeen) addFrame(f apiEventsIntegrationFrame) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.frames = append(s.frames, fmt.Sprintf("+%dms id=%s type=%s data_bytes=%d", time.Since(s.opened).Milliseconds(), f.id, f.type_, len(f.data)))
}

func (s *apiEventsIntegrationSeen) end(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.endedAt = time.Since(s.opened).Milliseconds()
	s.ended = "eof"
	if err != nil {
		s.ended = err.Error()
	}
}

func (s *apiEventsIntegrationSeen) snapshot() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return map[string]any{
		"url": s.url, "last_event_id": s.lastID, "opened_ago_ms": time.Since(s.opened).Milliseconds(),
		"frames": append([]string(nil), s.frames...), "ended": s.ended, "ended_at_ms": s.endedAt,
	}
}

func apiEventsIntegrationOpen(t *testing.T, client *http.Client, url, token, lastID string) (*http.Response, <-chan apiEventsIntegrationFrame) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if lastID != "" {
		req.Header.Set("Last-Event-ID", lastID)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	frames := make(chan apiEventsIntegrationFrame, 32)
	seen := &apiEventsIntegrationSeen{opened: time.Now(), url: url, lastID: lastID}
	apiEventsIntegrationSeenByStream.Store((<-chan apiEventsIntegrationFrame)(frames), seen)
	go func() {
		defer close(frames)
		scanner := bufio.NewScanner(resp.Body)
		frame := apiEventsIntegrationFrame{}
		for scanner.Scan() {
			line := scanner.Text()
			switch {
			case strings.HasPrefix(line, "id: "):
				frame.id = strings.TrimPrefix(line, "id: ")
			case strings.HasPrefix(line, "event: "):
				frame.type_ = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				frame.data = json.RawMessage(strings.TrimPrefix(line, "data: "))
			case line == "":
				if frame.type_ != "" {
					seen.addFrame(frame)
					frames <- frame
				}
				frame = apiEventsIntegrationFrame{}
			}
		}
		seen.end(scanner.Err())
	}()
	return resp, frames
}

// apiEventsIntegrationFailureReport prints, for a failed wait only, what the
// stream carried before it failed.
func apiEventsIntegrationFailureReport(t *testing.T, frames <-chan apiEventsIntegrationFrame, wanted, why string) {
	t.Helper()
	report := map[string]any{"test": t.Name(), "why": why, "wanted": wanted}
	if seen, ok := apiEventsIntegrationSeenByStream.Load(frames); ok {
		report["stream"] = seen.(*apiEventsIntegrationSeen).snapshot()
	}
	body, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		body = []byte(err.Error())
	}
	t.Logf("[failure diagnostics] %s", body)
	apiEventsIntegrationReportState(t)
}

// apiEventsIntegrationState lets a failed wait print the App-side snapshot
// while the server is still up: a Cleanup runs after t.Context() is cancelled,
// i.e. after the listener is gone, so its HTTP replay probe could not connect.
type apiEventsIntegrationState struct {
	once sync.Once
	run  func()
}

var apiEventsIntegrationStates sync.Map

func apiEventsIntegrationReportState(t *testing.T) {
	if v, ok := apiEventsIntegrationStates.Load(t); ok {
		s := v.(*apiEventsIntegrationState)
		s.once.Do(s.run)
	}
}

// apiEventsIntegrationReplayProbe lists the event ids and types the server
// still retains for the session (a fresh stream with Last-Event-ID 0 replays
// them): it tells whether a missing live event was published at all. Used for
// a failed test only; errors are returned in the list, never thrown.
func apiEventsIntegrationReplayProbe(baseURL, sessionID, token string) []string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/api/v1/sessions/"+sessionID+"/events", nil)
	if err != nil {
		return []string{"probe error: " + err.Error()}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Last-Event-ID", "0")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return []string{"probe error: " + err.Error()}
	}
	defer resp.Body.Close()
	out := []string{fmt.Sprintf("status %d", resp.StatusCode)}
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		if line := scanner.Text(); strings.HasPrefix(line, "id: ") || strings.HasPrefix(line, "event: ") {
			out = append(out, line)
		}
	}
	return append(out, "probe end: "+fmt.Sprint(scanner.Err()))
}

// apiEventsIntegrationStateReport is the failure-only snapshot of the App side
// of the event path: feeder subscriptions, pubsub drops, the messages stored
// for the session, the retained events and which feeder goroutines are alive.
func apiEventsIntegrationStateReport(t *testing.T, app *appPkg.App, baseURL, sessionID, token string) {
	t.Helper()
	counts := map[string]any{}
	if c, ok := app.Messages.(apiEventsSubscriberCounter); ok {
		counts["message_subscribers"] = c.GetSubscriberCount()
	}
	if c, ok := app.Sessions.(apiEventsSubscriberCounter); ok {
		counts["session_subscribers"] = c.GetSubscriberCount()
	}
	if d, ok := app.Messages.(interface{ DropCount() uint64 }); ok {
		counts["message_pubsub_drops"] = d.DropCount()
	}
	if d, ok := app.Sessions.(interface{ DropCount() uint64 }); ok {
		counts["session_pubsub_drops"] = d.DropCount()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	msgs, merr := app.Messages.List(ctx, sessionID)
	stored := make([]string, 0, len(msgs))
	for _, m := range msgs {
		stored = append(stored, fmt.Sprintf("%s role=%s", m.ID, m.Role))
	}
	buf := make([]byte, 1<<20)
	buf = buf[:runtime.Stack(buf, true)]
	feeders, gates := 0, 0
	for _, g := range strings.Split(string(buf), "\n\n") {
		if strings.Contains(g, "StartAPIEventFeeder") {
			feeders++
		}
		if strings.Contains(g, "FinalizationGatedStream") {
			gates++
		}
	}
	body, err := json.MarshalIndent(map[string]any{
		"test": t.Name(), "subscribers_and_drops": counts, "stored_messages": stored, "stored_messages_error": fmt.Sprint(merr),
		"retained_events": apiEventsIntegrationReplayProbe(baseURL, sessionID, token),
		"gomaxprocs":      runtime.GOMAXPROCS(0), "num_cpu": runtime.NumCPU(), "goroutines": runtime.NumGoroutine(),
		"feeder_goroutines": feeders, "gate_pump_goroutines": gates,
	}, "", "  ")
	if err != nil {
		body = []byte(err.Error())
	}
	t.Logf("[failure diagnostics] %s", body)
}

func apiEventsIntegrationAwait(t *testing.T, frames <-chan apiEventsIntegrationFrame, wanted string) apiEventsIntegrationFrame {
	t.Helper()
	return apiEventsIntegrationAwaitMatch(t, frames, wanted, nil)
}

// apiEventsIntegrationAwaitMatch returns the first frame of the wanted type
// for which match (nil: any) holds; other frames are skipped.
func apiEventsIntegrationAwaitMatch(t *testing.T, frames <-chan apiEventsIntegrationFrame, wanted string, match func(apiEventsIntegrationFrame) bool) apiEventsIntegrationFrame {
	t.Helper()
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	for {
		select {
		case frame, ok := <-frames:
			if !ok {
				apiEventsIntegrationFailureReport(t, frames, wanted, "the stream ended")
				t.Fatalf("stream ended before %q event", wanted)
			}
			if frame.type_ == wanted && (match == nil || match(frame)) {
				return frame
			}
		case <-timer.C:
			apiEventsIntegrationFailureReport(t, frames, wanted, "the wait timed out")
			t.Fatalf("timed out waiting for %q event", wanted)
		}
	}
}

// apiEventsIntegrationAwaitFirstOf takes the first frame of EACH wanted type,
// whichever order they arrive in. The run handler publishes "running" only
// after it started the backend, so a coordinator that creates its message at
// once can have the message event published first: both orders are legal.
func apiEventsIntegrationAwaitFirstOf(t *testing.T, frames <-chan apiEventsIntegrationFrame, wanted ...string) map[string]apiEventsIntegrationFrame {
	t.Helper()
	got := map[string]apiEventsIntegrationFrame{}
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	for len(got) < len(wanted) {
		select {
		case frame, ok := <-frames:
			if !ok {
				apiEventsIntegrationFailureReport(t, frames, strings.Join(wanted, "+"), "the stream ended")
				t.Fatalf("stream ended before the %v events, got %d", wanted, len(got))
			}
			for _, w := range wanted {
				if _, seen := got[w]; !seen && frame.type_ == w {
					got[w] = frame
				}
			}
		case <-timer.C:
			apiEventsIntegrationFailureReport(t, frames, strings.Join(wanted, "+"), "the wait timed out")
			t.Fatalf("timed out waiting for the %v events, got %d", wanted, len(got))
		}
	}
	return got
}

func TestServeAPIEventsProductionListenerRunReplayAndStop(t *testing.T) {
	for _, key := range []string{"RUSH_GLOBAL_DATA", "RUSH_GLOBAL_CONFIG", "RUSH_GLOBAL_DIR"} {
		t.Setenv(key, t.TempDir())
	}
	app := newAttachmentsTestApp(t, t.TempDir(), t.TempDir())
	coordinator := &apiEventsIntegrationCoordinator{app: app, started: make(chan struct{}, 1), release: make(chan struct{})}
	coordinator.Coordinator = nil // never depend on a host-configured coordinator: CI has none
	app.AgentCoordinator = coordinator
	sess, err := app.Sessions.Create(t.Context(), "event integration")
	if err != nil {
		t.Fatal(err)
	}
	store := config.GlobalAPITokenStore()
	token, _, err := store.CreateAPIToken("events-integration", []string{"read", "run"}, "ask", nil)
	if err != nil {
		t.Fatal(err)
	}
	policy := ListenerPolicy{Address: "127.0.0.1:0", Surfaces: []ListenerSurface{SurfaceREST}}
	api, err := NewServeAPI(policy, app, store, nil)
	if err != nil {
		t.Fatal(err)
	}
	api.Configure(&policy)
	baseURL := startPolicyServer(t, NewWithPolicy(app, policy, nil))
	apiEventsIntegrationStates.Store(t, &apiEventsIntegrationState{run: func() {
		apiEventsIntegrationStateReport(t, app, baseURL, sess.ID, token)
	}})
	t.Cleanup(func() {
		if t.Failed() {
			apiEventsIntegrationReportState(t)
		}
		apiEventsIntegrationStates.Delete(t)
	})
	client := &http.Client{Timeout: 10 * time.Second}
	stream, frames := apiEventsIntegrationOpen(t, client, baseURL+"/api/v1/sessions/"+sess.ID+"/events", token, "")
	if stream.StatusCode != http.StatusOK {
		stream.Body.Close()
		t.Fatalf("stream status = %d", stream.StatusCode)
	}
	defer stream.Body.Close()

	created := apiRunIntegrationRequest(t, client, baseURL, http.MethodPost, "/api/v1/sessions/"+sess.ID+"/runs", token, `{"prompt":"integration-message"}`)
	if created.status != http.StatusAccepted {
		t.Fatalf("create run = %d %s", created.status, created.body)
	}
	var run struct {
		ID string `json:"run_id"`
	}
	if err := json.Unmarshal(created.body, &run); err != nil || run.ID == "" {
		t.Fatalf("invalid run response %s: %v", created.body, err)
	}
	first := apiEventsIntegrationAwaitFirstOf(t, frames, "run", "message")
	running, messageFrame := first["run"], first["message"]
	var runningData struct {
		State APIRunState `json:"state"`
	}
	if err := json.Unmarshal(running.data, &runningData); err != nil || runningData.State != APIRunRunning {
		t.Fatalf("first run event = %s, err=%v", running.data, err)
	}
	select {
	case <-coordinator.started:
	case <-time.After(10 * time.Second):
		t.Fatal("fake coordinator did not start")
	}
	if !strings.Contains(string(messageFrame.data), "coordinator emitted: integration-message") {
		t.Fatalf("message event was not emitted by fake coordinator: %s", messageFrame.data)
	}
	close(coordinator.release)
	succeeded := apiEventsIntegrationAwait(t, frames, "run")
	var succeededData struct {
		State APIRunState `json:"state"`
	}
	if err := json.Unmarshal(succeeded.data, &succeededData); err != nil || succeededData.State != APIRunSucceeded {
		t.Fatalf("second run event = %s, err=%v", succeeded.data, err)
	}

	// Resume just before the earlier of the two first events, whichever it was:
	// the replay then carries the message and the terminal run event.
	runningID, runErr := strconv.ParseUint(running.id, 10, 64)
	messageID, msgErr := strconv.ParseUint(messageFrame.id, 10, 64)
	if runErr != nil || msgErr != nil {
		t.Fatalf("event ids %q / %q are not numbers: %v %v", running.id, messageFrame.id, runErr, msgErr)
	}
	resumeAfter := min(runningID, messageID) - 1
	reconnected, replay := apiEventsIntegrationOpen(t, client, baseURL+"/api/v1/sessions/"+sess.ID+"/events", token, strconv.FormatUint(resumeAfter, 10))
	if reconnected.StatusCode != http.StatusOK {
		reconnected.Body.Close()
		t.Fatalf("reconnect status = %d", reconnected.StatusCode)
	}
	defer reconnected.Body.Close()
	got := apiEventsIntegrationAwait(t, replay, "message")
	if got.id != messageFrame.id {
		t.Fatalf("replayed message id %q, want %q", got.id, messageFrame.id)
	}
	got = apiEventsIntegrationAwaitMatch(t, replay, "run", func(f apiEventsIntegrationFrame) bool { return f.id == succeeded.id })
	if got.id != succeeded.id {
		t.Fatalf("replayed run id %q, want %q", got.id, succeeded.id)
	}

	stopCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := api.Stop(stopCtx); err != nil {
		t.Fatalf("Stop did not join event feeder: %v", err)
	}
	// A publish after Stop cannot be observed by the stopped feeder.
	if _, err := app.Messages.Create(t.Context(), sess.ID, message.CreateMessageParams{Role: message.Assistant, Parts: []message.ContentPart{message.TextContent{Text: fmt.Sprintf("post-stop-%d", time.Now().UnixNano())}}}); err != nil {
		t.Fatal(err)
	}
}

// CancelAll keeps App shutdown safe when no real coordinator is configured (CI has no providers).
func (c *apiEventsIntegrationCoordinator) CancelAll() bool { return false }
