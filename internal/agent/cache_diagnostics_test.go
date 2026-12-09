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
	"github.com/PHPCraftdream/rush/internal/agent/provider/codexprovider"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/promptcache"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/toolwrap"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/transportnote"
	"github.com/PHPCraftdream/rush/internal/config"
	coresession "github.com/PHPCraftdream/rush/internal/session/service"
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
		{"tail rewrite at depth 2 (mid rewrite)", base, obs("p/m", "pre", "tools", "a", "x", "c", "d"), promptcache.CacheMissTailOnlyRewrite, 1},
		{"tail rewrite at depth 1 (same-position change)", base, obs("p/m", "pre", "tools", "a", "b", "x"), promptcache.CacheMissTailOnlyRewrite, 2},
		{"truncated tail stays history_rewritten", base, obs("p/m", "pre", "tools", "a", "b"), promptcache.CacheMissHistoryChanged, 2},
		{"history rewritten at depth 3", obs("p/m", "pre", "tools", "a", "b", "c", "d"), obs("p/m", "pre", "tools", "a", "x", "c", "d", "e"), promptcache.CacheMissHistoryChanged, 1},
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

// cacheRequestRows extracts the INFO `agent: cache request` records.
func cacheRequestRows(t *testing.T, output *bytes.Buffer) []map[string]any {
	t.Helper()
	var rows []map[string]any
	for _, line := range bytes.Split(bytes.TrimSpace(output.Bytes()), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var row map[string]any
		require.NoError(t, json.Unmarshal(line, &row))
		if row["msg"] == "agent: cache request" {
			rows = append(rows, row)
		}
	}
	return rows
}

// requireExactCacheRequestKeys asserts the exact attribute set of one
// `agent: cache request` JSON record: the standard slog keys plus the fixed
// field set, extended by extra keys (transport facts, idle_s, fallback_reason)
// present only when their facts exist.
func requireExactCacheRequestKeys(t *testing.T, row map[string]any, extra ...string) {
	t.Helper()
	want := []string{
		"time", "level", "msg", "session_hash", "model", "transport", "cache_evidence",
		"prompt_tokens", "cached_tokens", "cached_pct",
	}
	want = append(want, extra...)
	got := make([]string, 0, len(row))
	for key := range row {
		got = append(got, key)
	}
	require.ElementsMatch(t, want, got, "the cache request record must carry exactly these attributes")
	require.Equal(t, "INFO", row["level"], "the cache request line is emitted at INFO")
}

func cacheRequestTurnStream(sessionID string, withDiagnostic bool) *turnStream {
	ts := &turnStream{
		call:       SessionAgentCall{SessionID: sessionID},
		smartModel: Model{Model: &hbFakeModel{provider: codexprovider.Name}, ModelCfg: config.SelectedModel{Provider: "p", Model: "m"}},
	}
	if withDiagnostic {
		ts.cacheDiagnostic = promptcache.PreparedCacheDiagnostic(
			[]fantasy.Message{fantasy.NewSystemMessage("system"), fantasy.NewUserMessage("request")}, nil)
		ts.cachePreparedAt = time.Unix(0, 0)
	}
	return ts
}

// hashIDForTest hashes a session id the way the agent logs do.
func hashIDForTest(sessionID string) string {
	return coresession.HashID(sessionID)
}

