package apiruns_test

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/config"
	apictl "github.com/PHPCraftdream/rush/internal/serve/cmd/admin/serverctl/api"
	apiruns "github.com/PHPCraftdream/rush/internal/serve/cmd/admin/serverctl/api/runs"
	cliout "github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit/out"
)

// interruptHarness replaces the signal seam so a test can deliver "Ctrl+C":
// os.Interrupt cannot be sent to a Windows test process. The production
// derivation (ctx cancelled while the parent is alive) is what is exercised.
func interruptHarness(t *testing.T) (interrupt func()) {
	t.Helper()
	cancels := make(chan context.CancelFunc, 1)
	apiruns.SetNotifyContextForTest(t, func(parent context.Context, _ ...os.Signal) (context.Context, context.CancelFunc) {
		ctx, cancel := context.WithCancel(parent)
		cancels <- cancel
		return ctx, cancel
	})
	return func() {
		select {
		case cancel := <-cancels:
			cancel()
		case <-time.After(10 * time.Second):
			t.Error("the command never installed its signal context")
		}
	}
}

// runInProcess executes `rush api <args>` against the fake with a profile
// stored in the isolated global config and returns the mapped exit code.
func runInProcess(t *testing.T, url string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("RUSH_GLOBAL_DIR", dir)
	t.Setenv("RUSH_GLOBAL_CONFIG", dir)
	t.Setenv("RUSH_GLOBAL_DATA", dir)
	t.Setenv("RUSH_FAULT_TOKEN", "rush_01234567.0123456789012345678901234567890123456789012")
	if err := config.SetAPIRemote("fault", config.APIRemote{URL: url, TokenEnv: "RUSH_FAULT_TOKEN"}, false); err != nil {
		t.Fatal(err)
	}
	if err := config.SetDefaultAPIRemote("fault"); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	cmd := apictl.NewAPICmd()
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs(args)
	// A bounded context turns a hung command into a failing assertion (exit 5)
	// instead of a test-binary timeout.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err := cmd.ExecuteContext(ctx)
	code, ok := cliout.ErrorExitCode(err, "api")
	if err == nil {
		code, ok = 0, true
	}
	if !ok {
		t.Fatalf("error without an exit code: %v", err)
	}
	return code, out.String(), errOut.String()
}

func waitForFakeCall(t *testing.T, fake *fakeRunServer, method, suffix string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if len(fake.seen(method, suffix)) > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("fake never saw %s %s", method, suffix)
}

func TestAPICLIRunInterruptCancelsRemoteRunAndExits130(t *testing.T) {
	for _, args := range [][]string{{"run", "s1", "x"}, {"run", "s1", "x", "--stream"}} {
		fake := newFakeRunServer(t, "running")
		interrupt := interruptHarness(t)
		go func() {
			waitForFakeCall(t, fake, http.MethodGet, "/runs/r1")
			interrupt()
		}()
		code, _, stderr := runInProcess(t, fake.URL, args...)
		if code != 130 {
			t.Fatalf("%v: exit %d, want 130; stderr=%q", args, code, stderr)
		}
		if got := fake.seen(http.MethodPost, "/runs/r1/cancel"); len(got) != 1 {
			t.Fatalf("%v: remote cancel calls = %d, want 1", args, len(got))
		}
	}
}

func TestAPICLIEventsFollowInterruptExits130WithoutCancellingRuns(t *testing.T) {
	fake := newFakeRunServer(t)
	fake.events = []string{sseFrame(1, "message", `{"n":1}`)}
	interrupt := interruptHarness(t)
	go func() {
		waitForFakeCall(t, fake, http.MethodGet, "/sessions/s1/events")
		interrupt()
	}()
	code, stdout, _ := runInProcess(t, fake.URL, "events", "s1", "--follow", "--idle", "100ms")
	if code != 130 {
		t.Fatalf("exit %d, want 130", code)
	}
	if got := fake.seen(http.MethodPost, "/runs/r1/cancel"); len(got) != 0 {
		t.Fatalf("events cancelled a run: %+v", got)
	}
	_ = stdout
}

