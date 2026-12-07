package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"slices"
	"strconv"
	"testing"
	"time"

	usagepolicy "github.com/PHPCraftdream/rush/internal/agent/runtime/policy/usage"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/promptcache"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/toolwrap"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/stretchr/testify/require"
)

type cacheSchemaTool struct {
	fantasy.AgentTool
	info fantasy.ToolInfo
}

func (t cacheSchemaTool) Info() fantasy.ToolInfo { return t.info }

func TestCachePrefix_FinalAdmittedBatchToolsCanonical(t *testing.T) {
	isolateAllGlobalConfigPaths(t)
	env := testEnv(t)
	coord := newToolPinningCoordinator(t, env, false)
	bindBatchInventoryControls(t, coord)
	cfg := coord.cfg.Config()
	agentCfg := cfg.Agents[config.AgentCoder]
	agentCfg.AllowedMCP = map[string][]string{}
	build := func(allowed []string) []fantasy.AgentTool {
		t.Helper()
		agentCfg.AllowedTools = allowed
		opts := &CallOptions{DisableSubAgents: true}
		scope := EnsureCallBuildScope(opts)
		defer scope.Close()
		ctx := WithCallOptions(batchCallCtx("cache-final-admitted"), opts)
		got, err := coord.buildTools(ctx, cfg, agentCfg, false)
		require.NoError(t, err)
		return got
	}
	allowed := []string{"view", "todos", "batch_stop", "batch_output", "batch_status"}
	forward := build(allowed)
	reverseAllowed := slices.Clone(allowed)
	slices.Reverse(reverseAllowed)
	reverse := build(reverseAllowed)
	want := []string{"batch_add", "batch_output", "batch_run", "batch_status", "batch_stop", "todos", "view"}
	require.Equal(t, want, pinnedToolNames(forward), "sorting the earlier placeholders is insufficient: installed controls must participate")
	require.Equal(t, want, pinnedToolNames(reverse))
	for i := range forward {
		require.Equal(t, forward[i].Info(), reverse[i].Info())
	}
	messages := []fantasy.Message{fantasy.NewSystemMessage("stable prefix")}
	first := promptcache.PreparedCacheDiagnostic(messages, toolwrap.WithProviderOptionsOnLast(forward, cacheOpts()))
	second := promptcache.PreparedCacheDiagnostic(messages, toolwrap.WithProviderOptionsOnLast(reverse, cacheOpts()))
	require.Equal(t, first, second, "the fingerprint must describe the final marked schema, including controls")
	for _, tool := range forward {
		require.Empty(t, tool.ProviderOptions(), "diagnostics and markers must not mutate the pinned tools")
	}
	narrowed := build([]string{"view"})
	require.Equal(t, []string{"batch_add", "batch_run", "view"}, pinnedToolNames(narrowed))
	require.NotEqual(t, first.ToolsFingerprint, promptcache.PreparedCacheDiagnostic(messages, narrowed).ToolsFingerprint, "authority changes must change the observed schema")
}

func TestCachePrefix_PrepareStepDoesNotMutateRetainedMessagesOrPinnedTools(t *testing.T) {
	isolateAllGlobalConfigPaths(t)
	t.Setenv("RUSH_DISABLE_ANTHROPIC_CACHE", "false")
	var output bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	f := newAttemptFixture(t, "cache-step-clone", attemptFixtureOpts{noIdle: true})
	ts := guardPrepareStream(t, f, f.model, 0)
	ts.promptPrefix = "prefix pinned to this call"
	ts.call.Tools = []fantasy.AgentTool{newProviderOptionsTestTool("zeta"), newProviderOptionsTestTool("alpha")}
	messages := []fantasy.Message{fantasy.NewSystemMessage("system"), fantasy.NewUserMessage("request")}
	messages[0].ProviderOptions = cacheOpts()
	before := usagepolicy.CloneFantasyMessages(messages)
	_, prepared, err := ts.prepareStep(context.Background(), fantasy.PrepareStepFunctionOptions{Messages: messages})
	require.NoError(t, err)
	require.Equal(t, before, messages, "per-step cache marker clearing must not write through fantasy's retained slice")
	require.Equal(t, []string{"zeta", "alpha"}, pinnedToolNames(prepared.Tools), "explicit pinned ordering must survive preparation")
	require.Empty(t, ts.call.Tools[1].ProviderOptions())
	require.NotEmpty(t, prepared.Tools[1].ProviderOptions())
	require.Equal(t, "prefix pinned to this call", prepared.Messages[0].Content[0].(fantasy.TextPart).Text)
	wantDiagnostic := promptcache.PreparedCacheDiagnostic(prepared.Messages, prepared.Tools)
	require.Equal(t, wantDiagnostic, promptcache.PreparedCacheDiagnostic(ts.stepMessages, ts.stepTools))
	require.Equal(t, wantDiagnostic, ts.cacheDiagnostic, "the diagnostic must be captured after all step assembly")
	output.Reset()
	_, err = ts.applyStepUsage(fantasy.StepResult{Response: fantasy.Response{Usage: fantasy.Usage{InputTokens: 10, OutputTokens: 2, TotalTokens: 12}}})
	require.NoError(t, err)
	var observation map[string]any
	for _, line := range bytes.Split(bytes.TrimSpace(output.Bytes()), []byte("\n")) {
		var row map[string]any
		require.NoError(t, json.Unmarshal(line, &row))
		if row["msg"] == "agent: prompt cache observation" {
			observation = row
		}
	}
	require.NotNil(t, observation, "applyStepUsage must emit the prepared diagnostic")
	require.Equal(t, wantDiagnostic.ToolsFingerprint, observation["tools_fingerprint"])
	require.Equal(t, wantDiagnostic.PrefixFingerprint, observation["prefix_fingerprint"])
	require.Nil(t, observation["cached_tokens"], "a zero counter without presence evidence remains unknown")
}

