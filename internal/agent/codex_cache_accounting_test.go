package agent

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy"
	"charm.land/fantasy/providers/google"
	"charm.land/fantasy/providers/openrouter"
	"charm.land/fantasy/providers/vercel"
	"github.com/PHPCraftdream/rush/internal/agent/provider/codexprovider"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/provauth"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/config/domains/oauth"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/stretchr/testify/require"
)

type codexUsageTransport struct {
	payload string
	calls   atomic.Int64
}

func (f *codexUsageTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	f.calls.Add(1)
	if request.Body != nil {
		_ = request.Body.Close()
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(f.payload)),
		Request:    request,
	}, nil
}

func TestCodexCacheAccountingWireToStoredUsage(t *testing.T) {
	for _, method := range []string{"generate", "stream"} {
		for _, cached := range []int64{0, 90, 100} {
			t.Run(fmt.Sprintf("%s/cached-%d", method, cached), func(t *testing.T) {
				transport := &codexUsageTransport{payload: fmt.Sprintf(
					"data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"fixture reply\"}]}],\"usage\":{\"input_tokens\":100,\"output_tokens\":20,\"total_tokens\":120,\"input_tokens_details\":{\"cached_tokens\":%d}}}}\n\n", cached)}
				var decoded, normalized fantasy.Usage
				t.Cleanup(func() {
					if t.Failed() {
						t.Logf("Codex usage fixture: method=%s cached=%d requests=%d decoded=%+v normalized=%+v", method, cached, transport.calls.Load(), decoded, normalized)
					}
				})
				provider, err := codexprovider.New(&http.Client{Transport: transport}, &oauth.Token{AccessToken: "fixture-only"})
				require.NoError(t, err)
				lm, err := provider.LanguageModel(t.Context(), "cache-fixture")
				require.NoError(t, err)
				require.Equal(t, codexprovider.Name, lm.Provider())
				// Codex input is already exclusive of cache reads: the
				// cache profile must not subtract anything (its
				// cacheProfile facet is covered by provauth's own test).
				require.False(t, provauth.KeepAliveEligible(lm.Provider()))
				require.Zero(t, provauth.PromptCacheTTL(lm.Provider()))
				require.Equal(t,
					fantasy.Usage{InputTokens: 100, CacheReadTokens: 90, OutputTokens: 20},
					provauth.NormalizeProviderUsage(lm.Provider(),
						fantasy.Usage{InputTokens: 100, CacheReadTokens: 90, OutputTokens: 20}))
				call := fantasy.Call{Prompt: fantasy.Prompt{fantasy.NewUserMessage("fixture input")}}
				if method == "generate" {
					response, err := lm.Generate(t.Context(), call)
					require.NoError(t, err)
					decoded = response.Usage
				} else {
					stream, err := lm.Stream(t.Context(), call)
					require.NoError(t, err)
					finished := false
					for part := range stream {
						if part.Type == fantasy.StreamPartTypeError {
							require.NoError(t, part.Error)
						}
						if part.Type == fantasy.StreamPartTypeFinish {
							finished = true
							decoded = part.Usage
						}
					}
					require.True(t, finished)
				}
				require.EqualValues(t, 1, transport.calls.Load())
				require.Equal(t, fantasy.Usage{InputTokens: 100 - cached, CacheReadTokens: cached, OutputTokens: 20, TotalTokens: 120}, decoded)
				normalized = provauth.NormalizeProviderUsage(lm.Provider(), decoded)
				require.Equal(t, decoded, normalized, "agent accounting must not subtract cached input a second time")
				require.EqualValues(t, 120, provauth.AddStepUsageTokens(0, normalized))

				env := testEnv(t)
				sess, err := env.sessions.Create(t.Context(), "Codex cache accounting")
				require.NoError(t, err)
				a := &sessionAgent{messages: env.messages}
				model := Model{
					Model:      lm,
					ModelCfg:   config.SelectedModel{Provider: "fixture-codex", Model: "cache-fixture"},
					CatwalkCfg: catwalk.Model{CostPer1MIn: 2, CostPer1MOut: 10, CostPer1MOutCached: 0.2},
				}
				cost := a.updateSessionUsage(model, &sess, normalized, nil)
				wantCost := float64(100-cached)*2/1e6 + float64(cached)*0.2/1e6 + 20*10.0/1e6
				require.InDelta(t, wantCost, cost, 1e-12)
				require.EqualValues(t, 100, sess.PromptTokens)
				require.EqualValues(t, 20, sess.CompletionTokens)
				msg, err := env.messages.Create(t.Context(), sess.ID, message.CreateMessageParams{
					Role: message.Assistant, Parts: []message.ContentPart{message.TextContent{Text: "fixture reply"}},
				})
				require.NoError(t, err)
				a.recordMessageUsage(t.Context(), msg.SessionID, msg.ID, model, normalized, cost, false)
				stored, err := env.messages.Get(t.Context(), msg.SessionID, msg.ID)
				require.NoError(t, err)
				require.NotNil(t, stored.Usage)
				require.EqualValues(t, 100-cached, stored.Usage.InputTokens)
				require.Equal(t, cached, stored.Usage.CacheReadTokens)
				require.EqualValues(t, 120, stored.Usage.TotalTokens)
				require.Equal(t, codexprovider.Name, stored.Usage.Provider)
				require.InDelta(t, wantCost, stored.Usage.CostUSD, 1e-12)
				require.Equal(t, message.CacheSupportNative, stored.Usage.CacheSupport, "a cold Codex response is a measured miss, not n/a")
				ratio, ok := stored.Usage.CacheHitRatio()
				if cached == 0 {
					// A stored native zero read cannot be told from an absent counter:
					// it is reported as ambiguous and states no HIT ratio.
					require.False(t, ok)
					require.True(t, stored.Usage.CacheReadAmbiguous)
				} else {
					require.True(t, ok)
					require.InDelta(t, float64(cached)/100, ratio, 1e-12)
				}
				flat := model
				flat.FlatRate = true
				require.Zero(t, a.updateSessionUsage(flat, &sess, normalized, nil))
			})
		}
	}
}

