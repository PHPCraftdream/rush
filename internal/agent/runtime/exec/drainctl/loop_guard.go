// The reaction loop guard (#1143-era loop detection, moved whole-cluster from
// internal/agent/reaction_component.go by the drainwave #114 step): the
// detection of repeated identical tool-call signatures over a sliding window
// of steps, the operator-visible finish text, and the background-launch ack
// canonicalization. No coordinator state is touched: behavior is fully
// argument-driven, with the one pre-existing slog.Warn side effect inside
// HasRepeatedToolCalls (the operator-visible loop-detection warning), which
// is why this cluster can live in the leaf drainctl package next to the
// arbiter core.
package drainctl

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"regexp"

	"charm.land/fantasy"
)

const (
	LoopDetectionWindowSize = 10
	LoopDetectionMaxRepeats = 5
)

// LoopDetail carries specifics about a detected loop so the assistant
// message's Finish part can record a distinguishable, operator-visible
// explanation instead of looking identical to a model that voluntarily
// finished. The finish REASON stays FinishReasonEndTurn (a loop-detected
// stop legitimately IS a form of "done" — the turn ended cleanly, on
// purpose — and reclassifying it to a distinct enum value would break the
// reclassifyCrashedAsDone / sessions-why logic that keys on EndTurn); the
// distinction is carried in the Finish part's message/details text instead.
type LoopDetail struct {
	// ToolName is the name of the tool whose call signature repeated. May
	// be empty if the tool name could not be extracted.
	ToolName string
	// Count is how many times the signature appeared in the window when the
	// threshold was crossed (the value that exceeded maxRepeats).
	Count int
	// Threshold is the maxRepeats value the detection used.
	Threshold int
}

// HasRepeatedToolCalls checks whether the agent is stuck in a loop by looking
// at recent steps. It examines the last windowSize steps and returns true if
// any tool-call signature appears more than maxRepeats times. When it returns
// true, the returned loopDetail is populated with the tool name and count so
// callers (agent.go's OnStepFinish) can record a specific, operator-visible
// explanation on the assistant message's Finish part.
func HasRepeatedToolCalls(steps []fantasy.StepResult, windowSize, maxRepeats int) (bool, LoopDetail) {
	var detail LoopDetail
	detail.Threshold = maxRepeats
	if len(steps) < windowSize {
		return false, detail
	}

	window := steps[len(steps)-windowSize:]
	counts := make(map[string]int)
	toolNames := make(map[string]string) // signature -> tool names for logging

	for _, step := range window {
		sig := ToolInteractionSignature(step.Content)
		if sig == "" {
			continue
		}
		counts[sig]++
		if _, exists := toolNames[sig]; !exists {
			// Extract tool names for logging
			calls := step.Content.ToolCalls()
			if len(calls) > 0 {
				toolNames[sig] = calls[0].ToolName
			}
		}
		if counts[sig] > maxRepeats {
			// Operator-visible: loop detection truncating a turn is a
			// meaningful event (a legitimate polling pattern may have been
			// cut short), not routine debug noise. Other notable agent
			// events in agent.go (max-cost/max-tokens aborts, empty-stream)
			// use Warn.
			slog.Warn("Loop detected — stopping to avoid infinite repeat",
				"tool", toolNames[sig], "count", counts[sig], "threshold", maxRepeats)
			detail.ToolName = toolNames[sig]
			detail.Count = counts[sig]
			return true, detail
		}
	}

	return false, detail
}

