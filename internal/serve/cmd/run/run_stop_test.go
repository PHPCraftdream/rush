package run

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/app"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/config/domains/datadir"
	rushlog "github.com/PHPCraftdream/rush/internal/kit/diag/log"
	stopctl "github.com/PHPCraftdream/rush/internal/kit/fs/stopcontrol"
	"github.com/PHPCraftdream/rush/internal/kit/sys/platform"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

func TestLocalStopUsesLinkedWorktreeDataDirectory(t *testing.T) {
	restore := datadir.SetDataDirRedirectionOverride(1)
	t.Cleanup(restore)
	base := t.TempDir()
	main := filepath.Join(base, "main")
	linked := filepath.Join(base, "linked")
	restoreExecutable := datadir.SetOSExecutablePathForTest("C:/Program Files/Rush/rush.exe")
	t.Cleanup(restoreExecutable)
	global, globalConfig := t.TempDir(), t.TempDir()
	t.Setenv("RUSH_GLOBAL_DATA", global)
	t.Setenv("RUSH_GLOBAL_CONFIG", globalConfig)
	t.Setenv("RUSH_GLOBAL_DIR", "")

	require.NoError(t, os.MkdirAll(main, 0o755))
	gitRun := func(dir string, args ...string) string {
		t.Helper()
		cmd := platform.Command(context.Background(), "git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v failed: %s", args, out)
		return strings.TrimSpace(string(out))
	}
	gitRun(main, "init", "-q")
	gitRun(main, "config", "user.email", "test@example.com")
	gitRun(main, "config", "user.name", "test")
	require.NoError(t, os.WriteFile(filepath.Join(main, "README.md"), []byte("test\n"), 0o644))
	gitRun(main, "add", ".")
	gitRun(main, "commit", "-q", "-m", "init")
	gitRun(main, "worktree", "add", "-q", linked, "-b", "feature")

	mainDataDir := filepath.Join(main, ".rush")
	globalMarker := filepath.Join(mainDataDir, "global-marker")
	require.NoError(t, os.MkdirAll(mainDataDir, 0o700))
	require.NoError(t, os.WriteFile(globalMarker, []byte("shared data directory\n"), 0o600))

	resolved, err := config.ResolveDataDirectory(linked, "")
	require.NoError(t, err)
	wantDataDir := filepath.Join(main, ".rush")
	// Identity, not string equality: a Windows temp path may use an 8.3 short name.
	wantInfo, err := os.Stat(wantDataDir)
	require.NoError(t, err)
	gotInfo, err := os.Stat(resolved)
	require.NoError(t, err)
	require.True(t, os.SameFile(wantInfo, gotInfo), "resolved data directory %s must be the main checkout data directory %s", resolved, wantDataDir)
	end := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	require.NoError(t, stopctl.Write(resolved, stopctl.Stop{
		End: end, Reason: "linked worktree maintenance", CreatedAt: time.Now().UTC().Truncate(time.Second), Scope: "local",
	}))

	cmd := &cobra.Command{SilenceErrors: true}
	cmd.Flags().Bool("json", false, "")
	err = CheckLocalStop(cmd, linked, "")
	var refusal StopError
	require.ErrorAs(t, err, &refusal)
	require.Equal(t, 75, refusal.ExitCode())
	require.Contains(t, refusal.Error(), ": linked worktree maintenance")

	// The linked worktree shares the main checkout's data directory; resolving
	// from either root must choose that same directory.
	mainDataDir, err = config.ResolveDataDirectory(main, "")
	require.NoError(t, err)
	mainInfo, err := os.Stat(mainDataDir)
	require.NoError(t, err)
	require.True(t, os.SameFile(mainInfo, gotInfo), "resolving from the main checkout must give the same data directory (%s vs %s)", mainDataDir, resolved)
}

