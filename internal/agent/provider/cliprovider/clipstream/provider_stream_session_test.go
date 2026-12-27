package clipstream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
	"sync/atomic"
	"testing"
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

// Regression for P3-6: the pipe branch's cmd.Stderr was a plain bytes.Buffer,
// so a runaway CLI's stderr grew the resident capture without bound for the
// whole stream. stderrCapture must cap it while keeping recent diagnostics.
//
// Mutation that makes this test fail: in stderrCapture.Write, delete the
// front-trim (the `if excess := ...` block) — the buffer then grows without
// bound and the length assertion below fires.
func TestStderrCaptureIsBounded(t *testing.T) {
	c := newStderrCapture()
	tail := "final error line\n"
	chunk := []byte(strings.Repeat("x", 4096))
	for i := 0; i < 200; i++ { // ~800 KiB written against a 256 KiB budget
		n, err := c.Write(chunk)
		if err != nil || n != len(chunk) {
			t.Fatalf("short write after %d chunks: n=%d err=%v", i, n, err)
		}
	}
	if n, err := c.Write([]byte(tail)); err != nil || n != len(tail) {
		t.Fatalf("short tail write: n=%d err=%v", n, err)
	}

	got := c.Bytes()
	if len(got) > maxStderrCaptureBytes {
		t.Fatalf("capture exceeded budget: %d > %d bytes", len(got), maxStderrCaptureBytes)
	}
	if !strings.Contains(string(got), tail) {
		t.Fatal("most recent stderr line was dropped by truncation")
	}
	if !strings.Contains(string(got), "bytes of stderr truncated") {
		t.Fatalf("truncation marker missing: %q", string(got[:min(100, len(got))]))
	}

	// A max-1 write after dropping must stay within the budget (boundary).
	if n, err := c.Write([]byte(strings.Repeat("y", maxStderrCaptureBytes-1))); err != nil || n != maxStderrCaptureBytes-1 {
		t.Fatalf("short max-1 write: n=%d err=%v", n, err)
	}
	if got := c.Bytes(); len(got) > maxStderrCaptureBytes {
		t.Fatalf("capture exceeded budget after max-1 write: %d > %d bytes", len(got), maxStderrCaptureBytes)
	}
}

// A single write larger than the whole budget lands in the replace branch;
// marker + newest tail must still fit the budget.
func TestStderrCaptureLargeFirstWrite(t *testing.T) {
	c := newStderrCapture()
	tail := "final error line\n"
	if n, err := c.Write([]byte(strings.Repeat("x", maxStderrCaptureBytes) + tail)); err != nil || n != maxStderrCaptureBytes+len(tail) {
		t.Fatalf("short large write: n=%d err=%v", n, err)
	}
	got := c.Bytes()
	if len(got) > maxStderrCaptureBytes {
		t.Fatalf("capture exceeded budget: %d > %d bytes", len(got), maxStderrCaptureBytes)
	}
	if !strings.Contains(string(got), tail) {
		t.Fatal("tail of a large first write was dropped")
	}
	if !strings.Contains(string(got), "bytes of stderr truncated") {
		t.Fatalf("truncation marker missing after large first write: %q", string(got[:min(100, len(got))]))
	}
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
