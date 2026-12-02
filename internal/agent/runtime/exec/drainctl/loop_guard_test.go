// Focused unit tests for the loop-guard cluster moved into drainctl by the
// drainwave #114 step (loop_guard.go): the public HasRepeatedToolCalls /
// LoopDetectedFinishText / CanonicalizeBackgroundLaunchAck /
// ToolInteractionSignature API. The behavior assertions mirror the original
// internal/agent/loop_detection_test.go coverage (which keeps running through
// the agent-side wrappers); these exercise the moved bodies directly so the
// child package owns its own regression guard.
package drainctl

import (
	"encoding/hex"
	"fmt"
	"testing"

	"charm.land/fantasy"
	"github.com/stretchr/testify/require"
)

// makeLCStep builds a StepResult from tool calls and results.
func makeLCStep(calls []fantasy.ToolCallContent, results []fantasy.ToolResultContent) fantasy.StepResult {
	var content fantasy.ResponseContent
	for _, c := range calls {
		content = append(content, c)
	}
	for _, r := range results {
		content = append(content, r)
	}
	return fantasy.StepResult{Response: fantasy.Response{Content: content}}
}

// makeLCToolStep builds a step with one tool call and a matching text result.
func makeLCToolStep(name, input, output string) fantasy.StepResult {
	callID := fmt.Sprintf("call_%s_%s", name, input)
	return makeLCStep(
		[]fantasy.ToolCallContent{
			{ToolCallID: callID, ToolName: name, Input: input},
		},
		[]fantasy.ToolResultContent{
			{ToolCallID: callID, ToolName: name, Result: fantasy.ToolResultOutputContentText{Text: output}},
		},
	)
}

func TestDrainctlHasRepeatedToolCalls_ThresholdAndWindow(t *testing.T) {
	// Below the window: fewer steps than LoopDetectionWindowSize short-
	// circuits to no detection, regardless of content (kept separate from
	// the full-window cases below).
	var short []fantasy.StepResult
	for i := 0; i < LoopDetectionMaxRepeats; i++ {
		short = append(short, makeLCToolStep("bash", `{"cmd":"sleep 90"}`, "ok"))
	}
	fired, detail := HasRepeatedToolCalls(short, LoopDetectionWindowSize, LoopDetectionMaxRepeats)
	require.False(t, fired)
	require.Zero(t, detail.Count)

	// Full window (exactly LoopDetectionWindowSize steps): 5 distinct
	// filler signatures first, then 5 identical ones. The window holds all
	// 10 steps and the identical signature appears exactly maxRepeats
	// times: at-threshold is NOT a detection (the check is strictly
	// greater). This exercises the real window path, not the short-circuit.
	var at []fantasy.StepResult
	for i := 0; i < 5; i++ {
		at = append(at, makeLCToolStep("filler", fmt.Sprintf(`{"i":%d}`, i), fmt.Sprintf("f%d", i)))
	}
	for i := 0; i < LoopDetectionMaxRepeats; i++ {
		at = append(at, makeLCToolStep("bash", `{"cmd":"sleep 90"}`, "ok"))
	}
	require.Len(t, at, LoopDetectionWindowSize)
	fired, detail = HasRepeatedToolCalls(at, LoopDetectionWindowSize, LoopDetectionMaxRepeats)
	require.False(t, fired)

	// One more identical signature (11 steps): the trailing window of 10
	// drops the first filler and contains 6 identical signatures, which
	// crosses the threshold and fires with the crossing count.
	at = append(at, makeLCToolStep("bash", `{"cmd":"sleep 90"}`, "ok"))
	fired, detail = HasRepeatedToolCalls(at, LoopDetectionWindowSize, LoopDetectionMaxRepeats)
	require.True(t, fired)
	require.Equal(t, "bash", detail.ToolName)
	require.Equal(t, LoopDetectionMaxRepeats+1, detail.Count)
	require.Equal(t, LoopDetectionMaxRepeats, detail.Threshold)

	// Varied results inside a FULL window (LoopDetectionWindowSize calls,
	// each with a distinct result signature): the same tool call with
	// different outputs is not a repeat, so nothing fires even though the
	// window is completely full.
	var varied []fantasy.StepResult
	for i := 0; i < LoopDetectionWindowSize; i++ {
		varied = append(varied, makeLCToolStep("bash", `{"cmd":"sleep 90"}`, fmt.Sprintf("r%d", i)))
	}
	require.Len(t, varied, LoopDetectionWindowSize)
	fired, _ = HasRepeatedToolCalls(varied, LoopDetectionWindowSize, LoopDetectionMaxRepeats)
	require.False(t, fired)
}