func TestCheckNewWorkRelativeCwdDoesNotChangeProcessDirectory(t *testing.T) {
	base := t.TempDir()
	workspace := filepath.Join(base, "workspace")
	require.NoError(t, os.Mkdir(workspace, 0o700))
	global, globalConfig := t.TempDir(), t.TempDir()
	t.Setenv("RUSH_GLOBAL_DATA", global)
	t.Setenv("RUSH_GLOBAL_CONFIG", globalConfig)
	t.Setenv("RUSH_GLOBAL_DIR", "")
	old, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(base))
	t.Cleanup(func() { _ = os.Chdir(old) })
	before, err := os.Getwd()
	require.NoError(t, err)

	cmd := &cobra.Command{SilenceErrors: true}
	cmd.Flags().Bool("json", false, "")
	cmd.Flags().String("cwd", "workspace", "")
	cmd.Flags().String("data-dir", "", "")
	require.NoError(t, CheckNewWork(cmd))
	after, err := os.Getwd()
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestCheckLocalStopAtFinalWorktreeDataDir(t *testing.T) {
	global, globalConfig := t.TempDir(), t.TempDir()
	t.Setenv("RUSH_GLOBAL_DATA", global)
	t.Setenv("RUSH_GLOBAL_CONFIG", globalConfig)
	t.Setenv("RUSH_GLOBAL_DIR", "")
	dataDir := t.TempDir()
	end := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	require.NoError(t, stopctl.Write(dataDir, stopctl.Stop{
		End: end, Reason: "worktree maintenance", CreatedAt: time.Now().UTC().Truncate(time.Second), Scope: "local",
	}))
	cmd := &cobra.Command{SilenceErrors: true}
	cmd.Flags().Bool("json", false, "")
	err := CheckStopAtDataDir(cmd, dataDir)
	var refusal StopError
	require.ErrorAs(t, err, &refusal)
	require.Equal(t, 75, refusal.ExitCode())
	require.Contains(t, refusal.Error(), ": worktree maintenance")
}

func TestRunWithFinalStopCheckRefusesLateStopBeforeModelCall(t *testing.T) {
	dataDir := t.TempDir()
	cmd := &cobra.Command{SilenceErrors: true}
	cmd.Flags().Bool("json", true, "")
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	calls := 0

	_, err := runWithFinalStopCheck(cmd, dataDir, func() {
		end := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
		require.NoError(t, stopctl.Write(dataDir, stopctl.Stop{
			End: end, Reason: "late maintenance", CreatedAt: time.Now().UTC().Truncate(time.Second), Scope: "local",
		}))
	}, func() (*app.RunResult, error) {
		calls++
		return nil, nil
	})

	var refusal StopError
	require.ErrorAs(t, err, &refusal)
	require.Equal(t, 75, refusal.ExitCode())
	require.True(t, refusal.JSON)
	require.Equal(t, 0, calls)
	var envelope struct {
		ExitReason string `json:"exit_reason"`
		Error      string `json:"error"`
	}
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &envelope))
	require.Equal(t, "stopped", envelope.ExitReason)
	require.Equal(t, refusal.Error(), envelope.Error)
}

func TestRunCmdRunERefusesBeforeRunSetup(t *testing.T) {
	// Production-only revert check: removing CheckNewWork from NewRunCmd's
	// RunE reaches setup/provider initialization instead of returning this refusal.
	workspace := t.TempDir()
	global := t.TempDir()
	globalConfig := t.TempDir()
	t.Setenv("RUSH_GLOBAL_DATA", global)
	t.Setenv("RUSH_GLOBAL_CONFIG", globalConfig)
	t.Setenv("RUSH_GLOBAL_DIR", "")
	old, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(workspace))
	t.Cleanup(func() { _ = os.Chdir(old) })

	end := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	require.NoError(t, stopctl.Write(filepath.Join(workspace, ".rush"), stopctl.Stop{
		End: end, Reason: "maintenance", CreatedAt: time.Now().UTC().Truncate(time.Second), Scope: "local",
	}))
	wantMessage := "rush is stopped until " + end.Local().Format(time.RFC3339) + ": maintenance"

	cmd := NewRunCmd()
	require.NoError(t, cmd.Flags().Set("json", "true"))
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	err = cmd.RunE(cmd, nil)
	var refusal StopError
	require.ErrorAs(t, err, &refusal)
	require.Equal(t, wantMessage, refusal.Error())
	require.Equal(t, 75, refusal.ExitCode())
	require.True(t, refusal.JSON)

	var envelope struct {
		SessionID  string         `json:"session_id"`
		ExitReason string         `json:"exit_reason"`
		FinalText  string         `json:"final_text"`
		Error      string         `json:"error"`
		ToolCalls  []any          `json:"tool_calls"`
		Usage      map[string]any `json:"usage"`
		DurationMS int64          `json:"duration_ms"`
	}
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &envelope))
	require.Equal(t, "stopped", envelope.ExitReason)
	require.Equal(t, wantMessage, envelope.Error)
	require.Empty(t, envelope.SessionID)
	require.Empty(t, envelope.FinalText)
	require.NotNil(t, envelope.ToolCalls)
	require.Contains(t, envelope.Usage, "delta_tokens")
	require.Contains(t, envelope.Usage, "delta_cost_usd")
}

