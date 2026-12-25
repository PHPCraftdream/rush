package agent

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"charm.land/fantasy"
	"charm.land/fantasy/providers/anthropic"
	"github.com/PHPCraftdream/rush/internal/agent/prompt"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/toolwrap"
	"github.com/PHPCraftdream/rush/internal/config"

	session "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type cachePrefixIdentityTool struct {
	fantasy.AgentTool
}

func TestCachePrefix_ContextBuildDeterministicDedupeAndRefresh(t *testing.T) {
	isolateAllGlobalConfigPaths(t)
	root := t.TempDir()
	files := map[string]string{
		"a-rules.md": "shared instructions\n",
		"m-rules.md": "middle instructions\n",
		"z-rules.md": "shared instructions\n",
	}
	for name, content := range files {
		require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte(content), 0o600))
	}

	paths := []string{"z-rules.md", "m-rules.md", "a-rules.md"}
	build := func(paths []string) string {
		t.Helper()
		cfg := &config.Config{Options: &config.Options{ContextPaths: paths}}
		store := config.NewLibraryStore(cfg, root)
		p, err := prompt.NewPrompt("cache-prefix-context", `{{range .ContextFiles}}<file path="{{.Path}}">{{.Content}}</file>{{end}}`)
		require.NoError(t, err)
		got, err := p.Build(context.Background(), "", "", store, cfg, false)
		require.NoError(t, err)
		return got
	}

	first := build(paths)
	reversed := slices.Clone(paths)
	slices.Reverse(reversed)
	want := `<file path="` + filepath.Join(root, "a-rules.md") + `">shared instructions
</file><file path="` + filepath.Join(root, "m-rules.md") + `">middle instructions
</file>`
	require.Equal(t, want, first)
	require.Equal(t, first, build(reversed), "reversing configured context paths must not change rendered bytes")
	require.NotContains(t, first, "z-rules.md", "byte-identical content keeps only the lexically first path")

	require.NoError(t, os.WriteFile(filepath.Join(root, "m-rules.md"), []byte("updated middle instructions\n"), 0o600))
	updatedWant := `<file path="` + filepath.Join(root, "a-rules.md") + `">shared instructions
</file><file path="` + filepath.Join(root, "m-rules.md") + `">updated middle instructions
</file>`
	require.Equal(t, updatedWant, build(paths), "a fresh Build must render changed file content")
}

func TestCachePrefix_TodoChangesNeverTouchPreparedHistory(t *testing.T) {
	isolateAllGlobalConfigPaths(t)
	env := testEnv(t)
	sa := testSessionAgent(env, nil, nil, "test prompt").(*sessionAgent)
	sess, err := env.sessions.Create(t.Context(), "todo-cache-prefix")
	require.NoError(t, err)
	for _, entry := range []struct {
		role message.MessageRole
		text string
	}{
		{role: message.User, text: "preserve the original request exactly"},
		{role: message.Assistant, text: "preserve the original response exactly"},
	} {
		_, err := env.messages.Create(t.Context(), sess.ID, message.CreateMessageParams{
			Role:  entry.role,
			Parts: []message.ContentPart{message.TextContent{Text: entry.text}},
		})
		require.NoError(t, err)
	}
	msgs, err := env.messages.List(t.Context(), sess.ID)
	require.NoError(t, err)

	first, _ := sa.preparePrompt(msgs, []session.Todo{{Content: "compile fixture", Status: session.TodoStatusInProgress}}, "")
	changed, _ := sa.preparePrompt(msgs, []session.Todo{{Content: "review fixture", Status: session.TodoStatusPending}}, "")
	// #450: the todo reminder is a persisted snapshot row, never a transient
	// tail message, so the prepared history cannot depend on the todo list.
	require.Len(t, first, 2)
	require.Equal(t, first, changed, "todo mutations must leave the prepared history byte-for-byte unchanged")
	require.Equal(t, "preserve the original request exactly", first[0].Content[0].(fantasy.TextPart).Text)
	require.Equal(t, "preserve the original response exactly", first[1].Content[0].(fantasy.TextPart).Text)
}

