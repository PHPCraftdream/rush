package toolwrap

import (
	"context"
	"testing"

	"charm.land/fantasy"
	"github.com/stretchr/testify/require"
)

type hookInputParams struct {
	Command string `json:"command"`
	Steps   []struct {
		Path string `json:"path"`
	} `json:"steps,omitempty"`
}

// runWithDenyHook runs input through a real deny hook and a real fantasy tool.
func runWithDenyHook(t *testing.T, input string) (fantasy.ToolResponse, []string) {
	t.Helper()
	var ran []string
	inner := fantasy.NewAgentTool("bash", "run", func(_ context.Context, p hookInputParams, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
		ran = append(ran, p.Command)
		return fantasy.NewTextResponse("ran"), nil
	})
	runner := newRunner(t, `case "$RUSH_TOOL_INPUT_COMMAND" in *forbidden*) echo '{"decision":"deny","reason":"no"}';; esac`)
	resp, err := newHookedTool(inner, runner).Run(t.Context(), fantasy.ToolCall{ID: "c", Name: "bash", Input: input})
	require.NoError(t, err)
	return resp, ran
}

func TestHookedTool_RefusesAmbiguousInput(t *testing.T) {
	t.Parallel()

	cases := []struct{ name, input, key string }{
		{"other case", `{"command":"echo ok","Command":"forbidden"}`, `"Command"`},
		{"exact duplicate", `{"command":"echo ok","command":"forbidden"}`, `"command"`},
		{"escaped duplicate", `{"command":"echo ok","comm\u0061nd":"forbidden"}`, `"command"`},
		{"only other case", `{"Command":"forbidden"}`, `"Command"`},
		{"nested duplicate", `{"command":"echo ok","x":[{"s":1,"ſ":"forbidden"}]}`, `"ſ"`},
		{"nested other case", `{"command":"echo ok","steps":[{"Path":"forbidden"}]}`, `"Path"`},
		{"after huge number", `{"n":1e999,"command":"echo ok","Command":"forbidden"}`, `"Command"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			resp, ran := runWithDenyHook(t, tc.input)
			require.Empty(t, ran, "tool must not run")
			require.True(t, resp.IsError)
			require.False(t, resp.StopTurn)
			require.Contains(t, resp.Content, "Tool call refused")
			require.Contains(t, resp.Content, tc.key)
			require.NotContains(t, resp.Content, "forbidden")
		})
	}
}

func TestHookedTool_UnambiguousInputReachesHookAndTool(t *testing.T) {
	t.Parallel()

	resp, ran := runWithDenyHook(t, `{"command":"forbidden"}`)
	require.Empty(t, ran)
	require.Contains(t, resp.Content, "blocked by hook")

	// The same key in sibling objects is not a duplicate.
	resp, ran = runWithDenyHook(t, `{"command":"echo ok","steps":[{"path":"a"},{"path":"b"}]}`)
	require.False(t, resp.IsError, resp.Content)
	require.Equal(t, []string{"echo ok"}, ran)
}