// fakeProviderRun is the outcome of one RunE call against the fake provider.
type fakeProviderRun struct {
	requests int32
	output   string
	dataDir  string
	global   string
	rerun    func() fakeProviderRun
	err      error
}

// runWithFakeProvider drives the real RunE against a workspace whose only
// provider is a local server that counts requests, and returns the request
// count with RunE's error. seam is installed as lateStopSeam for the call.
func runWithFakeProvider(t *testing.T, seam func(dataDir string)) fakeProviderRun {
	return runWithFakeProviderHandler(t, "", seam, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":{"message":"fake provider"}}`, http.StatusBadRequest)
	}))
}

func runWithFakeProviderHandler(t *testing.T, sessionID string, seam func(dataDir string), handler http.Handler) fakeProviderRun {
	return runWithFakeProviderHandlerRole(t, sessionID, "fast", seam, handler)
}

func runWithFakeProviderHandlerRole(t *testing.T, sessionID, role string, seam func(dataDir string), handler http.Handler) fakeProviderRun {
	t.Helper()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	workspace, global, globalConfig := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("RUSH_GLOBAL_DATA", global)
	t.Setenv("RUSH_GLOBAL_CONFIG", globalConfig)
	t.Setenv("RUSH_GLOBAL_DIR", "")
	dataDir := filepath.Join(workspace, ".rush")
	require.NoError(t, os.MkdirAll(dataDir, 0o700))
	fixture := fmt.Sprintf(`{"options":{"disable_default_providers":true},"providers":{"local":{"id":"local","name":"Local","type":"openai-compat","base_url":%q,"api_key":"test-only","discover_models":false,"models":[{"id":"m","name":"M","context_window":200000,"default_max_tokens":128}]}},"models":{"smart":{"provider":"local","model":"m"},"fast":{"provider":"local","model":"m"}}}`, server.URL)
	require.NoError(t, os.WriteFile(filepath.Join(dataDir, "rush.json"), []byte(fixture), 0o600))
	old, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(workspace))
	t.Cleanup(func() { _ = os.Chdir(old) })
	// Pre-initialise the once-only logger so setup does not open rush.log
	// inside the temp directory (the handle would block its cleanup on Windows).
	rushlog.Setup("", false)
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	if !cmdkit.LoadOptionsInstalled() {
		cmdkit.UseCommandLoadOptions(func(*cobra.Command) []config.LoadOption { return nil })
		t.Cleanup(func() { cmdkit.UseCommandLoadOptions(nil) })
	}
	lateStopSeam = func() { seam(dataDir) }
	t.Cleanup(func() { lateStopSeam = nil })

	run := func() fakeProviderRun {
		cmd := NewRunCmd()
		cmd.Flags().String("cwd", workspace, "")
		cmd.Flags().String("data-dir", dataDir, "")
		if role == "smart" {
			require.NoError(t, cmd.Flags().Set("stream", "true"))
		} else {
			require.NoError(t, cmd.Flags().Set("json", "true"))
		}
		if sessionID != "" {
			require.NoError(t, cmd.Flags().Set("session", sessionID))
		}
		require.NoError(t, cmd.Flags().Set("role", role))
		require.NoError(t, cmd.Flags().Set("agents", "agent-allow"))
		var stdout bytes.Buffer
		cmd.SetOut(&stdout)
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetContext(t.Context())
		runErr := cmd.RunE(cmd, []string{"hello"})
		return fakeProviderRun{requests: requests.Load(), output: stdout.String(), err: runErr}
	}
	first := run()
	first.dataDir, first.global = dataDir, global
	first.rerun = func() fakeProviderRun {
		lateStopSeam = nil
		return run()
	}
	return first
}