// Each decoder reports input either with or without the cached tokens, and the
// cache profiles must match it: a subtraction too many or too few is billed.
// Break: set inputIncludesCache on openrouter or vercel, or drop google's.
func TestInclusiveProviderCacheUsageWireToNormalized(t *testing.T) {
	openAIShape := "data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"ok\"},\"finish_reason\":null}]}\n\n" +
		"data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":20,\"total_tokens\":120,\"prompt_tokens_details\":{\"cached_tokens\":90}}}\n\n" +
		"data: [DONE]\n\n"
	geminiShape := "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":100,\"candidatesTokenCount\":20,\"totalTokenCount\":120,\"cachedContentTokenCount\":90}}\n\n"
	for name, tc := range map[string]struct {
		payload string
		build   func(*http.Client) (fantasy.Provider, error)
	}{
		openrouter.Name: {openAIShape, func(c *http.Client) (fantasy.Provider, error) {
			return openrouter.New(openrouter.WithAPIKey("fixture-only"), openrouter.WithHTTPClient(c))
		}},
		vercel.Name: {openAIShape, func(c *http.Client) (fantasy.Provider, error) {
			return vercel.New(vercel.WithAPIKey("fixture-only"), vercel.WithHTTPClient(c))
		}},
		google.Name: {geminiShape, func(c *http.Client) (fantasy.Provider, error) {
			return google.New(google.WithBaseURL("https://fixture.invalid"), google.WithGeminiAPIKey("fixture-only"), google.WithHTTPClient(c))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			provider, err := tc.build(&http.Client{Transport: &codexUsageTransport{payload: tc.payload}})
			require.NoError(t, err)
			lm, err := provider.LanguageModel(t.Context(), "cache-fixture")
			require.NoError(t, err)
			stream, err := lm.Stream(t.Context(), fantasy.Call{Prompt: fantasy.Prompt{fantasy.NewUserMessage("fixture input")}})
			require.NoError(t, err)
			var decoded fantasy.Usage
			for part := range stream {
				require.NotEqual(t, fantasy.StreamPartTypeError, part.Type, "%v", part.Error)
				if part.Type == fantasy.StreamPartTypeFinish {
					decoded = part.Usage
				}
			}
			normalized := provauth.NormalizeProviderUsage(lm.Provider(), decoded)
			require.EqualValues(t, 10, normalized.InputTokens, "decoded=%+v", decoded)
			require.EqualValues(t, 90, normalized.CacheReadTokens, "decoded=%+v", decoded)
		})
	}
}
