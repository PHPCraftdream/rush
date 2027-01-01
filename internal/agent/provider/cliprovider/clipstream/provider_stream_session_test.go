package clipstream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/provider/cliprovider/clipspec"
	"github.com/PHPCraftdream/rush/internal/kit/sync/csync"
)

func TestStreamOutputRetentionIsBounded(t *testing.T) {
	s := &StreamSession{}
	s.appendOutput([]byte("prefix"))
	chunk := strings.Repeat("z", maxRetainedOutputBytes)
	s.appendOutput([]byte(chunk))

	got := s.Output()
	keep := maxRetainedOutputBytes - len(outputTruncationMarker)
	want := "prefix" + chunk[:keep-len("prefix")] + outputTruncationMarker
	if string(got) != want {
		t.Fatalf("retained output does not preserve the prefix of the final chunk: length=%d", len(got))
	}

	s.appendOutput([]byte("later write"))
	again := s.Output()
	if len(again) != maxRetainedOutputBytes || string(again) != want {
		t.Fatalf("retained output changed on writes after truncation: length=%d", len(again))
	}
}

// ── Regression for P3-6: the pipe branch's cmd.Stderr was a plain
// bytes.Buffer, so a runaway CLI's stderr grew the resident capture without
// bound for the whole stream. stderrCapture must cap it while keeping recent
// diagnostics. ──
//
// These tests exercise the REAL StartStream spawn path (no streamProcess
// stub): the child is THIS TEST BINARY re-executed in helper mode via
// -test.run (the fastExitHelperEnv pattern proves a test-binary child
// survives TestMain/testguard), flooding stderr and exiting. The spec has
// NoPTY=false while testDisablePTY is forced true, which — per
// provider_stream.go (`noPTY := m.spec.NoPTY || testDisablePTY`, then the
// `if m.spec.NoPTY {...} else { cmd.Stderr = &stderrBuf ... }` split) — is
// exactly the combination that selects the pipe branch with the attached
// stderrCapture. AlwaysStdin=true routes the prompt over stdin (per
// usePromptStdin: AlwaysStdin short-circuits to useStdin), so PromptFlag
// stays unset and no prompt argument pollutes the child's argv.
//
// Mutation that makes both tests fail: in provider_stream.go's pipe branch,
// delete `cmd.Stderr = &stderrBuf`. stderrCapture then never sees a byte:
// result.Stderr is empty, so BOTH the truncation-marker assertion and the
// final-stderr-suffix assertion fail.
const (
	stderrHelperEnv       = "RUSH_TEST_STDERR_CAPTURE_PAYLOAD"
	stderrHelperTestName  = "TestStderrReexecStderrHelper"
	stderrHelperFinalTail = "FINAL-STDERR-TAIL-9f3a"
)