func TestRunCmdRunELateStopRefusesBeforeProviderRequest(t *testing.T) {
	// Control: without a stop the same RunE reaches the provider, so a zero
	// request count below cannot come from a fixture that never gets that far.
	control := runWithFakeProvider(t, func(string) {})
	sent, err := control.requests, control.err
	var refusal StopError
	require.False(t, errors.As(err, &refusal), "control run must not be refused: %v", err)
	require.Positive(t, sent, "control run must reach the provider: %v", err)

	// Production-only revert check: calling the model without
	// runWithFinalStopCheck in RunE sends a request and returns no StopError.
	late := runWithFakeProvider(t, func(dataDir string) {
		require.NoError(t, stopctl.Write(dataDir, stopctl.Stop{
			End: time.Now().Add(time.Hour).UTC().Truncate(time.Second), Reason: "late maintenance",
			CreatedAt: time.Now().UTC().Truncate(time.Second), Scope: "local",
		}))
	})
	sent, err = late.requests, late.err
	require.ErrorAs(t, err, &refusal)
	require.Equal(t, 75, refusal.ExitCode())
	require.Contains(t, refusal.Error(), ": late maintenance")
	require.Zero(t, sent, "a stop set after the early check must prevent every provider request")
}

func TestRunCmdEarlyStopOutWithoutJSONIsQuietAndSynthesized(t *testing.T) {
	// Breaking edit: pass cmd.OutOrStdout instead of io.Discard to WriteEarlyStop.
	fx := newSlotFixture(t, nil)
	require.NoError(t, stopctl.Write(fx.dataDir, stopctl.Stop{
		End: time.Now().Add(time.Hour).UTC().Truncate(time.Second), Reason: "early maintenance",
		CreatedAt: time.Now().UTC().Truncate(time.Second), Scope: "local",
	}))
	out := filepath.Join(t.TempDir(), "result.json")
	previous := []byte(`{"exit_reason":"old result"}`)
	require.NoError(t, os.WriteFile(out, previous, 0o600))

	stdout, runErr := fx.runSlotOnce(t, []string{"--json", "false", "--quiet", "--out", out}, nil, "must not run")
	var refusal StopError
	require.ErrorAs(t, runErr, &refusal)
	require.Equal(t, 75, refusal.ExitCode())
	require.False(t, refusal.JSON)
	require.Empty(t, stdout)

	saved, err := os.ReadFile(out)
	require.NoError(t, err)
	var envelope struct {
		ExitReason  string `json:"exit_reason"`
		ExitCode    int    `json:"exit_code"`
		Synthesized bool   `json:"synthesized"`
	}
	require.NoError(t, json.Unmarshal(saved, &envelope))
	require.Equal(t, "stopped", envelope.ExitReason)
	require.Equal(t, 75, envelope.ExitCode)
	require.True(t, envelope.Synthesized)

	entries, err := os.ReadDir(filepath.Dir(out))
	require.NoError(t, err)
	require.Len(t, entries, 2)
	archived, err := os.ReadFile(filepath.Join(filepath.Dir(out), entries[0].Name()))
	require.NoError(t, err)
	if entries[0].Name() == filepath.Base(out) {
		archived, err = os.ReadFile(filepath.Join(filepath.Dir(out), entries[1].Name()))
		require.NoError(t, err)
	}
	require.Equal(t, previous, archived)
	require.Zero(t, fx.requests(), "early stop must not reach a provider")
}

