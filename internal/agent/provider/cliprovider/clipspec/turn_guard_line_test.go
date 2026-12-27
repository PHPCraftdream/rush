// Ingestion tests for the TurnGuard's bounded retention of CLI-native tool
// arguments and results: real event lines from each CLI go through Line, and
// the material the guard keeps for the loop rule is bounded with an explicit
// marker, while a real loop rule still stops on a genuine repeat.
//
// Revert-check: turn_guard.go clip: change the first branch to `return s` —
// oversized arguments and results are then retained whole, and these tests
// fail on the bound, on the marker, and on the false loop stop.

package clipspec

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"charm.land/fantasy"
)

// bigSize is well past the production line target (256 KiB) and past any
// retained bound: oversized material must be clipped, not kept whole.
const bigSize = 300_000

func bigJSONValue(i, n int) string {
	return fmt.Sprintf(`{"pattern":"%s%d"}`, strings.Repeat("x", n), i)
}

// loopSpy records every finished call the real Loop rule is fed, and stops a
// genuine fourfold repeat of the same retained call.
type loopSpy struct {
	calls   []fantasy.ToolCallContent
	results []string
}

func (s *loopSpy) Loop(steps []fantasy.StepResult) (LoopStop, bool) {
	last := steps[len(steps)-1]
	call := last.Content[0].(fantasy.ToolCallContent)
	result := last.Content[1].(fantasy.ToolResultContent)
	s.calls = append(s.calls, call)
	s.results = append(s.results, result.Result.(fantasy.ToolResultOutputContentText).Text)
	if len(steps) > 3 {
		first := steps[0].Content[0].(fantasy.ToolCallContent)
		if call.Input == first.Input && call.ToolName == first.ToolName {
			return LoopStop{ToolName: call.ToolName, Count: len(steps)}, true
		}
	}
	return LoopStop{}, false
}

func newGuardForLine(spy *loopSpy) *TurnGuard {
	g := RunGuard{Loop: spy.Loop}
	return NewTurnGuard(WithRunGuard(context.Background(), g), CLISpec{Binary: "claude"})
}

// checkClipped asserts the independent observable properties of a retained
// string: the explicit marker is present, the retention is bounded, and the
// summary itself stays under the production bound. The expected value is
// never computed with the production helper.
func checkClipped(t *testing.T, retained string) {
	t.Helper()
	if !strings.Contains(retained, "[clipped:") {
		t.Fatalf("no explicit clip marker: %q", retained[:min(len(retained), 60)]+"…")
	}
	if len(retained) >= bigSize {
		t.Fatalf("unbounded: %d bytes, payload is %d", len(retained), bigSize)
	}
	if len(retained) >= 256 {
		t.Fatalf("summary itself unbounded: %d bytes", len(retained))
	}
}

// digestOf extracts the whole-string sha256 from a clipped form.
func digestOf(t *testing.T, retained string) string {
	t.Helper()
	_, tail, ok := strings.Cut(retained, "sha256 ")
	if !ok {
		t.Fatalf("no digest: %q", retained[:min(len(retained), 60)]+"…")
	}
	d := strings.TrimSuffix(tail, "]")
	if len(d) >= 256 || len(d) != 64 {
		t.Fatalf("digest malformed: %d chars %q", len(d), d)
	}
	return d
}

func distinctDigests(t *testing.T, retained []string) {
	t.Helper()
	seen := map[string]bool{}
	for _, r := range retained {
		d := digestOf(t, r)
		if seen[d] {
			t.Fatalf("digest repeated: distinct oversized calls must stay distinct")
		}
		seen[d] = true
	}
}

func TestTurnGuardNativeOversizedIngestion(t *testing.T) {
	for _, tc := range []struct {
		name  string
		lines func(i int) []string
	}{
		{"claude", func(i int) []string {
			return []string{
				fmt.Sprintf(`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t%d","name":"Glob","input":%s}]}}`, i, bigJSONValue(i, bigSize)),
				fmt.Sprintf(`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t%d","content":"%s"}]}}`, i, strings.Repeat("y", bigSize)),
			}
		}},
		{"gemini", func(i int) []string {
			return []string{
				fmt.Sprintf(`{"type":"tool_use","tool_id":"t%d","tool_name":"glob","parameters":%s}`, i, bigJSONValue(i, bigSize)),
				fmt.Sprintf(`{"type":"tool_result","tool_id":"t%d","status":"success","output":"%s"}`, i, strings.Repeat("y", bigSize)),
			}
		}},
		// Codex completes in one line: arguments and result arrive together.
		{"codex mcp", func(i int) []string {
			return []string{
				fmt.Sprintf(`{"type":"item.completed","item":{"type":"mcp_tool_call","server":"srv","tool":"glob","arguments":%s,"result":"%s"}}`, bigJSONValue(i, bigSize), strings.Repeat("y", bigSize)),
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spy := &loopSpy{}
			guard := newGuardForLine(spy)
			for i := range 4 {
				lines := tc.lines(i)
				for j, line := range lines {
					if guard.Line([]byte(line)) {
						t.Fatal("distinct oversized arguments must not stop the run")
					}
					// Two-phase formats park the call in the pending map
					// between the start and the result line.
					if j == 0 && len(lines) > 1 {
						if len(guard.calls) != 1 {
							t.Fatalf("after the tool_use line %d calls are pending, want 1", len(guard.calls))
						}
						for _, call := range guard.calls {
							checkClipped(t, call.Input)
						}
					}
				}
				// A completed call is recorded; nothing stays pending.
				wantDone := i + 1
				if len(guard.calls) != 0 {
					t.Fatalf("after the last line %d calls are still pending", len(guard.calls))
				}
				if len(spy.calls) != wantDone {
					t.Fatalf("loop rule saw %d finished calls after round %d, want %d", len(spy.calls), i, wantDone)
				}
			}
			if guard.Stopped() {
				t.Fatal("distinct oversized arguments must not look like a loop")
			}
			for i := range 4 {
				checkClipped(t, spy.calls[i].Input)
				checkClipped(t, spy.results[i])
			}
			// Distinct oversized calls differ only past the retained prefix:
			// the digest must keep the arguments distinct.
			distinctDigests(t, []string{spy.calls[0].Input, spy.calls[1].Input, spy.calls[2].Input, spy.calls[3].Input})
		})
	}
}