// stderrFloodReexec runs one real StartStream against a re-executed child of
// THIS test binary that writes payload to stderr and exits 0. It returns the
// stderr the production procHandle.wait surfaced (TrimSpace'd, like the
// legacy path). Shared harness for the two stderrCapture scenarios.
func stderrFloodReexec(t *testing.T, payload string) string {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("locate test binary: %v", err)
	}
	tmpDir := t.TempDir()
	payloadPath := filepath.Join(tmpDir, "stderr-payload")
	if err := os.WriteFile(payloadPath, []byte(payload), 0o644); err != nil {
		t.Fatalf("write stderr payload: %v", err)
	}
	// The child inherits the parent's environment (cmd.Env stays nil), which
	// is how it learns it should run in helper mode and which file to dump.
	t.Setenv(stderrHelperEnv, payloadPath)

	// Force the pipe branch via testDisablePTY (provider_kill_test.go: setting
	// spec.NoPTY instead would select the merged StderrPipe branch, not the
	// cmd.Stderr = &stderrBuf branch under test), with spec.NoPTY left false.
	prevDisablePTY := testDisablePTY
	testDisablePTY = true
	t.Cleanup(func() { testDisablePTY = prevDisablePTY })

	m := &cliModel{spec: CLISpec{
		ModelID: "test-stderr-capture", ModelName: "Test Stderr Capture",
		Binary: self, AlwaysStdin: true,
		BuildArgs: func(bool) []string {
			return []string{"-test.run=^" + stderrHelperTestName + "$"}
		},
	}, workingDir: tmpDir}

	sessCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	s, err := m.StartStream(sessCtx, fantasy.Call{})
	if err != nil {
		t.Fatalf("StartStream() error: %v", err)
	}
	// Drain before Wait: an unconsumed stream leaks the iterStarted waiter and
	// skips visibleCleanup (provider_stream.go's iterStarted goroutine and
	// stream func's deferred visibleCleanup). Full consumption lets the child
	// finish and the deferred cleanup run.
	for range s.Stream() {
	}
	awaitRetained(t, s.Done(), "stderr helper child exit")
	result, err := s.Wait(sessCtx)
	if err != nil {
		t.Fatalf("Wait() error: %v", err)
	}
	if result.Err != nil {
		t.Fatalf("child exited with error: %v", result.Err)
	}
	return result.Stderr
}

// payload larger than the whole budget written in one child Write: exec's
// copy loop may split it across multiple stderrCapture.Write calls, so this
// is the same total-overflow assertion as the flood test, at exactly one
// oversized write per copy.
func TestStderrCaptureRealStreamIsBounded(t *testing.T) {
	payload := strings.Repeat("x", 4096*200) + "\n" + stderrHelperFinalTail // ~800 KiB vs a 256 KiB budget
	stderr := stderrFloodReexec(t, payload)
	if len(stderr) > maxStderrCaptureBytes {
		t.Fatalf("capture exceeded budget: %d bytes", len(stderr))
	}
	if !strings.Contains(stderr, "bytes of stderr truncated") {
		t.Fatalf("truncation marker missing from captured stderr (%d bytes)", len(stderr))
	}
	if !strings.HasSuffix(stderr, stderrHelperFinalTail) {
		t.Fatalf("most recent stderr line was dropped by truncation: tail %q", stderr[max(0, len(stderr)-64):])
	}
}

// total stderr exceeds the whole budget: after exec's copy loop delivers the
// child's (possibly split) writes, at most maxStderrCaptureBytes is retained,
// the truncation marker is present, and the newest tail is intact. The real
// spawn path cannot pin a single stderrCapture.Write call, so this test only
// establishes total overflow from one child write.
func TestStderrCaptureRealStreamLargeFirstWrite(t *testing.T) {
	payload := strings.Repeat("x", maxStderrCaptureBytes) + stderrHelperFinalTail
	stderr := stderrFloodReexec(t, payload)
	if len(stderr) > maxStderrCaptureBytes {
		t.Fatalf("capture exceeded budget: %d bytes", len(stderr))
	}
	if !strings.Contains(stderr, "bytes of stderr truncated") {
		t.Fatalf("truncation marker missing after large first write (%d bytes)", len(stderr))
	}
	if !strings.HasSuffix(stderr, stderrHelperFinalTail) {
		t.Fatalf("tail of a large first write was dropped: tail %q", stderr[max(0, len(stderr)-64):])
	}
}

// stderrFloodReexec's child: re-executed copy of this test binary writing the
// payload file to stderr, then exiting before the framework logs anything.
func TestStderrReexecStderrHelper(t *testing.T) {
	path := os.Getenv(stderrHelperEnv)
	if path == "" {
		t.Skip("stderr helper mode not requested")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintln(os.Stderr, "stderr helper:", err)
		os.Exit(1)
	}
	if _, err := os.Stderr.Write(data); err != nil {
		os.Exit(1)
	}
	os.Exit(0) // exit before the test framework logs a PASS line to stderr
}