// Breaking change: treating HTTP 202 like 200 fabricates empty run IDs in JSON cancellation output.
func TestAPICLICancelJSONPreservesAcceptedAndInactiveShapes(t *testing.T) {
	accepted := newFakeRunServer(t)
	accepted.cancelAccepted = true
	code, stdout, stderr := runInProcess(t, accepted.URL, "runs", "cancel", "r1", "--json")
	if code != 0 || strings.TrimSpace(stdout) != `{"status":202,"state":"running"}` || stderr != "" {
		t.Fatalf("accepted code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	inactive := newFakeRunServer(t)
	code, stdout, stderr = runInProcess(t, inactive.URL, "cancel", "r1", "--json")
	if code != 0 || !strings.Contains(stdout, `"id":"r1"`) || strings.Contains(stdout, `"id":""`) || stderr != "" {
		t.Fatalf("inactive code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}

// TestAPISignalContextDistinguishesSignalFromDeadline pins the contract the
// exit codes rely on: a cancelled parent is never reported as an interrupt.
func TestAPISignalContextDistinguishesSignalFromDeadline(t *testing.T) {
	parent, cancel := context.WithCancel(context.Background())
	ctx, stop, interrupted := apiruns.APISignalContext(parent)
	defer stop()
	if interrupted() {
		t.Fatal("interrupted before anything happened")
	}
	cancel()
	<-ctx.Done()
	if interrupted() {
		t.Fatal("a parent cancellation was reported as an interrupt")
	}
}

// Breaking change: JSON run output must not fetch up to the 10000-message text-history cap.
func TestAPICLIRunJSONSkipsHistoryAndTextFindsLateFinalMessage(t *testing.T) {
	jsonServer := newFakeRunServer(t, "succeeded")
	jsonServer.messageCount = 10001
	jsonServer.finalMessageID = "m-10000"
	code, stdout, stderr := runInProcess(t, jsonServer.URL, "run", "s1", "x", "--json")
	if code != 0 || !strings.Contains(stdout, `"message_id":"m-10000"`) || stderr != "" {
		t.Fatalf("JSON run code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if calls := jsonServer.seen(http.MethodGet, "/sessions/s1/messages"); len(calls) != 0 {
		t.Errorf("JSON run fetched message history: %d calls", len(calls))
	}

	// The first page, and the message behind the old cap of 10000.
	for id, pages := range map[string]int{"m-00000": 1, "m-10000": 51} {
		server := newFakeRunServer(t, "succeeded")
		server.messageCount, server.finalMessageID, server.finalText = 10001, id, "text of "+id
		code, stdout, stderr = runInProcess(t, server.URL, "run", "s1", "x")
		if code != 0 || stdout != "text of "+id+"\n" || stderr != "" {
			t.Fatalf("%s: code=%d stdout=%q stderr=%q", id, code, stdout, stderr)
		}
		if calls := server.seen(http.MethodGet, "/sessions/s1/messages"); len(calls) != pages {
			t.Fatalf("%s: %d message pages, want %d", id, len(calls), pages)
		}
	}
}

// TestAPICLIRunStreamEndsOnRunEventNotOnPolling disables the polling fallback
// (an hour) so only the terminal run EVENT can end the stream.
func TestAPICLIRunStreamEndsOnRunEventNotOnPolling(t *testing.T) {
	apiruns.SetRunStatePollIntervalForTest(t, time.Hour)
	fake := newFakeRunServer(t, "running", "succeeded")
	fake.events = []string{sseFrame(1, "run", `{"state":"running"}`), sseFrame(2, "run", `{"state":"succeeded"}`)}
	code, stdout, stderr := runInProcess(t, fake.URL, "run", "s1", "x", "--stream")
	if code != 0 || !strings.Contains(stdout, `"state":"succeeded"`) {
		t.Fatalf("exit %d stdout=%q stderr=%q", code, stdout, stderr)
	}
}