// Hand trace: the transport note is joined into the INFO line: websocket,
// exchange_seq 3 (reused), conn_age_ms, cache_evidence reported (positive
// read); fallback_reason absent; the note is consumed, so a second identical
// usage falls back to plain http with no
// exchange facts; the second row is prepared at t=3 after the first usage at
// t=2, so its idle_s is exactly 1. Mutation revert check: if noteCacheRequestAt stops calling
// transportnote.TakeTransport, the first row still carries the note but the
// SECOND row would also claim websocket/seq 3 — the
// `require.Equal(t, "http", rows[1]["transport"])` assertion fails first.
// Mutation revert check: if NoteTransport moves after the DEBUG early return
// in the provider, no note exists at all and the FIRST row's transport is
// "http", failing `require.Equal(t, "websocket", rows[0]["transport"])` first.
// Mutation revert check: if LogCacheRequest drops the `exchange_seq`
// attribute for websocket notes, `require.EqualValues(t, 3,
// rows[0]["exchange_seq"])` fails first — it precedes the exact-key
// `requireExactCacheRequestKeys` call in source order.
func TestCacheRequestLine_WebSocketReusedJoinsTransportFacts(t *testing.T) {
	isolateAllGlobalConfigPaths(t)
	transportnote.ResetTransportNotesForTest()
	promptcache.ResetCacheObsForTest()
	t.Cleanup(func() { transportnote.ResetTransportNotesForTest(); promptcache.ResetCacheObsForTest() })
	var output bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	ts := cacheRequestTurnStream("cache-req-ws", true)
	sessionHash := hashIDForTest("cache-req-ws")
	transportnote.NoteTransport(sessionHash, transportnote.TransportObs{
		Transport: transportnote.TransportWebSocket, ExchangeSeq: 3, ConnAgeMs: 12_000, At: time.Unix(1, 0),
	})
	usage := fantasy.Usage{InputTokens: 900, CacheReadTokens: 100}
	ts.noteCacheRequestAt(usage, false, nil, time.Unix(2, 0))
	ts.cachePreparedAt = time.Unix(3, 0) // prepared t=3 after prior usage t=2 → idle 1
	ts.noteCacheRequestAt(usage, false, nil, time.Unix(3, 0))
	rows := cacheRequestRows(t, &output)
	require.Len(t, rows, 2)
	require.Equal(t, sessionHash, rows[0]["session_hash"])
	require.Equal(t, "p/m", rows[0]["model"])
	require.Equal(t, "websocket", rows[0]["transport"])
	require.Equal(t, promptcache.CacheEvidenceReported, rows[0]["cache_evidence"])
	require.EqualValues(t, 3, rows[0]["exchange_seq"])
	require.EqualValues(t, 12_000, rows[0]["conn_age_ms"])
	require.NotContains(t, rows[0], "fallback_reason")
	require.NotContains(t, rows[0], "idle_s", "no previous observation, no idle_s")
	require.EqualValues(t, 1000, rows[0]["prompt_tokens"])
	require.EqualValues(t, 100, rows[0]["cached_tokens"])
	require.EqualValues(t, 10, rows[0]["cached_pct"])
	// Exact attribute set: base + both websocket facts (no idle_s, no reason).
	requireExactCacheRequestKeys(t, rows[0], "exchange_seq", "conn_age_ms")
	require.Equal(t, sessionHash, rows[1]["session_hash"])
	require.Equal(t, "p/m", rows[1]["model"])
	require.Equal(t, "http", rows[1]["transport"], "the consumed note must not be re-attributed")
	require.Equal(t, promptcache.CacheEvidenceReported, rows[1]["cache_evidence"])
	require.EqualValues(t, 1000, rows[1]["prompt_tokens"])
	require.EqualValues(t, 100, rows[1]["cached_tokens"])
	require.EqualValues(t, 10, rows[1]["cached_pct"])
	require.EqualValues(t, 1, rows[1]["idle_s"], "prepared t=3 minus prior usage t=2")
	require.NotContains(t, rows[1], "exchange_seq")
	require.NotContains(t, rows[1], "conn_age_ms")
	requireExactCacheRequestKeys(t, rows[1], "idle_s") // second observation has history
}