func TestRetainedStreamLifetime(t *testing.T) {
	for _, pty := range []bool{false, true} {
		t.Run(fmt.Sprintf("pty=%v", pty), func(t *testing.T) {
			self, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			reader, writer := io.Pipe()
			waitGate := make(chan struct{})
			waitStarted := make(chan struct{})
			drainedStarted := make(chan struct{})
			drainedGate := make(chan struct{})
			killGate := make(chan struct{})
			killStarted := make(chan struct{})
			var kills, cleanups, visible atomic.Int32
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			sentinel := errors.New("late exit")
			m := &cliModel{spec: CLISpec{Binary: self, NoPTY: !pty, BuildArgs: func(bool) []string { return nil }}, streamProcess: func(noPTY bool, _ []string) procHandle {
				if noPTY != (!pty || testDisablePTY) {
					t.Fatal("production_mode_selection")
				}
				return procHandle{
					stdout: reader, usingPTY: pty,
					kill:      func() { kills.Add(1); close(killStarted); <-killGate },
					wait:      func() (string, error) { close(waitStarted); <-waitGate; return "late stderr", sentinel },
					cleanup:   func() { cleanups.Add(1) },
					drained:   func() { close(drainedStarted); <-drainedGate },
					stderrRaw: func() []byte { return []byte(" late stderr\r\n") },
				}
			}, streamVisibleCleanup: func() { visible.Add(1) }}
			s, err := m.StartStream(ctx, fantasy.Call{})
			if err != nil {
				t.Fatal(err)
			}
			output := strings.Repeat("line\n", 100) + "final\n"
			written := make(chan struct{})
			go func() { _, _ = io.WriteString(writer, output); close(written) }()
			awaitRetained(t, written, "drain_without_iterator")
			select {
			case <-s.Done():
				t.Fatal("done_before_io_and_wait")
			default:
			}
			iterationDone := make(chan struct{})
			iterationStarted := make(chan struct{})
			go func() {
				s.Stream()(func(part fantasy.StreamPart) bool {
					if part.Type == fantasy.StreamPartTypeTextStart {
						close(iterationStarted)
					}
					return true
				})
				close(iterationDone)
			}()
			awaitRetained(t, iterationStarted, "iteration_started")
			cancel()
			awaitRetained(t, killStarted, "cancel_dispatch")
			select {
			case <-iterationDone:
				t.Fatal("legacy_kill_before_iterator_return")
			default:
			}
			if visible.Load() != 0 {
				t.Fatal("legacy_kill_before_visible_cleanup")
			}
			select {
			case <-s.Done():
				t.Fatal("cancel_is_not_termination")
			default:
			}
			if cleanups.Load() != 0 {
				t.Fatal("physical_cleanup_before_termination")
			}
			control, stopCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			defer stopCancel()
			if !errors.Is(s.Stop(control), context.DeadlineExceeded) {
				t.Fatal("bounded_stop_timeout")
			}
			select {
			case <-iterationDone:
				t.Fatal("legacy_kill_before_iterator_return")
			case <-time.After(30 * time.Millisecond):
			}
			if visible.Load() != 0 {
				t.Fatal("legacy_kill_before_visible_cleanup")
			}
			close(killGate)
			awaitRetained(t, iterationDone, "iterator_cancel_bounded")
			if visible.Load() != 1 {
				t.Fatal("visible_cleanup_timing")
			}
			late := "late\r\nunterminated"
			if _, err := io.WriteString(writer, late); err != nil {
				t.Fatal(err)
			}
			output += late
			if err := s.Stop(context.Background()); err != nil {
				t.Fatal(err)
			}
			if err := s.Stop(context.Background()); err != nil {
				t.Fatal(err)
			}
			if kills.Load() != 1 {
				t.Fatal("cancel_dispatch_exactly_once")
			}
			_ = writer.Close()
			awaitRetained(t, drainedStarted, "drained_gate_entered")
			select {
			case <-waitStarted:
				t.Fatal("wait_before_drained_io")
			default:
			}
			select {
			case <-s.Done():
				t.Fatal("done_before_drained_io")
			default:
			}
			if cleanups.Load() != 0 {
				t.Fatal("cleanup_before_drained_io")
			}
			close(drainedGate)
			awaitRetained(t, waitStarted, "wait_after_io")
			select {
			case <-s.Done():
				t.Fatal("held_wait_keeps_done_open")
			default:
			}
			close(waitGate)
			awaitRetained(t, s.Done(), "late_wait_completion")
			result, err := s.Wait(context.Background())
			if err != nil || result.Err != sentinel || result.Stderr != "late stderr" {
				t.Fatal("late_wait_result_retained")
			}
			if string(s.Output()) != output+" late stderr\r\n" {
				t.Fatal("final_output_retained")
			}
			if cleanups.Load() != 1 {
				t.Fatal("physical_cleanup_exactly_once")
			}
			for range s.Stream() {
			}
			if visible.Load() != 1 || cleanups.Load() != 1 {
				t.Fatal("repeat_cleanup_exactly_once")
			}
		})
	}
}