func TestCachePrefix_ToolOrderStableAndMarkerPreservesPinnedSlices(t *testing.T) {
	isolateAllGlobalConfigPaths(t)
	env := testEnv(t)
	coord := newToolPinningCoordinator(t, env, false)
	base := coord.cfg.Config()
	forwardCfg := *base
	forwardCfg.Agents = maps.Clone(base.Agents)
	forwardAgent := forwardCfg.Agents[config.AgentCoder]
	forwardAgent.AllowedTools = []string{"wakein", "view", "inspect_agent", "inject_agent", "todos"}
	forwardAgent.AllowedMCP = map[string][]string{}
	forwardCfg.Agents[config.AgentCoder] = forwardAgent

	reverseCfg := *base
	reverseCfg.Agents = maps.Clone(base.Agents)
	reverseAgent := reverseCfg.Agents[config.AgentCoder]
	reverseAgent.AllowedTools = []string{"todos", "inject_agent", "view", "wakein", "inspect_agent"}
	reverseAgent.AllowedMCP = map[string][]string{}
	reverseCfg.Agents[config.AgentCoder] = reverseAgent

	build := func(cfg *config.Config, agentCfg config.Agent) []fantasy.AgentTool {
		t.Helper()
		got, err := coord.buildTools(t.Context(), cfg, agentCfg, false)
		require.NoError(t, err)
		return got
	}
	want := []string{"inject_agent", "inspect_agent", "todos", "view", "wakein"}
	forward := build(&forwardCfg, forwardAgent)
	reverse := build(&reverseCfg, reverseAgent)
	require.Equal(t, want, pinnedToolNames(forward), "assembly must sort constructor order into the canonical tool order")
	require.Equal(t, want, pinnedToolNames(reverse), "reversing AllowedTools must not alter the assembled order")
	for i, name := range want {
		require.Equal(t, forward[i].Info(), reverse[i].Info(), "reversed AllowedTools changed the definition for %q", name)
	}

	callCtx := WithCallOptions(t.Context(), &CallOptions{DisableSubAgents: true})
	pinnedForward, err := coord.pinCallTools(callCtx, &forwardCfg)
	require.NoError(t, err)
	pinnedReverse, err := coord.pinCallTools(callCtx, &reverseCfg)
	require.NoError(t, err)
	require.Equal(t, want, pinnedToolNames(pinnedForward), "pinCallTools must preserve canonical sorted assembly order")
	require.Equal(t, want, pinnedToolNames(pinnedReverse))
	for i, name := range want {
		require.Equal(t, forward[i].Info(), reverse[i].Info(), "buildTools definition differs for %q", name)
		require.Equal(t, forward[i].Info(), pinnedForward[i].Info(), "pinCallTools definition differs for %q", name)
		require.Equal(t, forward[i].Info(), pinnedReverse[i].Info(), "reversed pinCallTools definition differs for %q", name)
	}

	// Production tools may be values; use explicit pointer identities for the marker contract.
	for i, tool := range pinnedForward {
		pinnedForward[i] = &cachePrefixIdentityTool{AgentTool: tool}
	}
	original := slices.Clone(pinnedForward)
	marked := toolwrap.WithProviderOptionsOnLast(pinnedForward, cacheOpts())
	require.Equal(t, pinnedToolNames(original), pinnedToolNames(marked))
	for i := 0; i < len(marked)-1; i++ {
		require.Empty(t, marked[i].ProviderOptions(), "only the final assembled tool may carry cache options")
	}
	for i := range original {
		require.Same(t, original[i], pinnedForward[i], "marking must not replace elements in the pinned caller slice")
	}
	require.Empty(t, original[len(original)-1].ProviderOptions(), "the shared final tool must not acquire per-call cache options")
	require.Equal(t, cacheOpts(), marked[len(marked)-1].ProviderOptions())
	require.NotSame(t, original[len(original)-1], marked[len(marked)-1])
	for i := 0; i < len(original)-1; i++ {
		require.Same(t, original[i], marked[i])
	}

	customOrder := []fantasy.AgentTool{
		&cachePrefixIdentityTool{AgentTool: newProviderOptionsTestTool("zeta-custom")},
		&cachePrefixIdentityTool{AgentTool: newProviderOptionsTestTool("alpha-custom")},
	}
	customOriginal := slices.Clone(customOrder)
	customMarked := toolwrap.WithProviderOptionsOnLast(customOrder, cacheOpts())
	require.Equal(t, []string{"zeta-custom", "alpha-custom"}, pinnedToolNames(customMarked), "marking must preserve intentional pinned order, not sort it")
	require.Same(t, customOriginal[0], customOrder[0])
	require.Same(t, customOriginal[1], customOrder[1])
	require.Same(t, customOrder[0], customMarked[0])
	require.Empty(t, customOrder[1].ProviderOptions())
	require.Equal(t, cacheOpts(), customMarked[1].ProviderOptions())
}

type summaryWireRequest struct {
	Model    string            `json:"model"`
	System   json.RawMessage   `json:"system"`
	Tools    json.RawMessage   `json:"tools"`
	Messages []json.RawMessage `json:"messages"`
}

func summaryWireReply(block, delta, stop string) string {
	return "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"model\":\"claude-smart\",\"stop_reason\":null,\"stop_sequence\":null,\"usage\":{\"input_tokens\":10,\"output_tokens\":1}}}\n\n" +
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":" + block + "}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":" + delta + "}\n\n" +
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"" + stop + "\",\"stop_sequence\":null},\"usage\":{\"output_tokens\":5}}\n\n" +
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
}

func summaryWireText(text string) string {
	return summaryWireReply(`{"type":"text","text":""}`, `{"type":"text_delta","text":"`+text+`"}`, "end_turn")
}