// Revert check: re-gating PreparedCacheDiagnostic behind Debug leaves the
// digests empty at INFO and the miss line never fires.
func TestCacheMissLine_FiresAtInfoLevel(t *testing.T) {
	isolateAllGlobalConfigPaths(t)
	promptcache.ResetCacheObsForTest()
	t.Cleanup(promptcache.ResetCacheObsForTest)
	var output bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	f := newAttemptFixture(t, "cache-miss-info", attemptFixtureOpts{noIdle: true})
	ts := guardPrepareStream(t, f, f.model, 0)
	messages := []fantasy.Message{fantasy.NewSystemMessage("system"), fantasy.NewUserMessage("request")}
	_, _, err := ts.prepareStep(context.Background(), fantasy.PrepareStepFunctionOptions{Messages: messages})
	require.NoError(t, err)
	require.NotEmpty(t, ts.cacheDiagnostic.MessageDigests, "digests must be prepared without Debug logging")
	big := fantasy.Usage{InputTokens: 40_000, CacheReadTokens: 1_000, OutputTokens: 10}
	ts.noteCacheRequest(big, false, nil)
	ts.noteCacheRequest(big, false, nil)
	require.Contains(t, output.String(), "agent: prompt cache miss")
	require.Contains(t, output.String(), promptcache.CacheMissProviderSide)
}

func TestCacheDiagnostic_MapPermutationsPreserveArraysAndSemantics(t *testing.T) {
	mkTool := func(parameters map[string]any, required []string) fantasy.AgentTool {
		return cacheSchemaTool{AgentTool: newProviderOptionsTestTool("fixture"), info: fantasy.ToolInfo{
			Name: "fixture", Description: "schema", Parameters: parameters, Required: required,
		}}
	}
	first := mkTool(map[string]any{"z": map[string]any{"enum": []string{"first", "second"}, "type": "string"}, "a": map[string]any{"type": "number"}}, []string{"z", "a"})
	permuted := mkTool(map[string]any{"a": map[string]any{"type": "number"}, "z": map[string]any{"type": "string", "enum": []string{"first", "second"}}}, []string{"z", "a"})
	messages := []fantasy.Message{fantasy.NewSystemMessage("system-secret"), fantasy.NewUserMessage("request-secret")}
	baseline := promptcache.PreparedCacheDiagnostic(messages, []fantasy.AgentTool{first})
	require.Equal(t, baseline, promptcache.PreparedCacheDiagnostic(messages, []fantasy.AgentTool{permuted}))
	reorderedArray := mkTool(map[string]any{"a": map[string]any{"type": "number"}, "z": map[string]any{"type": "string", "enum": []string{"second", "first"}}}, []string{"z", "a"})
	require.NotEqual(t, baseline.ToolsFingerprint, promptcache.PreparedCacheDiagnostic(messages, []fantasy.AgentTool{reorderedArray}).ToolsFingerprint)
	changedSchema := mkTool(map[string]any{"a": map[string]any{"type": "boolean"}, "z": map[string]any{"type": "string", "enum": []string{"first", "second"}}}, []string{"z", "a"})
	require.NotEqual(t, baseline.ToolsFingerprint, promptcache.PreparedCacheDiagnostic(messages, []fantasy.AgentTool{changedSchema}).ToolsFingerprint)
	changedRequired := mkTool(first.Info().Parameters, []string{"z"})
	require.NotEqual(t, baseline.ToolsFingerprint, promptcache.PreparedCacheDiagnostic(messages, []fantasy.AgentTool{changedRequired}).ToolsFingerprint)
	require.Equal(t, []string{"z", "a"}, first.Info().Required)
	changedHistory := []fantasy.Message{messages[0], fantasy.NewUserMessage("different request")}
	require.Equal(t, baseline.PrefixFingerprint, promptcache.PreparedCacheDiagnostic(changedHistory, []fantasy.AgentTool{first}).PrefixFingerprint)
	changedPrefix := []fantasy.Message{fantasy.NewSystemMessage("different system"), messages[1]}
	require.NotEqual(t, baseline.PrefixFingerprint, promptcache.PreparedCacheDiagnostic(changedPrefix, []fantasy.AgentTool{first}).PrefixFingerprint)
	require.Greater(t, baseline.MessageBytes, baseline.PrefixBytes)
}