func TestRetainedStreamEvents(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, pty := range []bool{false, true} {
		t.Run(fmt.Sprintf("pty=%v", pty), func(t *testing.T) {
			m := &cliModel{spec: CLISpec{Binary: self, BuildArgs: func(bool) []string { return nil }}, streamProcess: func(bool, []string) procHandle {
				return procHandle{stdout: strings.NewReader("hello\nfinal\n"), usingPTY: pty, kill: func() {}, wait: func() (string, error) { return "", nil }}
			}}
			stream, err := m.Stream(context.Background(), fantasy.Call{})
			if err != nil {
				t.Fatal(err)
			}
			var parts []fantasy.StreamPart
			for part := range stream {
				parts = append(parts, part)
			}
			if len(parts) != 5 || parts[0].Type != fantasy.StreamPartTypeTextStart || parts[1].Delta != "hello\n" || parts[2].Delta != "final\n" || parts[3].Type != fantasy.StreamPartTypeTextEnd || parts[4].Type != fantasy.StreamPartTypeFinish {
				t.Fatal("legacy_stream_events")
			}
			response, err := m.Generate(context.Background(), fantasy.Call{})
			if err != nil || response.Content.Text() != "hello\nfinal\n" {
				t.Fatal("legacy_generate_result")
			}
		})
	}
}

func TestRetainedStreamYieldFalse(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var kills, cleanups atomic.Int32
	m := &cliModel{spec: CLISpec{Binary: self, BuildArgs: func(bool) []string { return nil }}, streamProcess: func(bool, []string) procHandle {
		return procHandle{stdout: strings.NewReader("tail\n"), kill: func() { kills.Add(1) }, wait: func() (string, error) { return "", nil }, cleanup: func() { cleanups.Add(1) }}
	}}
	s, err := m.StartStream(ctx, fantasy.Call{})
	if err != nil {
		t.Fatal(err)
	}
	s.Stream()(func(fantasy.StreamPart) bool { return false })
	if err := s.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	awaitRetained(t, s.Done(), "yield_false_completion")
	if kills.Load() != 1 || cleanups.Load() != 1 || string(s.Output()) != "tail\n" {
		t.Fatal("yield_false_retains_lifetime")
	}
}

func awaitRetained(t *testing.T, done <-chan struct{}, assertion string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal(assertion)
	}
}

