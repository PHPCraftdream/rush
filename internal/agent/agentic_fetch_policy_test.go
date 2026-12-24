package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/toolwrap"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/provider/cliprovider"
	"github.com/PHPCraftdream/rush/internal/agent/safety/permission"
	"github.com/PHPCraftdream/rush/internal/agent/tools"
	"github.com/PHPCraftdream/rush/internal/config"
	session "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/stretchr/testify/require"
)

type fetchCountingAuthorizer struct {
	permission.RestrictedRunAuthorizer
	calls int
}

func (a *fetchCountingAuthorizer) AuthorizeRestrictedTool(opts permission.CreatePermissionRequest) (bool, bool) {
	a.calls++
	return a.RestrictedRunAuthorizer.(permission.RestrictedRunToolAuthorizer).AuthorizeRestrictedTool(opts)
}

// fetchCaptureLogs is the local capture harness for the private-fetch
// logging assertion below (the root captureLogs helper moved; the JSON
// handler swap keeps the identical record stream).
func fetchCaptureLogs(t *testing.T) func() []map[string]any {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	prevLogOut, prevLogFlags := log.Writer(), log.Flags()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() {
		slog.SetDefault(prev)
		log.SetOutput(prevLogOut)
		log.SetFlags(prevLogFlags)
	})
	return func() []map[string]any {
		var out []map[string]any
		for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
			if line == "" {
				continue
			}
			var rec map[string]any
			if err := json.Unmarshal([]byte(line), &rec); err == nil {
				out = append(out, rec)
			}
		}
		return out
	}
}

func TestPrivateFetchPolicyBindingOmissionLogging(t *testing.T) {
	for _, bound := range []bool{false, true} {
		t.Run(fmt.Sprint(bound), func(t *testing.T) {
			records := fetchCaptureLogs(t)
			svc := permission.NewPermissionService(t.Context(), t.TempDir(), false, nil, nil)
			authorizer := &fetchCountingAuthorizer{RestrictedRunAuthorizer: svc.(permission.RestrictedRunAuthorizer)}
			probe := stubTool{name: "view", resp: fantasy.NewTextErrorResponse("fetch failure")}
			child := toolwrap.DecoratePolicyTools([]fantasy.AgentTool{probe}, nil, newRunner(t, `echo '{"decision":"deny"}'`), true)
			ctx := context.WithValue(t.Context(), tools.SessionIDContextKey, "fetch-session")
			ingressCalls := 0
			var registry *toolwrap.PolicyLeafRegistry
			if bound {
				ctx = withPrivateFetchIngress(ctx, func(ctx context.Context, leaf fantasy.AgentTool, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
					ingressCalls++
					expected, err := registry.Resolve("view")
					require.NoError(t, err)
					require.Equal(t, expected, leaf, "Private fetch resolves exact construction registry")
					require.Equal(t, "fetch-session", tools.GetSessionFromContext(ctx))
					require.Equal(t, "fetch-call", call.ID)
					return leaf.Run(ctx, call)
				})
			}
			built := buildPrivateFetchTools(ctx, child, authorizer, newBuildResourceScope())
			registry = built.Leaves
			agent := NewSessionAgent(SessionAgentOptions{Tools: built.Tools, RestrictedRuns: authorizer}).(*sessionAgent)
			wrapped := agent.tools.Copy()[0]
			resp, err := wrapped.Run(ctx, fantasy.ToolCall{ID: "fetch-call", Name: "view", Input: `{"file_path":"x"}`})
			require.NoError(t, err)
			require.Equal(t, "fetch failure", resp.Content, "Child hook interception must remain omitted")
			require.Equal(t, 1, authorizer.calls, "Private fetch restriction checked once")
			require.Equal(t, map[bool]int{false: 0, true: 1}[bound], ingressCalls)
			recs := records()
			require.Len(t, recs, 1, "Private fetch failure logging exactly once in either binding state")
			require.Equal(t, "fetch-call", recs[0]["tool_call_id"])
			resolved, resolveErr := built.Leaves.Resolve("view")
			require.NoError(t, resolveErr)
			require.NotNil(t, resolved, "private fetch registry keeps the pinned view leaf")
			require.Equal(t, []string{"restricted", "tool"}, policyLeafBaselineStack(resolved))
		})
	}
}

// A CLI model that keeps its own tools never gets the page. "fast role" fails
// without the CheckFetchModel call in agenticFetchTool; "session worker
// override" without the CheckModel field it passes to runSubAgent.
func TestAgenticFetchRefusesUnconfinableCLIModel(t *testing.T) {
	const modelID = "cli-codex-gpt-5-5"
	for _, override := range []bool{false, true} {
		name := "fast role"
		if override {
			name = "session worker override"
		}
		t.Run(name, func(t *testing.T) {
			var fetched atomic.Int64
			page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				fetched.Add(1)
				_, _ = io.WriteString(w, "page")
			}))
			t.Cleanup(page.Close)
			fastSrv := singleTurnSSEServer(nil)
			t.Cleanup(fastSrv.Close)
			h := newRound2LiveHarness(t, fastSrv, fastSrv)
			cfg := h.coord.cfg.Config()
			cfg.Options.DataDirectory = t.TempDir()
			cfg.Providers.Set(cliprovider.ProviderID, config.ProviderConfig{
				ID: cliprovider.ProviderID, Type: cliprovider.ProviderType,
				Models: []catwalk.Model{{ID: modelID, ContextWindow: 200000, DefaultMaxTokens: 1000}},
			})
			sess, err := h.coord.sessions.Create(t.Context(), "parent")
			require.NoError(t, err)
			ctx := context.WithValue(t.Context(), tools.SessionIDContextKey, sess.ID)
			ctx = context.WithValue(ctx, tools.MessageIDContextKey, "msg-unconfinable")
			if override {
				require.NoError(t, h.coord.sessions.UpdateWorkerReviewerModels(ctx, sess.ID,
					&session.ModelSlotUpdate{Provider: cliprovider.ProviderID, Model: modelID}, nil))
				ctx = WithCallOptions(ctx, &CallOptions{WebTurnOptIn: true})
			} else {
				cfg.Models[config.SelectedModelTypeFast] = config.SelectedModel{Provider: cliprovider.ProviderID, Model: modelID}
			}
			tool, err := h.coord.agenticFetchTool(ctx, &http.Client{})
			require.NoError(t, err)

			resp, err := tool.Run(ctx, fantasy.ToolCall{
				ID: "call-unconfinable", Name: tools.AgenticFetchToolName,
				Input: `{"prompt":"read","url":"` + page.URL + `"}`,
			})

			require.NoError(t, err)
			require.True(t, resp.IsError)
			require.Contains(t, resp.Content, "agentic_fetch refused: "+modelID)
			if !override {
				require.Zero(t, fetched.Load(), "refused before the page is fetched")
			}
		})
	}
}