type renamedProviderModel struct{ fantasy.LanguageModel }

func (renamedProviderModel) Provider() string { return "implicit-cache" }

// compactAfterTurn runs one real turn and then a compaction against a fake
// Anthropic API. It returns the smart model's requests, the saved summary and
// how often the tool ran.
func compactAfterTurn(t *testing.T, explicitCache bool, summaryReplies ...string) ([]summaryWireRequest, string, int) {
	t.Helper()
	isolateAllGlobalConfigPaths(t)
	t.Setenv("RUSH_DISABLE_ANTHROPIC_CACHE", "")
	env := testEnv(t)

	var mu sync.Mutex
	var requests []summaryWireRequest
	replies := append([]string{summaryWireText("turn answer")}, summaryReplies...)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req summaryWireRequest
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		reply := summaryWireText("a title")
		if req.Model == "claude-smart" {
			mu.Lock()
			reply = replies[min(len(requests), len(replies)-1)]
			requests = append(requests, req)
			mu.Unlock()
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(reply))
	}))
	t.Cleanup(server.Close)

	provider, err := anthropic.New(anthropic.WithBaseURL(server.URL), anthropic.WithAPIKey("test"))
	require.NoError(t, err)
	smart, err := provider.LanguageModel(t.Context(), "claude-smart")
	require.NoError(t, err)
	fast, err := provider.LanguageModel(t.Context(), "claude-fast")
	require.NoError(t, err)
	if !explicitCache {
		smart = renamedProviderModel{smart}
	}

	var toolRuns atomic.Int32
	probe := fantasy.NewAgentTool("probe", "Probe the workspace.",
		func(context.Context, struct{}, fantasy.ToolCall) (fantasy.ToolResponse, error) {
			toolRuns.Add(1)
			return fantasy.NewTextResponse("probed"), nil
		})
	sa := testSessionAgent(env, smart, fast, "session system prompt", probe).(*sessionAgent)
	sess, err := env.sessions.Create(t.Context(), "compaction-prefix")
	require.NoError(t, err)
	_, err = sa.Run(t.Context(), SessionAgentCall{SessionID: sess.ID, Prompt: "hello", MaxOutputTokens: 1000})
	require.NoError(t, err)
	require.NoError(t, sa.SummarizeNow(t.Context(), sess.ID, sa.testBuildSummarizeSnapshot()))

	saved, err := env.sessions.Get(t.Context(), sess.ID)
	require.NoError(t, err)
	require.NotEmpty(t, saved.SummaryMessageID)
	summary, err := env.messages.Get(t.Context(), sess.ID, saved.SummaryMessageID)
	require.NoError(t, err)

	mu.Lock()
	defer mu.Unlock()
	return slices.Clone(requests), summary.Content().Text, int(toolRuns.Load())
}

// Breaks if RunSummarizeDeps lose `CachedPrefix: t.cachedPrefix`.
func TestCachePrefix_CompactionSendsTheTurnPrefix(t *testing.T) {
	requests, summary, _ := compactAfterTurn(t, true, summaryWireText("cached summary"))

	require.Len(t, requests, 2)
	turn, compact := requests[0], requests[1]
	require.NotEmpty(t, turn.Tools)
	require.Equal(t, string(turn.System), string(compact.System))
	require.Equal(t, string(turn.Tools), string(compact.Tools))
	require.Len(t, compact.Messages, len(turn.Messages)+2)
	for i, sent := range turn.Messages {
		require.Equal(t, string(sent), string(compact.Messages[i]))
	}
	require.Contains(t, string(compact.Messages[len(compact.Messages)-1]), "Do not call any tool")
	require.Equal(t, "cached summary", summary)
}

// Breaks if streamCachedSummary drops its `calls == 0` condition; the tool
// count breaks if CapturePrefix keeps `tool` instead of definitionTool.
func TestCachePrefix_CompactionToolCallRunsNothingAndFallsBack(t *testing.T) {
	call := summaryWireReply(`{"type":"tool_use","id":"toolu_1","name":"probe","input":{}}`,
		`{"type":"input_json_delta","partial_json":"{}"}`, "tool_use")
	requests, summary, toolRuns := compactAfterTurn(t, true, call, summaryWireText("standalone summary"))

	require.Zero(t, toolRuns)
	require.Len(t, requests, 3)
	require.Empty(t, requests[2].Tools)
	require.NotContains(t, string(requests[2].System), "session system prompt")
	require.Equal(t, "standalone summary", summary)
}

// Breaks if rememberPrefix drops its `marker[...]` provider check.
func TestCachePrefix_CompactionWithoutExplicitCacheKeepsStandaloneRequest(t *testing.T) {
	requests, summary, _ := compactAfterTurn(t, false, summaryWireText("standalone summary"))

	require.Len(t, requests, 2)
	require.Empty(t, requests[1].Tools)
	require.NotContains(t, string(requests[1].System), "session system prompt")
	require.Equal(t, "standalone summary", summary)
}