// costTurns runs a two-turn conversation: the second request resumes the CLI
// session of the first. It returns each turn's reported cost.
func costTurns(t *testing.T, version string, first, second []float64) (float64, float64) {
	t.Helper()
	var totals []float64
	m := &cliModel{
		spec: CLISpec{
			ModelID: "cli-claude-cost", Binary: "bash", NoPTY: true, SupportsResume: true,
			PromptFlag: "-p", StdinPrintFlag: "-p", NewPartParser: clipspec.ClaudePartParser,
			BuildArgs: func(bool) []string {
				script := "cat >/dev/null; printf '%s\\n' " +
					`'{"type":"system","subtype":"init","session_id":"cli-cost","claude_code_version":"` + version + `"}' ` +
					`'{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"ok"}}}'`
				for _, total := range totals {
					script += fmt.Sprintf(` '{"type":"result","total_cost_usd":%g}'`, total)
				}
				return []string{"-c", script}
			},
		},
		cliSessions: csync.NewMap[string, CLISessionEntry](), workingDir: t.TempDir(),
	}
	ctx := context.WithValue(t.Context(), SessionIDContextKey, "cost-session")
	run := func(prompt fantasy.Prompt, results []float64) float64 {
		totals = results
		stream, err := m.Stream(ctx, fantasy.Call{Prompt: prompt})
		if err != nil {
			t.Fatalf("Stream() error: %v", err)
		}
		cost := math.NaN()
		for part := range stream {
			switch part.Type {
			case fantasy.StreamPartTypeError:
				t.Fatalf("stream error: %v", part.Error)
			case fantasy.StreamPartTypeFinish:
				if usd, ok := clipspec.ReportedCostUSD(part.ProviderMetadata); ok {
					cost = usd
				}
			}
		}
		return cost
	}
	prompt := fantasy.Prompt{fantasy.NewUserMessage("one")}
	a := run(prompt, first)
	prompt = append(prompt, fantasy.Message{
		Role: fantasy.MessageRoleAssistant, Content: []fantasy.MessagePart{fantasy.TextPart{Text: "ok"}},
	}, fantasy.NewUserMessage("two"))
	return a, run(prompt, second)
}

// claude repeats a running total: several results are not summed, and a
// resumed session's earlier spend is not charged again.
//
// Revert-check: cost.go: sum the totals in observe; or provider_stream.go: drop
// `resumedCost = entry.CostUSD`.
func TestStreamChargesResumedCostOnce(t *testing.T) {
	first, second := costTurns(t, "2.1.300", []float64{0.4, 0.5}, []float64{0.8})
	if math.Abs(first-0.5) > 1e-9 || math.Abs(second-0.3) > 1e-9 {
		t.Fatalf("turn costs = %v, %v, want 0.5 and 0.3", first, second)
	}
}

// Before 2.1.277 a resumed claude counts from zero.
//
// Revert-check: cost.go restores: always return true.
func TestStreamKeepsWholeCostOfOldCLIAfterResume(t *testing.T) {
	_, second := costTurns(t, "2.1.200", []float64{0.5}, []float64{0.8})
	if math.Abs(second-0.8) > 1e-9 {
		t.Fatalf("second turn cost = %v, want 0.8", second)
	}
}

const spentCapResult = `{"type":"result","subtype":"error_max_budget_usd","is_error":true,"total_cost_usd":1.6}` + "\n"

// claude's own cap ends the turn normally, with its cost, though it exits
// non-zero.
//
// Revert-check: provider_stream.go: drop the usage.BudgetStop block.
func TestStreamSpentCapFinishesTheTurn(t *testing.T) {
	_, finish := guardedRun(t, clipspec.RunGuard{BudgetUSD: 1.5}, spentCapResult, errors.New("exit status 1"))
	usd, ok := clipspec.ReportedCostUSD(finish.ProviderMetadata)
	if !ok || usd != 1.6 || !clipspec.BudgetStopped(finish.ProviderMetadata) {
		t.Fatalf("finish metadata = %+v", finish.ProviderMetadata)
	}
}