// Hand trace: a websocket side note with known zero counters (first exchange
// on a brand-new connection) must still report both facts: exchange_seq 0 and
// conn_age_ms 0 are present attributes, not omitted ones. Mutation revert
// check: restoring the `ExchangeSeq > 0` / `ConnAgeMs > 0` gating in
// promptcache.LogCacheRequest drops both keys and the exact-attribute
// assertion `requireExactCacheRequestKeys(t, rows[0], "exchange_seq",
// "conn_age_ms")` fails first.
func TestCacheRequestLine_WebSocketZeroCountersArePresent(t *testing.T) {
	isolateAllGlobalConfigPaths(t)
	transportnote.ResetTransportNotesForTest()
	promptcache.ResetCacheObsForTest()
	t.Cleanup(func() { transportnote.ResetTransportNotesForTest(); promptcache.ResetCacheObsForTest() })
	var output bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	ts := cacheRequestTurnStream("cache-req-ws-zero", true)
	zeroHash := hashIDForTest("cache-req-ws-zero")
	transportnote.NoteTransport(zeroHash, transportnote.TransportObs{
		Transport: transportnote.TransportWebSocket, ExchangeSeq: 0, ConnAgeMs: 0, At: time.Unix(1, 0),
	})
	ts.noteCacheRequestAt(fantasy.Usage{InputTokens: 900, CacheReadTokens: 100}, false, nil, time.Unix(2, 0))
	rows := cacheRequestRows(t, &output)
	require.Len(t, rows, 1)
	require.Equal(t, "websocket", rows[0]["transport"])
	require.Equal(t, promptcache.CacheEvidenceReported, rows[0]["cache_evidence"])
	require.Equal(t, zeroHash, rows[0]["session_hash"])
	require.Equal(t, "p/m", rows[0]["model"])
	require.EqualValues(t, 1000, rows[0]["prompt_tokens"])
	require.EqualValues(t, 100, rows[0]["cached_tokens"])
	require.EqualValues(t, 10, rows[0]["cached_pct"])
	require.EqualValues(t, 0, rows[0]["exchange_seq"], "a known zero sequence is a fact, not a missing one")
	require.EqualValues(t, 0, rows[0]["conn_age_ms"], "a known zero connection age is a fact, not a missing one")
	requireExactCacheRequestKeys(t, rows[0], "exchange_seq", "conn_age_ms")
}

// Hand trace: an http_fallback note carries the reason and no exchange facts.
// cache_evidence is reported (positive read). Mutation revert check: if the fallback note's reason is dropped
// (FallbackReason not set by the provider), the
// `require.Equal(t, "acquire_failed", row["fallback_reason"])` assertion
// fails first.
func TestCacheRequestLine_HTTPFallbackCarriesReason(t *testing.T) {
	isolateAllGlobalConfigPaths(t)
	transportnote.ResetTransportNotesForTest()
	promptcache.ResetCacheObsForTest()
	t.Cleanup(func() { transportnote.ResetTransportNotesForTest(); promptcache.ResetCacheObsForTest() })
	var output bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	ts := cacheRequestTurnStream("cache-req-fb", true)
	fallbackHash := hashIDForTest("cache-req-fb")
	transportnote.NoteTransport(fallbackHash, transportnote.TransportObs{
		Transport: transportnote.TransportHTTPFallback, FallbackReason: "acquire_failed", At: time.Unix(1, 0),
	})
	ts.noteCacheRequestAt(fantasy.Usage{InputTokens: 900, CacheReadTokens: 100}, false, nil, time.Unix(2, 0))
	rows := cacheRequestRows(t, &output)
	require.Len(t, rows, 1)
	require.Equal(t, "http_fallback", rows[0]["transport"])
	require.Equal(t, promptcache.CacheEvidenceReported, rows[0]["cache_evidence"])
	require.Equal(t, fallbackHash, rows[0]["session_hash"])
	require.Equal(t, "p/m", rows[0]["model"])
	require.EqualValues(t, 1000, rows[0]["prompt_tokens"])
	require.EqualValues(t, 100, rows[0]["cached_tokens"])
	require.EqualValues(t, 10, rows[0]["cached_pct"])
	require.Equal(t, "acquire_failed", rows[0]["fallback_reason"])
	require.NotContains(t, rows[0], "exchange_seq")
	require.NotContains(t, rows[0], "conn_age_ms")
	requireExactCacheRequestKeys(t, rows[0], "fallback_reason") // first request: no idle_s, no exchange facts
}