// Breaking edit: call refuseNewWork instead of refuseEarlyNewWork in CheckNewWork.
func TestRunCmdEarlyStopWritesOutBeforeSetup(t *testing.T) {
	for _, tc := range []struct {
		name     string
		previous bool
	}{
		{name: "archives prior output", previous: true},
		{name: "creates missing output"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newSlotFixture(t, nil)
			t.Setenv("RUSH_MAX_RUNS", "1")
			end := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
			require.NoError(t, stopctl.Write(fx.dataDir, stopctl.Stop{
				End: end, Reason: "early maintenance", CreatedAt: time.Now().UTC().Truncate(time.Second), Scope: "local",
			}))

			out := filepath.Join(t.TempDir(), "result.json")
			previous := []byte(`{"exit_reason":"old result"}`)
			if tc.previous {
				require.NoError(t, os.WriteFile(out, previous, 0o600))
			}
			stdout, runErr := fx.runSlotOnce(t, []string{"--out", out}, nil, "must not run")

			var refusal StopError
			require.ErrorAs(t, runErr, &refusal)
			require.Equal(t, 75, refusal.ExitCode())
			require.True(t, refusal.JSON)
			require.Equal(t, 1, strings.Count(stdout, "\n"))
			var envelope struct {
				ExitReason string `json:"exit_reason"`
				Error      string `json:"error"`
			}
			require.NoError(t, json.Unmarshal([]byte(stdout), &envelope))
			require.Equal(t, "stopped", envelope.ExitReason)
			require.Contains(t, envelope.Error, "early maintenance")

			saved, err := os.ReadFile(out)
			require.NoError(t, err)
			require.Equal(t, stdout, string(saved), "custom Cobra stdout and --out must match exactly")
			entries, err := os.ReadDir(filepath.Dir(out))
			require.NoError(t, err)
			archives := 0
			for _, entry := range entries {
				if entry.Name() != filepath.Base(out) && strings.HasPrefix(entry.Name(), "result.") && strings.HasSuffix(entry.Name(), ".json") {
					archives++
					archived, readErr := os.ReadFile(filepath.Join(filepath.Dir(out), entry.Name()))
					require.NoError(t, readErr)
					require.Equal(t, previous, archived)
				}
			}
			if tc.previous {
				require.Equal(t, 1, archives)
			} else {
				require.Zero(t, archives)
			}
			require.Zero(t, fx.requests(), "early stop must not reach a provider")
			_, err = os.Stat(fx.gateDir)
			require.ErrorIs(t, err, os.ErrNotExist, "early stop must not acquire or create the run-slot gate")
			_, err = os.Stat(filepath.Join(fx.workspace, "worktrees"))
			require.ErrorIs(t, err, os.ErrNotExist)
		})
	}

	// Breaking edit: archive before the file is opened for writing in WriteEarlyStop.
	t.Run("read-only output leaves no archive", func(t *testing.T) {
		fx := newSlotFixture(t, nil)
		require.NoError(t, stopctl.Write(fx.dataDir, stopctl.Stop{
			End: time.Now().Add(time.Hour).UTC().Truncate(time.Second), Reason: "early maintenance",
			CreatedAt: time.Now().UTC().Truncate(time.Second), Scope: "local",
		}))
		out := filepath.Join(t.TempDir(), "result.json")
		require.NoError(t, os.WriteFile(out, []byte("old"), 0o400))
		t.Cleanup(func() { _ = os.Chmod(out, 0o600) })
		if f, err := os.OpenFile(out, os.O_WRONLY, 0); err == nil {
			_ = f.Close()
			t.Skip("this user can write a read-only file")
		}
		stdout, runErr := fx.runSlotOnce(t, []string{"--out", out}, nil, "must not run")
		require.Error(t, runErr)
		require.Empty(t, stdout)
		entries, err := os.ReadDir(filepath.Dir(out))
		require.NoError(t, err)
		require.Len(t, entries, 1)
	})

	t.Run("invalid path leaves output unchanged", func(t *testing.T) {
		fx := newSlotFixture(t, nil)
		t.Setenv("RUSH_MAX_RUNS", "1")
		end := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
		require.NoError(t, stopctl.Write(fx.dataDir, stopctl.Stop{
			End: end, Reason: "early maintenance", CreatedAt: time.Now().UTC().Truncate(time.Second), Scope: "local",
		}))
		outDir := t.TempDir()
		const sentinel = "existing.json"
		previous := []byte(`{"exit_reason":"old result"}`)
		require.NoError(t, os.WriteFile(filepath.Join(outDir, sentinel), previous, 0o600))
		stdout, runErr := fx.runSlotOnce(t, []string{"--out", outDir}, nil, "must not run")
		require.Error(t, runErr)
		require.Empty(t, stdout)
		saved, err := os.ReadFile(filepath.Join(outDir, sentinel))
		require.NoError(t, err)
		require.Equal(t, previous, saved)
		entries, err := os.ReadDir(outDir)
		require.NoError(t, err)
		require.Len(t, entries, 1)
		require.Equal(t, sentinel, entries[0].Name())
		require.Zero(t, fx.requests(), "early stop must not reach a provider")
		_, err = os.Stat(fx.gateDir)
		require.ErrorIs(t, err, os.ErrNotExist, "early stop must not acquire or create the run-slot gate")
		_, err = os.Stat(filepath.Join(fx.workspace, "worktrees"))
		require.ErrorIs(t, err, os.ErrNotExist)
	})
}