func TestCacheDiagnostic_AmbiguousZeroAndContentFreeLog(t *testing.T) {
	require.Nil(t, promptcache.ObservedCacheReadTokens(fantasy.Usage{}, false, "", nil), "fantasy.Usage alone cannot distinguish omitted cached_tokens from explicit zero")
	require.Nil(t, promptcache.ObservedCacheReadTokens(fantasy.Usage{CacheReadTokens: 10}, true, "", nil))
	require.EqualValues(t, 10, *promptcache.ObservedCacheReadTokens(fantasy.Usage{CacheReadTokens: 10}, false, "", nil))
	var output bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	messages := []fantasy.Message{fantasy.NewSystemMessage("system-secret"), fantasy.NewUserMessage("arguments-secret")}
	ts := &turnStream{cacheDiagnostic: promptcache.PreparedCacheDiagnostic(messages, nil), cachePreparedAt: time.Now()}
	ts.logCacheStepUsage(fantasy.Usage{}, false, nil)
	var row map[string]any
	require.NoError(t, json.Unmarshal(output.Bytes(), &row))
	require.Contains(t, row, "cached_tokens")
	require.Nil(t, row["cached_tokens"])
	require.NotContains(t, output.String(), "system-secret")
	require.NotContains(t, output.String(), "arguments-secret")
	require.Contains(t, row["byte_measurement"], "not wire bytes")
	require.Contains(t, row["semantic_invalidation_expectation"], "do not identify the cause")
}

func TestCacheIdleSeconds_UsesNextPreRequestTime(t *testing.T) {
	// Revert check: storing preparedAt as CacheRequestObs.At makes the first
	// emitted idle_s 4, failing the exact-zero output assertion below.
	// Revert check: using current observedAt instead of cachePreparedAt for
	// idle makes the first emitted idle_s 4, failing that same assertion first.
	// Revert check: appending idle_s with no previous observation fails the
	// restart output assertion that idle_s is absent.
	promptcache.ResetCacheObsForTest()
	defer promptcache.ResetCacheObsForTest()
	var output bytes.Buffer
	previousHandler := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelInfo})))
	defer slog.SetDefault(previousHandler)
	diagnostic := promptcache.PreparedCacheDiagnostic([]fantasy.Message{fantasy.NewUserMessage("cache-idle")}, nil)
	const sessionID = "cache-idle-regression"
	observe := func(preparedAt, observedAt time.Time) {
		ts := &turnStream{
			cacheDiagnostic: diagnostic,
			cachePreparedAt: preparedAt,
			call:            SessionAgentCall{SessionID: sessionID},
		}
		ts.noteCacheRequestAt(fantasy.Usage{InputTokens: 39_000, CacheReadTokens: 1_000}, false, nil, observedAt)
	}
	idleFromOutput := func() []map[string]any {
		var rows []map[string]any
		for _, line := range bytes.Split(bytes.TrimSpace(output.Bytes()), []byte("\n")) {
			if len(line) == 0 {
				continue
			}
			var row map[string]any
			require.NoError(t, json.Unmarshal(line, &row))
			if row["msg"] == "agent: prompt cache miss" {
				rows = append(rows, row)
			}
		}
		return rows
	}

	// Prior completion t=0, next prepared immediately t=0, next completion t=4.
	observe(time.Unix(-4, 0), time.Unix(0, 0))
	output.Reset()
	observe(time.Unix(0, 0), time.Unix(4, 0))
	rows := idleFromOutput()
	require.Len(t, rows, 1)
	require.EqualValues(t, float64(0), rows[0]["idle_s"])

	// Prior completion t=0, 24-second pause, next prepared t=24 and completes t=28.
	promptcache.ResetCacheObsForTest()
	output.Reset()
	observe(time.Unix(0, 0), time.Unix(0, 0))
	output.Reset()
	observe(time.Unix(24, 0), time.Unix(28, 0))
	rows = idleFromOutput()
	require.Len(t, rows, 1)
	require.EqualValues(t, float64(24), rows[0]["idle_s"])

	// First request after process restart: no idle_s field at all.
	promptcache.ResetCacheObsForTest()
	output.Reset()
	observe(time.Unix(24, 0), time.Unix(28, 0))
	rows = idleFromOutput()
	require.Len(t, rows, 1)
	require.NotContains(t, rows[0], "idle_s")
}