// Hand trace: no note left means plain http default with no transport facts,
// and the empty diagnostic still logs the usage (no idle_s, no miss line). A
// second non-estimated usage with a positive prompt and NO cache-read evidence
// (zero read, no typed proof) logs one unreported_zero line with cached_tokens
// 0, proving zero reads are no longer silent. Mutation revert check: if the
// default transport is emitted as
// "websocket" instead of "http", `require.Equal(t, "http", row["transport"])`
// fails first; if the empty diagnostic still suppresses the line, the
// `require.Len(t, rows, 1)` fails first; if the zero read is silenced again
// (the old observed==nil early return), `require.Len(t, rows, 2)` fails
// first.
func TestCacheRequestLine_PlainHTTPAndEmptyDiagnostic(t *testing.T) {
	isolateAllGlobalConfigPaths(t)
	transportnote.ResetTransportNotesForTest()
	promptcache.ResetCacheObsForTest()
	t.Cleanup(func() { transportnote.ResetTransportNotesForTest(); promptcache.ResetCacheObsForTest() })
	var output bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	ts := cacheRequestTurnStream("cache-req-plain", false)
	plainHash := hashIDForTest("cache-req-plain")
	ts.noteCacheRequestAt(fantasy.Usage{InputTokens: 900, CacheReadTokens: 100}, false, nil, time.Unix(2, 0))
	// Zero read, positive prompt, no typed evidence: one unreported_zero line.
	ts.noteCacheRequestAt(fantasy.Usage{InputTokens: 800}, false, nil, time.Unix(3, 0))
	rows := cacheRequestRows(t, &output)
	require.Len(t, rows, 2, "usage is logged even without a prepared diagnostic")
	require.Equal(t, "http", rows[0]["transport"])
	require.Equal(t, promptcache.CacheEvidenceReported, rows[0]["cache_evidence"])
	require.Equal(t, plainHash, rows[0]["session_hash"])
	require.Equal(t, "p/m", rows[0]["model"])
	require.EqualValues(t, 1000, rows[0]["prompt_tokens"])
	require.EqualValues(t, 100, rows[0]["cached_tokens"])
	require.NotContains(t, rows[0], "exchange_seq")
	require.NotContains(t, rows[0], "fallback_reason")
	require.NotContains(t, rows[0], "idle_s")
	require.EqualValues(t, 10, rows[0]["cached_pct"])
	requireExactCacheRequestKeys(t, rows[0]) // base set only: no idle, no facts
	require.Equal(t, "http", rows[1]["transport"])
	require.Equal(t, promptcache.CacheEvidenceUnreportedZero, rows[1]["cache_evidence"], "a zero read without typed proof is labeled, not dropped")
	require.Equal(t, plainHash, rows[1]["session_hash"])
	require.EqualValues(t, 800, rows[1]["prompt_tokens"])
	require.EqualValues(t, 0, rows[1]["cached_tokens"], "an unreported zero reports zero cached tokens")
	require.EqualValues(t, 0, rows[1]["cached_pct"])
	requireExactCacheRequestKeys(t, rows[1]) // still no idle_s: no diagnostic, no prior observation
	require.NotContains(t, output.String(), "agent: prompt cache miss", "no bookkeeping without a diagnostic")
}