func TestRunCmdRunELateStopDuringProviderStream(t *testing.T) {
	// The provider yields a partial text response, then holds the stream open
	// until RunE's stop watcher cancels the request.
	var dataDir string
	var providerRequests atomic.Int32
	var requestBodies []string
	var requestMu sync.Mutex
	canceled := make(chan struct{}, 1)
	provider := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, readErr := io.ReadAll(r.Body)
		if readErr != nil {
			t.Errorf("read provider request: %v", readErr)
		}
		var payload struct {
			Tools []struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tools"`
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Errorf("decode provider request: %v", err)
		}
		if len(payload.Tools) == 0 {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"id\":\"title\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"title\"},\"finish_reason\":null}]}\n\ndata: {\"id\":\"title\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			return
		}
		requestNo := providerRequests.Add(1)
		requestMu.Lock()
		requestBodies = append(requestBodies, string(body))
		requestMu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		if requestNo == 1 {
			_, _ = io.WriteString(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"partial response\"},\"finish_reason\":null}]}\n\n")
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			if err := stopctl.Write(dataDir, stopctl.Stop{
				End: time.Now().Add(time.Hour).UTC().Truncate(time.Second), Reason: "between steps",
				CreatedAt: time.Now().UTC().Truncate(time.Second), Scope: "local",
			}); err != nil {
				t.Errorf("write provider-response stop: %v", err)
			}
			select {
			case <-r.Context().Done():
				canceled <- struct{}{}
			case <-time.After(5 * time.Second):
				t.Error("provider stream was not canceled after the stop was written")
			}
			return
		}
		_, _ = io.WriteString(w, "data: {\"id\":\"c2\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"resumed\"},\"finish_reason\":null}]}\n\ndata: {\"id\":\"c2\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	})
	streamed := runWithFakeProviderHandlerRole(t, "", "smart", func(path string) { dataDir = path }, provider)
	sent, err, output := streamed.requests, streamed.err, streamed.output
	dataDir = streamed.dataDir
	var refusal StopError
	require.ErrorAs(t, err, &refusal)
	require.Equal(t, 75, refusal.ExitCode())
	require.Equal(t, int32(1), providerRequests.Load(), "only one model request is allowed before stop refusal; bodies: %q", requestBodies)
	require.Equal(t, int32(2), sent, "the fake provider receives one title request and one model request")
	require.Len(t, requestBodies, 1, "the stopped run must not retry the provider")
	var firstRequest struct {
		Tools []struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		} `json:"tools"`
	}
	require.NoError(t, json.Unmarshal([]byte(requestBodies[0]), &firstRequest))
	var toolNames []string
	for _, tool := range firstRequest.Tools {
		toolNames = append(toolNames, tool.Function.Name)
	}
	require.Contains(t, toolNames, "rush_info", "scripted built-in tool must be present in actual request")
	select {
	case <-canceled:
	default:
		t.Fatal("provider request was not canceled")
	}
	require.Contains(t, output, "partial response")
	stop, active, checkErr := stopctl.Check(dataDir)
	require.NoError(t, checkErr)
	require.True(t, active)
	wantStopText := stopctl.Format(stop)
	require.Equal(t, "run did not complete cleanly (stopped): "+wantStopText, refusal.Error())
	require.FileExists(t, filepath.Join(dataDir, "rush.json"))
}

func TestCheckNewWorkGlobalStopPrecedesMalformedWorkspaceConfig(t *testing.T) {
	workspace := t.TempDir()
	global := t.TempDir()
	globalConfig := t.TempDir()
	t.Setenv("RUSH_GLOBAL_DATA", global)
	t.Setenv("RUSH_GLOBAL_CONFIG", globalConfig)
	t.Setenv("RUSH_GLOBAL_DIR", "")
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "rush.json"), []byte("{malformed"), 0o600))

	end := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	require.NoError(t, stopctl.Write(global, stopctl.Stop{
		End: end, Reason: "global maintenance", CreatedAt: time.Now().UTC().Truncate(time.Second), Scope: "global",
	}))

	cmd := &cobra.Command{SilenceErrors: true}
	cmd.Flags().Bool("json", false, "")
	cmd.Flags().String("cwd", workspace, "")
	cmd.Flags().String("data-dir", "", "")
	err := CheckNewWork(cmd)
	require.Error(t, err)
	var refusal StopError
	require.ErrorAs(t, err, &refusal)
	require.Equal(t, 75, refusal.ExitCode())
	require.Equal(t, "rush is stopped until "+end.Local().Format(time.RFC3339)+": global maintenance", refusal.Error())
}

