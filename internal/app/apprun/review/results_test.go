package review

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestBuildRunResult_LoopDetectorStopWarning(t *testing.T) {
	title := "Stopped: repeated identical `batch_output` tool calls (6 in a row)"
	details := "The agent made the same `batch_output` tool call with the same result 6 times in a row (loop-detection threshold is > 5) and was stopped to avoid an infinite loop. If this was legitimate polling of a background job or a resource that legitimately returns byte-identical output, the task may be unfinished — re-run it, possibly with a sleep or a varying argument to avoid tripping the detector."

	result := BuildRunResult("session", "", "", "end_turn", nil, false, nil, 0, 0, time.Second,
		title, details, 0, "", "", nil, "")

	require.Contains(t, result.Warnings, title+": "+details)
}
