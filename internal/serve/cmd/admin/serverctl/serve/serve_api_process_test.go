package serve_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/kit/diag/version"
	"github.com/PHPCraftdream/rush/internal/kit/sys/platform"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/admin/serverctl/serve"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdtest"
)

const serveTestWait = 45 * time.Second

const serveProcessHelperEnv = "RUSH_TEST_SERVE_PROCESS_HELPER"

type serveProcessTimeline struct {
	started time.Time
	mu      sync.Mutex
	entries []string
}

func newServeProcessTimeline() *serveProcessTimeline {
	return &serveProcessTimeline{started: time.Now()}
}

func (timeline *serveProcessTimeline) recordf(format string, args ...any) {
	timeline.mu.Lock()
	defer timeline.mu.Unlock()
	timeline.entries = append(timeline.entries, fmt.Sprintf("+%s %s", time.Since(timeline.started).Round(time.Millisecond), fmt.Sprintf(format, args...)))
}

func (timeline *serveProcessTimeline) String() string {
	timeline.mu.Lock()
	defer timeline.mu.Unlock()
	return strings.Join(timeline.entries, "\n")
}

type serveProcessRecorder struct {
	mu       sync.Mutex
	timeline *serveProcessTimeline
	token    string
	raw      strings.Builder
	pending  strings.Builder
	ready    chan string
}

// Write is called by os/exec's internal copier goroutines, which may split a
// line across multiple writes (or merge several lines into one). Complete
// lines are reassembled across writes and only then logged/redacted and
// checked for readiness; any unfinished tail is retained in pending until
// the next Write supplies the rest. cmd.Wait synchronizes those copier
// goroutines before returning, so after Wait no further Writes occur and
// FlushPending is the single safe moment to log the final tail.
func (recorder *serveProcessRecorder) Write(p []byte) (int, error) {
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	recorder.raw.Write(p)
	recorder.pending.Write(p)
	for {
		buffered := recorder.pending.String()
		index := strings.IndexByte(buffered, '\n')
		if index < 0 {
			break
		}
		line := strings.TrimRight(buffered[:index], "\r")
		recorder.pending.Reset()
		recorder.pending.WriteString(buffered[index+1:])
		recorder.handleLine(line)
	}
	return len(p), nil
}

// handleLine must be called with recorder.mu held.
func (recorder *serveProcessRecorder) handleLine(line string) {
	if line == "" {
		return
	}
	redactedLine := strings.ReplaceAll(line, recorder.token, "[REDACTED]")
	if _, secret, ok := strings.Cut(recorder.token, "."); ok {
		redactedLine = strings.ReplaceAll(redactedLine, secret, "[REDACTED]")
	}
	recorder.timeline.recordf("child stderr: %s", redactedLine)
	if strings.HasPrefix(line, "rush serve: listening on ") {
		address := strings.TrimPrefix(line, "rush serve: listening on ")
		recorder.timeline.recordf("serve reported listener address %s", address)
		select {
		case recorder.ready <- address:
		default:
		}
	}
}

// FlushPending logs any buffered trailing bytes (a last line without a
// trailing newline) as a complete line. It is called only after cmd.Wait
// has returned, which guarantees all os/exec copier writes are done.
func (recorder *serveProcessRecorder) FlushPending() {
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	if recorder.pending.Len() == 0 {
		return
	}
	recorder.handleLine(recorder.pending.String())
	recorder.pending.Reset()
}

func (recorder *serveProcessRecorder) String() string {
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	return recorder.raw.String()
}

// RedactedString returns the full captured stderr with the token and its
// secret tail redacted, matching handleLine's redaction, preserving lines.
func (recorder *serveProcessRecorder) RedactedString() string {
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	redacted := strings.ReplaceAll(recorder.raw.String(), recorder.token, "[REDACTED]")
	if _, secret, ok := strings.Cut(recorder.token, "."); ok {
		redacted = strings.ReplaceAll(redacted, secret, "[REDACTED]")
	}
	return redacted
}