func TestCheckNewWorkMalformedGlobalStopIsUnreadable(t *testing.T) {
	global := t.TempDir()
	globalConfig := t.TempDir()
	t.Setenv("RUSH_GLOBAL_DATA", global)
	t.Setenv("RUSH_GLOBAL_CONFIG", globalConfig)
	t.Setenv("RUSH_GLOBAL_DIR", "")
	require.NoError(t, os.WriteFile(filepath.Join(global, stopctl.FileName), []byte("{malformed"), 0o600))

	cmd := &cobra.Command{SilenceErrors: true}
	cmd.Flags().Bool("json", false, "")
	cmd.Flags().String("cwd", t.TempDir(), "")
	cmd.Flags().String("data-dir", "", "")
	err := CheckNewWork(cmd)
	require.Error(t, err)
	var refusal StopError
	require.ErrorAs(t, err, &refusal)
	require.Equal(t, 75, refusal.ExitCode())
	require.Contains(t, refusal.Error(), ": unreadable")
}

func TestCheckNewWorkWorktreeSkipsMainLocalStopButChecksGlobal(t *testing.T) {
	workspace := t.TempDir()
	global := t.TempDir()
	globalConfig := t.TempDir()
	t.Setenv("RUSH_GLOBAL_DATA", global)
	t.Setenv("RUSH_GLOBAL_CONFIG", globalConfig)
	t.Setenv("RUSH_GLOBAL_DIR", "")
	end := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	require.NoError(t, stopctl.Write(filepath.Join(workspace, ".rush"), stopctl.Stop{
		End: end, Reason: "main checkout maintenance", CreatedAt: time.Now().UTC().Truncate(time.Second), Scope: "local",
	}))

	cmd := &cobra.Command{SilenceErrors: true}
	cmd.Flags().Bool("json", false, "")
	cmd.Flags().String("cwd", workspace, "")
	cmd.Flags().String("data-dir", "", "")
	cmd.Flags().String("worktree", "target", "")
	require.NoError(t, CheckNewWork(cmd))

	globalEnd := time.Now().Add(2 * time.Hour).UTC().Truncate(time.Second)
	require.NoError(t, stopctl.Write(global, stopctl.Stop{
		End: globalEnd, Reason: "global maintenance", CreatedAt: time.Now().UTC().Truncate(time.Second), Scope: "global",
	}))
	err := CheckNewWork(cmd)
	var refusal StopError
	require.ErrorAs(t, err, &refusal)
	require.Contains(t, refusal.Error(), ": global maintenance")
}

func TestCheckNewWorkHonorsCwdAndDataDir(t *testing.T) {
	old, err := os.Getwd()
	require.NoError(t, err)
	base := t.TempDir()
	defer func() { _ = os.Chdir(old) }()
	global := t.TempDir()
	globalConfig := t.TempDir()
	t.Setenv("RUSH_GLOBAL_DATA", global)
	t.Setenv("RUSH_GLOBAL_CONFIG", globalConfig)
	t.Setenv("RUSH_GLOBAL_DIR", "")
	cwd := filepath.Join(base, "workspace")
	require.NoError(t, os.MkdirAll(cwd, 0o700))
	data := filepath.Join(base, "custom")
	end := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	require.NoError(t, stopctl.Write(data, stopctl.Stop{
		End: end, Reason: "custom", CreatedAt: time.Now().UTC().Truncate(time.Second), Scope: "local",
	}))
	cmd := &cobra.Command{SilenceErrors: true}
	cmd.Flags().Bool("json", false, "")
	cmd.Flags().String("cwd", cwd, "")
	cmd.Flags().String("data-dir", data, "")
	checkErr := CheckNewWork(cmd)
	require.Error(t, checkErr)
	require.Contains(t, checkErr.Error(), ": custom")
}