func obs(model, prefix, tools string, digests ...string) *promptcache.CacheRequestObs {
	return &promptcache.CacheRequestObs{Prefix: prefix, Tools: tools, Model: model, Digests: digests, At: time.Now()}
}

func TestClassifyCacheMiss(t *testing.T) {
	base := obs("p/m", "pre", "tools", "a", "b", "c")
	tests := []struct {
		name       string
		prev, cur  *promptcache.CacheRequestObs
		wantCause  string
		wantCommon int
	}{
		{"first request", nil, obs("p/m", "pre", "tools", "a"), promptcache.CacheMissFirstRequest, 0},
		{"history only grew", base, obs("p/m", "pre", "tools", "a", "b", "c", "d"), promptcache.CacheMissProviderSide, 3},
		{"model changed", base, obs("p/other", "pre", "tools", "a", "b", "c", "d"), promptcache.CacheMissModelChanged, 3},
		{"system prefix changed", base, obs("p/m", "pre2", "tools", "a", "b", "c", "d"), promptcache.CacheMissPrefixChanged, 3},
		{"tools changed", base, obs("p/m", "pre", "tools2", "a", "b", "c", "d"), promptcache.CacheMissToolsChanged, 3},
		{"history rewritten in the middle", base, obs("p/m", "pre", "tools", "a", "x", "c", "d"), promptcache.CacheMissHistoryChanged, 1},
		{"history truncated", base, obs("p/m", "pre", "tools", "a", "b"), promptcache.CacheMissHistoryChanged, 2},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cause, common := promptcache.ClassifyCacheMiss(tc.prev, tc.cur)
			require.Equal(t, tc.wantCause, cause)
			require.Equal(t, tc.wantCommon, common)
		})
	}
}

// The per-message digests must move only where the message moved, otherwise the
// divergence index in the log line is meaningless.
func TestPreparedCacheDiagnostic_MessageDigestsLocateTheChange(t *testing.T) {
	msgs := func(texts ...string) []fantasy.Message {
		out := make([]fantasy.Message, len(texts))
		for i, s := range texts {
			role := fantasy.MessageRoleUser
			if i == 0 {
				role = fantasy.MessageRoleSystem
			}
			out[i] = fantasy.Message{Role: role, Content: []fantasy.MessagePart{fantasy.TextPart{Text: s}}}
		}
		return out
	}
	a := promptcache.PreparedCacheDiagnostic(msgs("sys", "one", "two", "three"), nil)
	b := promptcache.PreparedCacheDiagnostic(msgs("sys", "one", "TWO", "three"), nil)
	require.Len(t, a.MessageDigests, 4)
	require.Equal(t, 2, promptcache.CommonPrefixLen(a.MessageDigests, b.MessageDigests))
	grown := promptcache.PreparedCacheDiagnostic(msgs("sys", "one", "two", "three", "four"), nil)
	require.Equal(t, 4, promptcache.CommonPrefixLen(a.MessageDigests, grown.MessageDigests))
}

func TestSwapCacheObs_BoundedAndReturnsPrevious(t *testing.T) {
	promptcache.ResetCacheObsForTest()
	first := obs("p/m", "p", "t", "a")
	require.Nil(t, promptcache.SwapCacheObs("s", first))
	require.Same(t, first, promptcache.SwapCacheObs("s", obs("p/m", "p", "t", "a", "b")))
	for i := 0; i < promptcache.CacheObsMaxSessions+40; i++ {
		promptcache.SwapCacheObs("k"+strconv.Itoa(i), obs("p/m", "p", "t"))
	}
	require.LessOrEqual(t, promptcache.CacheObsSessions(), promptcache.CacheObsMaxSessions+1)
}