// Hand trace: hit (small prompt), two misses (threshold cases) and a typed
// Codex explicit zero each produce exactly one INFO line with
// exact idle_s intervals (miss1: prepared t=2 minus prior usage t=1 → 1;
// miss2: t=4 minus t=2 → 2; zero: t=5 minus t=4 → 1; hit: first request, no
// idle_s); the miss also keeps the existing
// `agent: prompt cache miss` record unchanged; every row's prompt/cached/pct
// triple is asserted against its known usage, and each row's cache_evidence is
// reported for positive reads and explicit_zero for the typed zero. A
// non-positive prompt (an explicit zero on an EMPTY prompt) writes no line at
// all. Mutation revert check: if the
// INFO line were still gated on the miss thresholds, the hit row disappears
// and `require.Len(t, rows, 4)` fails first; if the miss line lost a field,
// the miss-row field assertions below fail first.
func TestCacheRequestLine_HitMissAndExplicitZeroEachLog(t *testing.T) {
	isolateAllGlobalConfigPaths(t)
	transportnote.ResetTransportNotesForTest()
	promptcache.ResetCacheObsForTest()
	t.Cleanup(func() { transportnote.ResetTransportNotesForTest(); promptcache.ResetCacheObsForTest() })
	var output bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	ts := cacheRequestTurnStream("cache-req-all", true)
	hitHash := hashIDForTest("cache-req-all")
	// Hit: small prompt, above thresholds, no miss line.
	ts.noteCacheRequestAt(fantasy.Usage{InputTokens: 900, CacheReadTokens: 100}, false, nil, time.Unix(1, 0))
	// Miss: 40k prompt, 1k read; prepared t=2 after prior usage t=1 → idle 1.
	big := fantasy.Usage{InputTokens: 39_000, CacheReadTokens: 1_000}
	ts.cachePreparedAt = time.Unix(2, 0)
	ts.noteCacheRequestAt(big, false, nil, time.Unix(2, 0))
	// Prepared t=4 after prior usage t=2 → idle 2.
	ts.cachePreparedAt = time.Unix(4, 0)
	ts.noteCacheRequestAt(big, false, nil, time.Unix(4, 0))
	// Explicit zero proven by Codex metadata, positive prompt; prepared t=5
	// after prior usage t=4 → idle 1. (On an EMPTY prompt it would write no line.)
	zero := int64(0)
	ts.cachePreparedAt = time.Unix(5, 0)
	ts.noteCacheRequestAt(fantasy.Usage{InputTokens: 500}, false,
		fantasy.ProviderMetadata{codexprovider.Name: &codexprovider.UsageMetadata{CachedTokens: &zero}}, time.Unix(5, 0))
	rows := cacheRequestRows(t, &output)
	require.Len(t, rows, 4, "hit, two misses, one explicit zero: one INFO line each")
	for i, want := range []struct {
		prompt, cached, pct int64
		evidence            string
	}{
		{1000, 100, 10, promptcache.CacheEvidenceReported},  // hit
		{40000, 1000, 2, promptcache.CacheEvidenceReported}, // miss 1
		{40000, 1000, 2, promptcache.CacheEvidenceReported}, // miss 2
		{500, 0, 0, promptcache.CacheEvidenceExplicitZero},  // typed Codex zero
	} {
		require.Equal(t, hitHash, rows[i]["session_hash"], "row %d session_hash", i)
		require.Equal(t, "p/m", rows[i]["model"], "row %d model", i)
		require.Equal(t, "http", rows[i]["transport"], "row %d transport: no note was left", i)
		require.Equal(t, want.evidence, rows[i]["cache_evidence"], "row %d cache_evidence", i)
		require.EqualValues(t, want.prompt, rows[i]["prompt_tokens"], "row %d prompt_tokens", i)
		require.EqualValues(t, want.cached, rows[i]["cached_tokens"], "row %d cached_tokens", i)
		require.EqualValues(t, want.pct, rows[i]["cached_pct"], "row %d cached_pct", i)
	}
	require.NotContains(t, rows[0], "idle_s")
	require.EqualValues(t, 1, rows[1]["idle_s"], "prepared t=2 minus prior usage t=1")
	require.EqualValues(t, 2, rows[2]["idle_s"], "prepared t=4 minus prior usage t=2")
	require.EqualValues(t, 1, rows[3]["idle_s"], "prepared t=5 minus prior usage t=4")
	require.Contains(t, rows[1], "idle_s", "miss rows keep the idle facts")
	requireExactCacheRequestKeys(t, rows[0]) // hit, first request: no idle_s, no facts
	requireExactCacheRequestKeys(t, rows[1], "idle_s")
	requireExactCacheRequestKeys(t, rows[2], "idle_s")
	requireExactCacheRequestKeys(t, rows[3], "idle_s") // explicit zero, history exists: base + idle_s
	var missRows []map[string]any
	for _, line := range bytes.Split(bytes.TrimSpace(output.Bytes()), []byte("\n")) {
		var row map[string]any
		require.NoError(t, json.Unmarshal(line, &row))
		if row["msg"] == "agent: prompt cache miss" {
			missRows = append(missRows, row)
		}
	}
	require.Len(t, missRows, 2, "both big-prompt observations clear the miss thresholds")
	for _, missRow := range missRows {
		require.Equal(t, "p/m", missRow["model"])
		require.Equal(t, promptcache.CacheMissProviderSide, missRow["cause"])
		require.Contains(t, missRow, "idle_s")
	}
}