func TestExecuteServeAPIProcessHelper(t *testing.T) {
	if os.Getenv(serveProcessHelperEnv) != "1" {
		t.Skip("subprocess helper; exercised by TestExecuteServeAPIRealProcess")
	}
	serve.InjectStdinInterrupt(t)
	var args []string
	if err := json.Unmarshal([]byte(os.Getenv(serveProcessHelperEnv+"_ARGS")), &args); err != nil {
		t.Fatal(err)
	}
	if err := cmdtest.TrustProject(args); err != nil {
		t.Fatal(err)
	}
	os.Args = append([]string{"rush"}, args...)
	cli.Execute()
	os.Exit(0)
}

func TestExecuteServeAPIRealProcess(t *testing.T) {
	timeline := newServeProcessTimeline()
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("serve process timeline:\n%s", timeline.String())
		}
	})
	timeline.recordf("test started")
	base := t.TempDir()
	globalDir := filepath.Join(base, "global")
	dataDir := filepath.Join(base, "data")
	configDir := filepath.Join(base, "config")
	t.Setenv("RUSH_GLOBAL_DIR", globalDir)
	t.Setenv("RUSH_GLOBAL_DATA", dataDir)
	t.Setenv("RUSH_GLOBAL_CONFIG", configDir)
	cwd := filepath.Join(base, "workspace")
	if err := os.MkdirAll(cwd, 0o700); err != nil {
		t.Fatal(err)
	}
	token, _, err := config.GlobalAPITokenStore().CreateAPIToken("serve-process", []string{"read"}, "ask", nil)
	if err != nil {
		t.Fatal(err)
	}
	args, err := json.Marshal([]string{"serve", "--cwd", cwd, "--listen", "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), serveTestWait)
	defer cancel()
	cmd := platform.Command(ctx, executable, "-test.run=^TestExecuteServeAPIProcessHelper$")
	cmd.Dir = cwd
	cmd.Env = cleanExecuteHelperEnv(os.Environ())
	cmd.Env = append(cmd.Env,
		serveProcessHelperEnv+"=1", serveProcessHelperEnv+"_ARGS="+string(args),
		"RUSH_GLOBAL_DIR="+globalDir, "RUSH_GLOBAL_DATA="+dataDir, "RUSH_GLOBAL_CONFIG="+configDir,
		"XDG_CONFIG_HOME="+filepath.Join(base, "xdg-config"), "XDG_DATA_HOME="+filepath.Join(base, "xdg-data"),
		"HOME="+filepath.Join(base, "home"), "USERPROFILE="+filepath.Join(base, "userprofile"),
	)
	stdoutRecorder := &serveProcessRecorder{timeline: timeline, token: token, ready: make(chan string, 1)}
	stderrRecorder := &serveProcessRecorder{timeline: timeline, token: token, ready: make(chan string, 1)}
	cmd.Stdout = stdoutRecorder
	cmd.Stderr = stderrRecorder
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	timeline.recordf("serve child process started")
	ready := stderrRecorder.ready
	exit := make(chan error, 1)
	go func() {
		// cmd.Wait closes the os/exec pipe copiers after the child exits
		// and joins their goroutines before returning; writer (pipe read)
		// errors are surfaced through this error, and after Wait returns
		// no further recorder Writes can occur.
		err := cmd.Wait()
		stdoutRecorder.FlushPending()
		stderrRecorder.FlushPending()
		timeline.recordf("serve child exited: %v", err)
		exit <- err
	}()
	var address string
	select {
	case address = <-ready:
		timeline.recordf("test received serve address %s", address)
	case err := <-exit:
		t.Fatalf("serve exited before readiness: %v; stderr=%q", err, stderrRecorder.RedactedString())
	case <-ctx.Done():
		t.Fatal("timed out waiting for serve readiness")
	}
	client := &http.Client{Timeout: serveTestWait}
	requestWithTimeout := func(uri, bearer string, wait time.Duration) (int, []byte, error) {
		t.Helper()
		requestCtx, requestCancel := context.WithTimeout(ctx, wait)
		defer requestCancel()
		timeline.recordf("HTTP GET %s started", uri)
		req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, "http://"+address+uri, nil)
		if err != nil {
			return 0, nil, err
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, err := client.Do(req)
		if err != nil {
			timeline.recordf("HTTP GET %s failed: %v", uri, err)
			return 0, nil, err
		}
		body, readErr := io.ReadAll(resp.Body)
		closeErr := resp.Body.Close()
		if readErr != nil || closeErr != nil {
			err = errors.Join(readErr, closeErr)
			timeline.recordf("HTTP GET %s response read/close failed: %v", uri, err)
			return resp.StatusCode, body, err
		}
		timeline.recordf("HTTP GET %s completed with status %d", uri, resp.StatusCode)
		return resp.StatusCode, body, nil
	}
	request := func(uri, bearer string) (int, []byte, error) {
		return requestWithTimeout(uri, bearer, serveTestWait)
	}
	// Observed code facts: the listener is already bound by net.Listen before
	// the ready "listening on" line is emitted, and ServeListener invokes the
	// onReady hook before calling srv.Serve, so readiness output alone does not
	// establish that the HTTP Serve loop has started. The original health
	// request shared the existing 45s deadline and the historical failure was
	// not reproduced, so that ordering alone does not explain the historical
	// failure. The retry loop below is a bounded probe for actual HTTP
	// readiness, not a likely cause of the historical flake.
	var status int
	var body []byte
	var requestErr error
	for {
		status, body, requestErr = requestWithTimeout("/api/v1/health", "", time.Second)
		if requestErr == nil {
			if status != http.StatusOK || string(body) != "{\"status\":\"ok\"}\n" {
				t.Fatalf("health = %d %q", status, body)
			}
			timeline.recordf("health endpoint confirmed HTTP readiness")
			break
		}
		if ctx.Err() != nil {
			t.Fatalf("timed out waiting for health readiness: error=%v", requestErr)
		}
		timeline.recordf("health readiness connection not ready yet: %v", requestErr)
		select {
		case <-ctx.Done():
		case <-time.After(25 * time.Millisecond):
		}
	}
	status, body, err = request("/api/v1/version", token)
	if err != nil {
		t.Fatalf("version request: %v", err)
	}
	var versionResponse struct {
		Version string `json:"version"`
	}
	if status != http.StatusOK || json.Unmarshal(body, &versionResponse) != nil || versionResponse.Version != version.VersionLine() {
		t.Fatalf("version = %d %q, expected version %q", status, body, version.VersionLine())
	}
	status, _, err = request("/api/v1/version", "")
	if err != nil {
		t.Fatalf("unauthenticated version request: %v", err)
	}
	if status != http.StatusUnauthorized {
		t.Fatalf("unauthenticated version status = %d", status)
	}
	if _, err := stdin.Write([]byte{1}); err != nil {
		t.Fatal(err)
	}
	timeline.recordf("sent stdin interrupt byte")
	if err := stdin.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
		t.Fatal(err)
	}
	select {
	case err := <-exit:
		// cmd.Wait synchronized the os/exec copier goroutines and the exit
		// goroutine flushed both recorders' pending tails before sending,
		// so the recorders are fully drained here.
		if err != nil {
			t.Fatalf("serve exit: %v; stderr=%q", err, stderrRecorder.RedactedString())
		}
		timeline.recordf("serve exited cleanly after interrupt; stdout/stderr drained")
	case <-ctx.Done():
		t.Fatal("timed out waiting for clean serve exit")
	}
	capturedStderr := stderrRecorder.String()
	if strings.Contains(capturedStderr, token) || strings.Contains(capturedStderr, token[strings.IndexByte(token, '.')+1:]) {
		t.Fatal("token plaintext or secret appeared on stderr")
	}
	timeline.recordf("completed health, auth, shutdown, stream drain, and secret checks")
}