func TestDrainctlHasRepeatedToolCalls_RepeatsBeforeTrailingWindowDoNotFire(t *testing.T) {
	// LoopDetectionMaxRepeats+1 identical signatures exist ONLY BEFORE the
	// trailing window: 6 identical "bash" steps, then a FULL trailing window
	// (LoopDetectionWindowSize steps) of pairwise-distinct filler
	// signatures. The detector must look at the trailing window ONLY: the
	// stale pre-window repeats are out of view and nothing fires.
	//
	// Revert-check: if HasRepeatedToolCalls drops its trailing-window slice
	// (iterates all steps instead of steps[len-windowSize:]), the 6 stale
	// identical signatures cross the threshold and this case fires -> red.
	var stale []fantasy.StepResult
	for i := 0; i < LoopDetectionMaxRepeats+1; i++ {
		stale = append(stale, makeLCToolStep("bash", `{"cmd":"sleep 90"}`, "ok"))
	}
	require.Len(t, stale, LoopDetectionMaxRepeats+1)
	for i := 0; i < LoopDetectionWindowSize; i++ {
		stale = append(stale, makeLCToolStep("filler", fmt.Sprintf(`{"j":%d}`, i), fmt.Sprintf("g%d", i)))
	}
	require.Len(t, stale, LoopDetectionMaxRepeats+1+LoopDetectionWindowSize)
	fired, _ := HasRepeatedToolCalls(stale, LoopDetectionWindowSize, LoopDetectionMaxRepeats)
	require.False(t, fired, "repeats entirely before the trailing window must not fire")

	// Contrast, same step count as the stale case: 6 distinct fillers first,
	// then the SAME number of identical "bash" steps as the stale case
	// (MaxRepeats+1), so the identical signatures sit INSIDE the trailing
	// window (window = 4 fillers + 6 bash): the in-window repeats alone
	// (6 > 5) cross the threshold and MUST fire. This keeps an in-window
	// repeat case that fires at the same per-group count, proving the
	// non-firing above is the window slice, not the repeat count.
	var mixed []fantasy.StepResult
	for i := 0; i < LoopDetectionMaxRepeats+1; i++ {
		mixed = append(mixed, makeLCToolStep("filler", fmt.Sprintf(`{"k":%d}`, i), fmt.Sprintf("h%d", i)))
	}
	for i := 0; i < LoopDetectionMaxRepeats+1; i++ {
		mixed = append(mixed, makeLCToolStep("bash", `{"cmd":"sleep 90"}`, "ok"))
	}
	require.Len(t, mixed, 2*(LoopDetectionMaxRepeats+1))
	fired, detail := HasRepeatedToolCalls(mixed, LoopDetectionWindowSize, LoopDetectionMaxRepeats)
	require.True(t, fired, "in-window repeats must fire")
	require.Equal(t, "bash", detail.ToolName)
	require.Equal(t, LoopDetectionMaxRepeats+1, detail.Count)
	require.Equal(t, LoopDetectionMaxRepeats, detail.Threshold)
}

func TestDrainctlLoopDetectedFinishText_NonEmpty(t *testing.T) {
	msg, details := LoopDetectedFinishText(LoopDetail{ToolName: "batch_output", Count: 6, Threshold: LoopDetectionMaxRepeats})
	require.Contains(t, msg, "batch_output")
	require.Contains(t, msg, "6")
	require.NotEmpty(t, details)
	require.Contains(t, details, "loop-detection threshold")
	// An unknown tool name still yields both strings (the "(unknown)"
	// property the regression test asserts).
	msg, details = LoopDetectedFinishText(LoopDetail{Count: 7, Threshold: LoopDetectionMaxRepeats})
	require.Contains(t, msg, "(unknown)")
	require.NotEmpty(t, details)
}

func TestDrainctlCanonicalizeBackgroundLaunchAck(t *testing.T) {
	// A trusted bash-tool ack canonicalizes to the ID-free template.
	ack := "Background shell started with ID: shell_123\n\nUse batch_output (root_id/node_id from await_tasks) to view output or batch_stop to terminate."
	require.Equal(t,
		"Background shell started with ID: <shell-id>\n\nUse batch_output (root_id/node_id from await_tasks) to view output or batch_stop to terminate.",
		CanonicalizeBackgroundLaunchAck(ack))
	// The auto-background variant canonicalizes too.
	ack2 := "Command is taking longer than expected and has been moved to background.\n\nBackground shell ID: shell_9\n\nUse batch_output (root_id/node_id from await_tasks) to view output or batch_stop to terminate."
	require.Equal(t,
		"Command is taking longer than expected and has been moved to background.\n\nBackground shell ID: <shell-id>\n\nUse batch_output (root_id/node_id from await_tasks) to view output or batch_stop to terminate.",
		CanonicalizeBackgroundLaunchAck(ack2))
	// Non-matching output (a mere ID-looking token) is returned unchanged.
	raw := "task 42 finished with id shell_123"
	require.Equal(t, raw, CanonicalizeBackgroundLaunchAck(raw))
	require.Equal(t, "", CanonicalizeBackgroundLaunchAck(""))
}

func TestDrainctlToolInteractionSignature_CallResultPairing(t *testing.T) {
	step := makeLCToolStep("bash", `{"cmd":"sleep 90"}`, "ok")
	sig := ToolInteractionSignature(step.Content)
	require.NotEmpty(t, sig)
	_, err := hex.DecodeString(sig)
	require.NoError(t, err, "signature is hex-encoded")
	// Identical call+result -> identical signature; different result -> a
	// different signature unless the result is a canonicalizable ack.
	step2 := makeLCToolStep("bash", `{"cmd":"sleep 90"}`, "ok")
	require.Equal(t, sig, ToolInteractionSignature(step2.Content))
	step3 := makeLCToolStep("bash", `{"cmd":"sleep 90"}`, "different")
	require.NotEqual(t, sig, ToolInteractionSignature(step3.Content))
	// Two background-launch acks that differ only in shell ID hash equal:
	// the ack is canonicalized before hashing.
	ackA := makeLCToolStep("bash", `{"cmd":"go run ."}`, "Background shell started with ID: shell_A\n\nUse batch_output (root_id/node_id from await_tasks) to view output or batch_stop to terminate.")
	ackB := makeLCToolStep("bash", `{"cmd":"go run ."}`, "Background shell started with ID: shell_B\n\nUse batch_output (root_id/node_id from await_tasks) to view output or batch_stop to terminate.")
	require.Equal(t, ToolInteractionSignature(ackA.Content), ToolInteractionSignature(ackB.Content))
	// No tool calls -> empty signature.
	require.Equal(t, "", ToolInteractionSignature(fantasy.ResponseContent{}))
}