// Hand trace: estimated usage proves nothing, so no INFO line is emitted and
// no transport note survives for a later request; an unknown usage with a
// non-positive prompt is equally silent. Mutation revert check: if
// estimated usage still logged, `require.Len(t, rows, 0)` fails first; if the
// note is not dropped, the later plain-http line would wrongly carry
// websocket facts, failing the exact-key assertion on the final row first
// (stray exchange_seq key) and then `require.Equal(t, "http", ...)`; the
// final row's idle_s is exactly 1 (prepared t=4, prior observation t=3).
func TestCacheRequestLine_EstimatedUsageLogsNothingAndDropsNote(t *testing.T) {
	isolateAllGlobalConfigPaths(t)
	transportnote.ResetTransportNotesForTest()
	promptcache.ResetCacheObsForTest()
	t.Cleanup(func() { transportnote.ResetTransportNotesForTest(); promptcache.ResetCacheObsForTest() })
	var output bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	ts := cacheRequestTurnStream("cache-req-est", true)
	transportnote.NoteTransport(hashIDForTest("cache-req-est"), transportnote.TransportObs{
		Transport: transportnote.TransportWebSocket, ExchangeSeq: 2, At: time.Unix(1, 0),
	})
	ts.noteCacheRequestAt(fantasy.Usage{InputTokens: 900, CacheReadTokens: 100}, true, nil, time.Unix(2, 0))
	require.Len(t, cacheRequestRows(t, &output), 0, "estimated usage proves nothing")
	// Unknown usage (no native evidence): also silent.
	ts.noteCacheRequestAt(fantasy.Usage{}, false, nil, time.Unix(3, 0))
	require.Len(t, cacheRequestRows(t, &output), 0)
	// The next observed usage must not inherit the earlier websocket note;
	// prepared t=4 after the unknown observation at t=3 → idle 1.
	ts.cachePreparedAt = time.Unix(4, 0)
	ts.noteCacheRequestAt(fantasy.Usage{InputTokens: 900, CacheReadTokens: 100}, false, nil, time.Unix(4, 0))
	rows := cacheRequestRows(t, &output)
	require.Len(t, rows, 1)
	require.Equal(t, "http", rows[0]["transport"], "facts must not be misattributed to a later request")
	require.Equal(t, promptcache.CacheEvidenceReported, rows[0]["cache_evidence"])
	require.Equal(t, hashIDForTest("cache-req-est"), rows[0]["session_hash"])
	require.Equal(t, "p/m", rows[0]["model"])
	require.EqualValues(t, 1000, rows[0]["prompt_tokens"])
	require.EqualValues(t, 100, rows[0]["cached_tokens"])
	require.EqualValues(t, 10, rows[0]["cached_pct"])
	require.EqualValues(t, 1, rows[0]["idle_s"], "prepared t=4 minus prior observation t=3")
	require.NotContains(t, rows[0], "exchange_seq")
	requireExactCacheRequestKeys(t, rows[0], "idle_s") // history exists, note gone
}