// LoopDetectedFinishText builds the message + details strings for the Finish
// part recorded when loop detection stops a turn. Extracted as a named helper
// so it is directly unit-testable without driving a full agent.Run(). Both
// strings are non-empty whenever detail is non-zero — this is the property the
// regression test asserts, since it is what distinguishes a loop-detected stop
// from a voluntary model finish in the persisted message.
func LoopDetectedFinishText(detail LoopDetail) (msg, details string) {
	tool := detail.ToolName
	if tool == "" {
		tool = "(unknown)"
	}
	msg = fmt.Sprintf("Stopped: repeated identical `%s` tool calls (%d in a row)", tool, detail.Count)
	details = fmt.Sprintf(
		"The agent made the same `%s` tool call with the same result %d times "+
			"in a row (loop-detection threshold is > %d) and was stopped to avoid an "+
			"infinite loop. If this was legitimate polling of a background job or a "+
			"resource that legitimately returns byte-identical output, the task may "+
			"be unfinished — re-run it, possibly with a sleep or a varying argument "+
			"to avoid tripping the detector.",
		tool, detail.Count, detail.Threshold,
	)
	return msg, details
}

// Background launch acks embed a fresh per-launch shell ID (bash tool:
// "Background shell started with ID: %s" and the auto-background
// "Background shell ID: %s" variant). Canonicalize the ID before hashing so
// N identical background launches are recognized as repeats. The match is
// anchored to the FULL ack template, so an ordinary tool result that merely
// contains an ID-looking token still hashes raw.
var backgroundLaunchAckRes = []*regexp.Regexp{
	regexp.MustCompile(`\ABackground shell started with ID: [^\n]+\n\nUse batch_output \(root_id/node_id from await_tasks\) to view output or batch_stop to terminate\.\z`),
	regexp.MustCompile(`\ACommand is taking longer than expected and has been moved to background\.\n\nBackground shell ID: [^\n]+\n\nUse batch_output \(root_id/node_id from await_tasks\) to view output or batch_stop to terminate\.\z`),
}

var backgroundLaunchAckCanonical = []string{
	"Background shell started with ID: <shell-id>\n\nUse batch_output (root_id/node_id from await_tasks) to view output or batch_stop to terminate.",
	"Command is taking longer than expected and has been moved to background.\n\nBackground shell ID: <shell-id>\n\nUse batch_output (root_id/node_id from await_tasks) to view output or batch_stop to terminate.",
}

// CanonicalizeBackgroundLaunchAck collapses a trusted background-launch ack
// to an ID-free canonical form. Non-matching output is returned unchanged.
func CanonicalizeBackgroundLaunchAck(output string) string {
	for i, re := range backgroundLaunchAckRes {
		if re.MatchString(output) {
			return backgroundLaunchAckCanonical[i]
		}
	}
	return output
}

// ToolInteractionSignature computes a hash signature for the tool
// interactions in a single step's content. It pairs tool calls with their
// results (matched by ToolCallID) and returns a hex-encoded SHA-256 hash.
// If the step contains no tool calls, it returns "".
func ToolInteractionSignature(content fantasy.ResponseContent) string {
	toolCalls := content.ToolCalls()
	if len(toolCalls) == 0 {
		return ""
	}

	// Index tool results by their ToolCallID for fast lookup.
	resultsByID := make(map[string]fantasy.ToolResultContent)
	for _, tr := range content.ToolResults() {
		resultsByID[tr.ToolCallID] = tr
	}

	h := sha256.New()
	for _, tc := range toolCalls {
		output := ""
		if tr, ok := resultsByID[tc.ToolCallID]; ok {
			output = CanonicalizeBackgroundLaunchAck(toolResultOutputString(tr.Result))
		}
		io.WriteString(h, tc.ToolName)
		io.WriteString(h, "\x00")
		io.WriteString(h, tc.Input)
		io.WriteString(h, "\x00")
		io.WriteString(h, output)
		io.WriteString(h, "\x00")
	}
	return hex.EncodeToString(h.Sum(nil))
}

// toolResultOutputString converts a ToolResultOutputContent to a stable string
// representation for signature comparison.
func toolResultOutputString(result fantasy.ToolResultOutputContent) string {
	if result == nil {
		return ""
	}
	if text, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentText](result); ok {
		return text.Text
	}
	if errResult, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentError](result); ok {
		if errResult.Error != nil {
			return errResult.Error.Error()
		}
		return ""
	}
	if media, ok := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentMedia](result); ok {
		return media.Data
	}
	return ""
}