// A run that ends in an error hands over this turn's cost only, the error is
// untouched, and a finished run hands over nothing.
//
// Revert-check: provider_stream.go: drop `defer usage.ReportFailed(ctx)`; or
// usage.go Metadata: leave finished unset.
func TestStreamFailedRunReportsItsCost(t *testing.T) {
	var output string
	m := &cliModel{
		spec: clipspec.ClaudeSpec("cli-claude-sonnet", "Claude", "sonnet", 1), workingDir: t.TempDir(),
		cliSessions: csync.NewMap[string, CLISessionEntry](),
		streamProcess: func(bool, []string) procHandle {
			return procHandle{
				stdout: strings.NewReader(output), kill: func() {},
				wait: func() (string, error) { return "", nil },
			}
		},
	}
	var reported []float64
	ctx := clipspec.WithFailedCost(context.WithValue(t.Context(), SessionIDContextKey, "failed-cost"),
		func(metadata fantasy.ProviderMetadata) {
			usd, _ := clipspec.ReportedCostUSD(metadata)
			reported = append(reported, usd)
		})

	output = `{"type":"system","subtype":"init","session_id":"cli-cost","claude_code_version":"2.1.300"}` + "\n" +
		`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"ok"}}}` + "\n" +
		`{"type":"result","total_cost_usd":0.5}` + "\n"
	prompt := fantasy.Prompt{fantasy.NewUserMessage("one")}
	if _, err := m.Generate(ctx, fantasy.Call{Prompt: prompt}); err != nil {
		t.Fatal(err)
	}
	if len(reported) != 0 {
		t.Fatalf("a finished run reported %v", reported)
	}

	output = `{"type":"result","subtype":"error_during_execution","is_error":true,"result":"boom","total_cost_usd":0.8}` + "\n"
	prompt = append(prompt, fantasy.Message{
		Role: fantasy.MessageRoleAssistant, Content: []fantasy.MessagePart{fantasy.TextPart{Text: "ok"}},
	}, fantasy.NewUserMessage("two"))
	_, err := m.Generate(ctx, fantasy.Call{Prompt: prompt})
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("error = %v, want the CLI's failure", err)
	}
	if len(reported) != 1 || math.Abs(reported[0]-0.3) > 1e-9 {
		t.Fatalf("reported costs = %v, want [0.3]", reported)
	}
}

// A summary cut by the cap stays an error.
//
// Revert-check: turn_guard.go NewTurnGuard: leave budgetFails unset.
func TestStreamSpentCapFailsASummary(t *testing.T) {
	model := &cliModel{
		spec: clipspec.ClaudeSpec("cli-claude-sonnet", "Claude", "sonnet", 1), workingDir: t.TempDir(),
		streamProcess: func(bool, []string) procHandle {
			return procHandle{
				stdout: strings.NewReader(spentCapResult), kill: func() {},
				wait: func() (string, error) { return "", nil },
			}
		},
	}
	ctx := clipspec.BudgetStopFails(clipspec.WithRunGuard(t.Context(), clipspec.RunGuard{BudgetUSD: 1.5}))
	if _, err := model.Generate(ctx, fantasy.Call{}); err == nil {
		t.Fatal("a spent cap must fail the summary")
	}
}