// Hand trace: the FIRST diagnostic-bearing observation (no prior in-process
// observation, prev nil) with a 40k prompt and 1k cached read clears the miss
// thresholds, so it emits one `agent: cache request` line (cache_evidence
// reported) AND the existing
// `agent: prompt cache miss` line with cause first_request_in_process; prev
// nil means no idle_s anywhere. Mutation revert check: restoring the
// `prev == nil` early return in noteCacheRequestAt suppresses the miss line
// on this first request — the `require.Len(t, missRows, 1)` assertion fails
// first (the INFO cache-request row still exists). Mutation revert check: if
// ClassifyCacheMiss were called with cur instead of prev as its first
// argument, the cause would not be first_request_in_process and the
// `require.Equal(t, promptcache.CacheMissFirstRequest, ...)` fails first.
func TestCacheRequestLine_FirstRequestMissKeepsFirstRequestCause(t *testing.T) {
	isolateAllGlobalConfigPaths(t)
	transportnote.ResetTransportNotesForTest()
	promptcache.ResetCacheObsForTest()
	t.Cleanup(func() { transportnote.ResetTransportNotesForTest(); promptcache.ResetCacheObsForTest() })
	var output bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	ts := cacheRequestTurnStream("cache-req-first", true)
	firstHash := hashIDForTest("cache-req-first")
	ts.noteCacheRequestAt(fantasy.Usage{InputTokens: 39_000, CacheReadTokens: 1_000}, false, nil, time.Unix(1, 0))
	rows := cacheRequestRows(t, &output)
	require.Len(t, rows, 1)
	require.Equal(t, firstHash, rows[0]["session_hash"])
	require.Equal(t, "p/m", rows[0]["model"])
	require.Equal(t, "http", rows[0]["transport"], "no side note was left, plain http default")
	require.Equal(t, promptcache.CacheEvidenceReported, rows[0]["cache_evidence"])
	require.EqualValues(t, 40000, rows[0]["prompt_tokens"])
	require.EqualValues(t, 1000, rows[0]["cached_tokens"])
	require.EqualValues(t, 2, rows[0]["cached_pct"])
	requireExactCacheRequestKeys(t, rows[0]) // first request: base set only, no idle_s, no facts
	var missRows []map[string]any
	for _, line := range bytes.Split(bytes.TrimSpace(output.Bytes()), []byte("\n")) {
		var row map[string]any
		require.NoError(t, json.Unmarshal(line, &row))
		if row["msg"] == "agent: prompt cache miss" {
			missRows = append(missRows, row)
		}
	}
	require.Len(t, missRows, 1, "the first diagnostic-bearing request keeps its miss line")
	require.Equal(t, promptcache.CacheMissFirstRequest, missRows[0]["cause"])
	require.NotContains(t, missRows[0], "idle_s")
}

// Hand trace: two prepared diagnostics of the same session whose shared tail
// was rewritten (the previous request's last two digest positions differ from
// the current same-position messages) emit the miss line with cause
// tail_only_rewrite and the four first-difference
// attributes locating the first differing current message. Mutation revert
// check: removing the Cur/Prev fields from the CacheMissLog literal drops the
// four attributes and the exact-key assertion fails first; restoring
// history_rewritten for depth <= 2 flips the cause assertion first.
func TestCacheMissLine_TailOnlyRewriteCarriesFirstDifference(t *testing.T) {
	isolateAllGlobalConfigPaths(t)
	promptcache.ResetCacheObsForTest()
	t.Cleanup(promptcache.ResetCacheObsForTest)
	var output bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	f := newAttemptFixture(t, "cache-miss-tail", attemptFixtureOpts{noIdle: true})
	ts := guardPrepareStream(t, f, f.model, 0)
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
	_, _, err := ts.prepareStep(context.Background(), fantasy.PrepareStepFunctionOptions{Messages: msgs("system-secret", "one-secret", "two-secret", "three-secret")})
	require.NoError(t, err)
	big := fantasy.Usage{InputTokens: 39_000, CacheReadTokens: 1_000}
	ts.noteCacheRequest(big, false, nil)
	_, _, err = ts.prepareStep(context.Background(), fantasy.PrepareStepFunctionOptions{Messages: msgs("system-secret", "one-secret", "two-rewritten", "three-secret")})
	require.NoError(t, err)
	ts.noteCacheRequest(big, false, nil)
	var missRows []map[string]any
	for _, line := range bytes.Split(bytes.TrimSpace(output.Bytes()), []byte("\n")) {
		var row map[string]any
		require.NoError(t, json.Unmarshal(line, &row))
		if row["msg"] == "agent: prompt cache miss" {
			missRows = append(missRows, row)
		}
	}
	require.Len(t, missRows, 2)
	last := missRows[1]
	require.Equal(t, promptcache.CacheMissTailOnlyRewrite, last["cause"])
	require.EqualValues(t, 2, last["rewrite_depth"])
	require.EqualValues(t, 2, last["first_diff_idx"])
	require.Equal(t, "user", last["first_diff_role"])
	require.Equal(t, "text", last["first_diff_kind"])
	require.NotContains(t, output.String(), "secret", "no message content in either miss line")
}