// Revert: set scanDone on res.done and the active exit-grace timer is skipped.
func TestStreamExitGraceWaitsForRetainedCompletion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader, writer := io.Pipe()
		waitStarted, releaseWait, killed := make(chan struct{}), make(chan struct{}), make(chan struct{})
		self, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		m := &cliModel{spec: CLISpec{ModelID: "cli-claude-grace", Binary: self, BuildArgs: func(bool) []string { return nil }, NewPartParser: clipspec.ClaudePartParser}, streamProcess: func(bool, []string) procHandle {
			return procHandle{stdout: reader, kill: func() { close(killed) }, wait: func() (string, error) { close(waitStarted); <-releaseWait; return "", nil }}
		}}
		session, err := m.StartStream(context.Background(), fantasy.Call{})
		if err != nil {
			t.Fatal(err)
		}
		parts := make(chan fantasy.StreamPart, 8)
		streamDone := make(chan struct{})
		go func() {
			for part := range session.Stream() {
				parts <- part
			}
			close(streamDone)
		}()
		if _, err := io.WriteString(writer, `{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"answer"}}}`+"\n"+`{"type":"result"}`+"\n"); err != nil {
			t.Fatal(err)
		}
		_ = writer.Close()
		synctest.Wait()
		select {
		case <-waitStarted:
		default:
			t.Fatal("EOF was not consumed and wait did not start")
		}
		answerSeen := false
		for {
			select {
			case part := <-parts:
				if part.Type == fantasy.StreamPartTypeTextDelta && strings.Contains(part.Delta, "answer") {
					answerSeen = true
					goto answerDelivered
				}
			default:
				t.Fatal("answer was not delivered before EOF grace")
			}
		}
	answerDelivered:
		select {
		case <-session.Done():
			t.Fatal("retained session completed before grace elapsed")
		default:
		}
		<-time.After(cliExitGrace)
		synctest.Wait()
		select {
		case <-killed:
		default:
			t.Fatal("EOF grace did not remain active after scan completion")
		}
		close(releaseWait)
		synctest.Wait()
		select {
		case <-streamDone:
		default:
			t.Fatal("stream did not finish after process exit")
		}
		var finishSeen bool
		for len(parts) > 0 {
			part := <-parts
			finishSeen = finishSeen || part.Type == fantasy.StreamPartTypeFinish
		}
		result, err := session.Wait(context.Background())
		if err != nil || result.Err != nil || !answerSeen || !finishSeen {
			t.Fatalf("successful exit result = %+v, error = %v, answer=%v finish=%v", result, err, answerSeen, finishSeen)
		}
	})
}

// Revert: stop the EOF grace on res.done and a nonzero CLI exit can lose its failure.
func TestStreamExitGracePreservesFailureEvidence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader, writer := io.Pipe()
		waitStarted, releaseWait, killed := make(chan struct{}), make(chan struct{}), make(chan struct{})
		failure := errors.New("CLI exited non-zero")
		self, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		m := &cliModel{spec: CLISpec{ModelID: "cli-claude-grace", Binary: self, BuildArgs: func(bool) []string { return nil }, NewPartParser: clipspec.ClaudePartParser}, streamProcess: func(bool, []string) procHandle {
			return procHandle{stdout: reader, kill: func() { close(killed) }, wait: func() (string, error) { close(waitStarted); <-releaseWait; return "", failure }}
		}}
		session, err := m.StartStream(context.Background(), fantasy.Call{})
		if err != nil {
			t.Fatal(err)
		}
		parts := make(chan fantasy.StreamPart, 8)
		streamDone := make(chan struct{})
		go func() {
			for part := range session.Stream() {
				parts <- part
			}
			close(streamDone)
		}()
		if _, err := io.WriteString(writer, `{"type":"result","is_error":true,"result":"boom"}`+"\n"); err != nil {
			t.Fatal(err)
		}
		_ = writer.Close()
		synctest.Wait()
		select {
		case <-waitStarted:
		default:
			t.Fatal("EOF was not consumed and wait did not start")
		}
		<-time.After(cliExitGrace)
		synctest.Wait()
		select {
		case <-killed:
		default:
			t.Fatal("EOF grace did not remain active after scan completion")
		}
		close(releaseWait)
		synctest.Wait()
		select {
		case <-streamDone:
		default:
			t.Fatal("stream did not finish after process exit")
		}
		result, err := session.Wait(context.Background())
		if err != nil || !errors.Is(result.Err, failure) {
			t.Fatalf("failure exit result = %+v, error = %v", result, err)
		}
		var streamErr error
		for len(parts) > 0 {
			part := <-parts
			if part.Type == fantasy.StreamPartTypeFinish {
				t.Fatal("failure ended with Finish")
			}
			if part.Type == fantasy.StreamPartTypeError {
				streamErr = part.Error
			}
		}
		if streamErr == nil || !strings.Contains(strings.Join(strings.Fields(streamErr.Error()), " "), "boom") {
			t.Fatalf("stream failure evidence = %v", streamErr)
		}
	})
}
