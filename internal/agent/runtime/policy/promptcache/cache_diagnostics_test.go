package promptcache

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/stretchr/testify/require"
)

func missMessages() []fantasy.Message {
	return []fantasy.Message{
		fantasy.NewSystemMessage("system-secret"),
		{Role: fantasy.MessageRoleUser, Content: []fantasy.MessagePart{fantasy.TextPart{Text: "user-secret"}}},
		{Role: fantasy.MessageRoleAssistant, Content: []fantasy.MessagePart{fantasy.ToolCallPart{ToolCallID: "call-secret", ToolName: "tool-secret", Input: `{"a":"secret"}`}}},
		{Role: fantasy.MessageRoleTool, Content: []fantasy.MessagePart{fantasy.ToolResultPart{ToolCallID: "call-secret", Output: fantasy.ToolResultOutputContentText{Text: "result-secret"}}}},
		{Role: fantasy.MessageRoleAssistant, Content: []fantasy.MessagePart{fantasy.ReasoningPart{Text: "reasoning-secret"}}},
		{Role: fantasy.MessageRoleAssistant, Content: []fantasy.MessagePart{fantasy.TextPart{Text: "part-secret"}, fantasy.ToolCallPart{ToolCallID: "call-secret-2", ToolName: "tool-secret"}}},
	}
}

// Revert check: computing kinds in a second pass or dropping them leaves
// MessageKinds nil and the first assertion fails.
func TestPreparedCacheDiagnostic_MessageKindsAndRolesSingleSlice(t *testing.T) {
	d := PreparedCacheDiagnostic(missMessages(), nil)
	require.Equal(t, []string{"text", "text", "tool_call", "tool_result", "reasoning", "mixed"}, d.MessageKinds)
	require.Equal(t, []string{"system", "user", "assistant", "tool", "assistant", "assistant"}, d.MessageRoles)
	require.Len(t, d.MessageDigests, len(d.MessageKinds))
	require.Len(t, d.MessageKinds, len(d.MessageRoles))
}

// Revert check: restoring the single history_rewritten fall-through for depth
// <= 2 makes both tail cases fail; removing the depth <= 2 gate or the
// common < len(cur.Digests) gate makes the depth-3 and truncation cases fail
// first.
func TestClassifyCacheMiss_TailOnlyRewriteBoundary(t *testing.T) {
	prev := &CacheRequestObs{Prefix: "pre", Tools: "tools", Model: "p/m", Digests: []string{"a", "b", "c", "d"}, At: time.Now()}
	depth2 := &CacheRequestObs{Prefix: "pre", Tools: "tools", Model: "p/m", Digests: []string{"a", "b", "x", "y"}}
	cause, common := ClassifyCacheMiss(prev, depth2)
	require.Equal(t, CacheMissTailOnlyRewrite, cause, "two rewritten previous positions are the ephemeral tail")
	require.Equal(t, 2, common)
	shortPrev := &CacheRequestObs{Prefix: "pre", Tools: "tools", Model: "p/m", Digests: []string{"a", "b", "c"}, At: time.Now()}
	depth1 := &CacheRequestObs{Prefix: "pre", Tools: "tools", Model: "p/m", Digests: []string{"a", "b", "x"}}
	cause, common = ClassifyCacheMiss(shortPrev, depth1)
	require.Equal(t, CacheMissTailOnlyRewrite, cause, "a changed digest at the last same-position message is the ephemeral tail")
	require.Equal(t, 2, common)
	truncated := &CacheRequestObs{Prefix: "pre", Tools: "tools", Model: "p/m", Digests: []string{"a", "b", "c"}}
	cause, common = ClassifyCacheMiss(prev, truncated)
	require.Equal(t, CacheMissHistoryChanged, cause, "a truncated current history is not a same-position rewrite")
	require.Equal(t, 3, common)
	depth3 := &CacheRequestObs{Prefix: "pre", Tools: "tools", Model: "p/m", Digests: []string{"a", "x", "d", "e"}}
	cause, _ = ClassifyCacheMiss(prev, depth3)
	require.Equal(t, CacheMissHistoryChanged, cause, "differences beyond two previous positions stay history_rewritten")
	grown := &CacheRequestObs{Prefix: "pre", Tools: "tools", Model: "p/m", Digests: []string{"a", "b", "c", "d", "e"}}
	cause, _ = ClassifyCacheMiss(prev, grown)
	require.Equal(t, CacheMissProviderSide, cause, "a pure prefix history is unchanged, not rewritten")
	// Old causes are untouched by the tail rule: earlier switch arms win.
	for _, tc := range []struct {
		prev, cur *CacheRequestObs
		want      string
	}{
		{nil, depth2, CacheMissFirstRequest},
		{prev, &CacheRequestObs{Prefix: "pre", Tools: "t2", Model: "p/m", Digests: depth2.Digests, At: prev.At}, CacheMissToolsChanged},
		{prev, &CacheRequestObs{Prefix: "pre2", Tools: "tools", Model: "p/m", Digests: depth2.Digests, At: prev.At}, CacheMissPrefixChanged},
		{prev, &CacheRequestObs{Prefix: "pre", Tools: "tools", Model: "p/other", Digests: depth2.Digests, At: prev.At}, CacheMissModelChanged},
	} {
		cause, _ = ClassifyCacheMiss(tc.prev, tc.cur)
		require.Equal(t, tc.want, cause)
	}
}

// missLogRows extracts the INFO `agent: prompt cache miss` records.
func missLogRows(t *testing.T, output *bytes.Buffer) []map[string]any {
	t.Helper()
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

// prevObsWithDiff builds a previous observation sharing cur's history up to
// common-1, whose digest at index common genuinely differs, with
// len(prev.Digests) == prevLen so the rewrite depth is prevLen - common.
func prevObsWithDiff(cur *CacheRequestObs, prevLen, common int) *CacheRequestObs {
	digests := append([]string(nil), cur.Digests[:prevLen]...)
	digests[common] = digests[common] + "-changed"
	return &CacheRequestObs{
		Prefix: cur.Prefix, Tools: cur.Tools, Model: cur.Model,
		Digests: digests, Kinds: cur.Kinds[:prevLen], Roles: cur.Roles[:prevLen],
		At: time.Unix(0, 0),
	}
}

func TestLogCacheMiss_DescriptorScenarioAssertions(t *testing.T) {
	var output bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	messages := []fantasy.Message{
		fantasy.NewSystemMessage("system"),
		{Role: fantasy.MessageRoleAssistant, Content: []fantasy.MessagePart{fantasy.ReasoningPart{Text: "reason"}}},
	}
	cur := NewCacheRequestObs(PreparedCacheDiagnostic(messages, nil), "p/m", time.Unix(1, 0))
	prevMessages := append([]fantasy.Message(nil), messages...)
	prevMessages[1] = fantasy.Message{Role: fantasy.MessageRoleAssistant, Content: []fantasy.MessagePart{fantasy.ReasoningPart{Text: "previous"}}}
	prev := NewCacheRequestObs(PreparedCacheDiagnostic(prevMessages, nil), "p/m", time.Unix(0, 0))
	LogCacheMiss(CacheMissLog{SessionHash: "s", Model: "p/m", PromptTokens: 40_000, CachedTokens: 1_000, Cause: CacheMissHistoryChanged, Messages: len(cur.Digests), Common: 1, Cur: cur, Prev: prev})
	rows := missLogRows(t, &output)
	require.Len(t, rows, 1)
	require.Contains(t, rows[0], "first_diff_field")
	require.Contains(t, rows[0], "first_diff_old")
	require.Contains(t, rows[0], "first_diff_new")
}

func TestLogCacheMiss_HistoryAttributesAndNoContentLeakage(t *testing.T) {
	var output bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	d := PreparedCacheDiagnostic(missMessages(), nil)
	cur := NewCacheRequestObs(d, "p/m", time.Unix(1, 0))
	prev := prevObsWithDiff(cur, 5, 4)
	cur.Descriptors = nil
	prev.Descriptors = nil
	// History genuinely differs at index 4 of the current request: the
	// reasoning message. Depth 1 stays a tail-only rewrite.
	LogCacheMiss(CacheMissLog{
		SessionHash: "s", Model: "p/m", PromptTokens: 40000, CachedTokens: 1000,
		Cause: CacheMissTailOnlyRewrite, Messages: len(cur.Digests), Common: 4, PrevMessages: 5, Cur: cur, Prev: prev,
	})
	rows := missLogRows(t, &output)
	require.Len(t, rows, 1)
	require.Equal(t, CacheMissTailOnlyRewrite, rows[0]["cause"])
	require.EqualValues(t, 1, rows[0]["rewrite_depth"])
	require.EqualValues(t, 4, rows[0]["first_diff_idx"])
	require.Equal(t, "assistant", rows[0]["first_diff_role"])
	require.Equal(t, "reasoning", rows[0]["first_diff_kind"])
	want := []string{
		"time", "level", "msg", "session_hash", "model", "prompt_tokens", "cached_tokens",
		"cause", "messages", "common_prefix_messages", "rewrite_depth", "first_diff_idx", "first_diff_role", "first_diff_kind",
	}
	got := make([]string, 0, len(rows[0]))
	for key := range rows[0] {
		got = append(got, key)
	}
	require.ElementsMatch(t, want, got, "the miss record carries exactly these attributes, proving no content leakage")
	require.Equal(t, "INFO", rows[0]["level"])
	for _, secret := range []string{"secret", "call-", "tool-", "part-"} {
		require.NotContains(t, output.String(), secret, "no content, ids, or tool names in the record")
	}
	// Text kind at the first difference: prev length 6, common 1, depth 5.
	output.Reset()
	prevText := prevObsWithDiff(cur, 6, 1)
	LogCacheMiss(CacheMissLog{
		SessionHash: "s", Model: "p/m", PromptTokens: 40000, CachedTokens: 1000,
		Cause: CacheMissHistoryChanged, Messages: len(cur.Digests), Common: 1, PrevMessages: 6, Cur: cur, Prev: prevText,
	})
	rows = missLogRows(t, &output)
	require.Len(t, rows, 1)
	require.Equal(t, CacheMissHistoryChanged, rows[0]["cause"])
	require.EqualValues(t, 5, rows[0]["rewrite_depth"])
	require.EqualValues(t, 1, rows[0]["first_diff_idx"])
	require.Equal(t, "user", rows[0]["first_diff_role"])
	require.Equal(t, "text", rows[0]["first_diff_kind"])
	// Tool call kind at the first difference: prev length 6, common 2, depth 4.
	output.Reset()
	prevCall := prevObsWithDiff(cur, 6, 2)
	LogCacheMiss(CacheMissLog{
		SessionHash: "s", Model: "p/m", PromptTokens: 40000, CachedTokens: 1000,
		Cause: CacheMissHistoryChanged, Messages: len(cur.Digests), Common: 2, PrevMessages: 6, Cur: cur, Prev: prevCall,
	})
	rows = missLogRows(t, &output)
	require.Len(t, rows, 1)
	require.Equal(t, CacheMissHistoryChanged, rows[0]["cause"])
	require.EqualValues(t, 4, rows[0]["rewrite_depth"])
	require.EqualValues(t, 2, rows[0]["first_diff_idx"])
	require.Equal(t, "tool_call", rows[0]["first_diff_kind"])
	require.Equal(t, "assistant", rows[0]["first_diff_role"])
	// Tool result kind at the first difference: prev length 6, common 3, depth 3.
	output.Reset()
	prevResult := prevObsWithDiff(cur, 6, 3)
	LogCacheMiss(CacheMissLog{
		SessionHash: "s", Model: "p/m", PromptTokens: 40000, CachedTokens: 1000,
		Cause: CacheMissHistoryChanged, Messages: len(cur.Digests), Common: 3, PrevMessages: 6, Cur: cur, Prev: prevResult,
	})
	rows = missLogRows(t, &output)
	require.Len(t, rows, 1)
	require.Equal(t, CacheMissHistoryChanged, rows[0]["cause"])
	require.EqualValues(t, 3, rows[0]["rewrite_depth"])
	require.EqualValues(t, 3, rows[0]["first_diff_idx"])
	require.Equal(t, "tool_result", rows[0]["first_diff_kind"])
	require.Equal(t, "tool", rows[0]["first_diff_role"])
	// Unchanged history (prev digests a pure prefix): no history attributes.
	output.Reset()
	LogCacheMiss(CacheMissLog{
		SessionHash: "s", Model: "p/m", PromptTokens: 40000, CachedTokens: 1000,
		Cause: CacheMissProviderSide, Messages: len(cur.Digests), Common: len(cur.Digests), Idle: 2, IdleKnown: true, PrevMessages: len(cur.Digests), Cur: cur, Prev: prev,
	})
	rows = missLogRows(t, &output)
	require.Len(t, rows, 1)
	require.NotContains(t, rows[0], "rewrite_depth")
	require.NotContains(t, rows[0], "first_diff_idx")
	require.NotContains(t, rows[0], "first_diff_role")
	require.NotContains(t, rows[0], "first_diff_kind")
	require.EqualValues(t, 2, rows[0]["idle_s"])
}

// Truncated current history: the four first-difference attributes are omitted
// rather than logging an empty role or an unknown kind as a message value.
func TestLogCacheMiss_TruncationHasNoCurrentMessageAttrs(t *testing.T) {
	var output bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	d := PreparedCacheDiagnostic(missMessages(), nil)
	curAll := NewCacheRequestObs(d, "p/m", time.Unix(1, 0))
	prev := curAll
	cur := &CacheRequestObs{
		Prefix: curAll.Prefix, Tools: curAll.Tools, Model: curAll.Model,
		Digests: curAll.Digests[:4], Kinds: curAll.Kinds[:4], Roles: curAll.Roles[:4],
	}
	// Genuine truncation: cur is exactly the shared prefix of the longer prev.
	LogCacheMiss(CacheMissLog{
		SessionHash: "s", Model: "p/m", PromptTokens: 40000, CachedTokens: 1000,
		Cause: CacheMissHistoryChanged, Messages: len(cur.Digests), Common: len(cur.Digests), PrevMessages: len(prev.Digests), Cur: cur, Prev: prev,
	})
	rows := missLogRows(t, &output)
	require.Len(t, rows, 1)
	require.Equal(t, CacheMissHistoryChanged, rows[0]["cause"])
	require.EqualValues(t, len(prev.Digests)-len(cur.Digests), rows[0]["rewrite_depth"])
	require.EqualValues(t, len(cur.Digests), rows[0]["first_diff_idx"])
	require.NotContains(t, rows[0], "first_diff_role")
	require.NotContains(t, rows[0], "first_diff_kind")
	require.NotContains(t, output.String(), "unknown", "no invented kind placeholder for a missing current message")
}

// Revert check: recognizing only value part forms makes the pointer-form
// cases fall through to text (or, before the file kind existed, file-only
// messages to text); each pointer case fails first.
func TestCacheMessageKind_PointerAndFileForms(t *testing.T) {
	one := func(part fantasy.MessagePart) fantasy.Message {
		return fantasy.Message{Content: []fantasy.MessagePart{part}}
	}
	for _, tc := range []struct {
		name string
		msg  fantasy.Message
		want string
	}{
		{"pointer text", one(&fantasy.TextPart{Text: "x"}), "text"},
		{"pointer tool call", one(&fantasy.ToolCallPart{ToolCallID: "c"}), "tool_call"},
		{"pointer tool result", one(&fantasy.ToolResultPart{ToolCallID: "c"}), "tool_result"},
		{"pointer reasoning", one(&fantasy.ReasoningPart{Text: "r"}), "reasoning"},
		{"pointer file", one(&fantasy.FilePart{}), "file"},
		{"value file", one(fantasy.FilePart{}), "file"},
		{"unknown only", one(fantasy.MessagePart(nil)), "other"},
		{"mixed families", one(&fantasy.TextPart{Text: "x"}), "mixed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "mixed families" {
				tc.msg = fantasy.Message{Content: []fantasy.MessagePart{&fantasy.TextPart{Text: "x"}, fantasy.ReasoningPart{Text: "r"}}}
			}
			require.Equal(t, tc.want, cacheMessageKind(tc.msg))
		})
	}
	// File-only message keeps the file kind through the full diagnostic path.
	d := PreparedCacheDiagnostic([]fantasy.Message{
		fantasy.NewSystemMessage("sys"),
		{Role: fantasy.MessageRoleUser, Content: []fantasy.MessagePart{&fantasy.FilePart{}}},
	}, nil)
	require.Equal(t, []string{"text", "file"}, d.MessageKinds)
}

// Revert check: removing the cause gate in cacheMissHistoryAttrs emits the
// four history attributes for non-history causes too; the NotContains checks
// fail first.
func TestLogCacheMiss_NonHistoryCauseHasNoHistoryAttrs(t *testing.T) {
	var output bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	d := PreparedCacheDiagnostic(missMessages(), nil)
	cur := NewCacheRequestObs(d, "p/m", time.Unix(1, 0))
	prev := prevObsWithDiff(cur, 4, 2)
	prev.Model = "p/old"
	prev.Descriptors = nil
	cur.Descriptors = nil
	LogCacheMiss(CacheMissLog{
		SessionHash: "s", Model: "p/m", PromptTokens: 40000, CachedTokens: 1000,
		Cause: CacheMissModelChanged, Messages: len(cur.Digests), Common: 2, PrevMessages: 4, Cur: cur, Prev: prev,
	})
	rows := missLogRows(t, &output)
	require.Len(t, rows, 1)
	require.Equal(t, CacheMissModelChanged, rows[0]["cause"])
	require.NotContains(t, rows[0], "rewrite_depth")
	require.NotContains(t, rows[0], "first_diff_idx")
	require.NotContains(t, rows[0], "first_diff_role")
	require.NotContains(t, rows[0], "first_diff_kind")
	// The new descriptor keys are asserted in cache_descriptor_test.go.
	want := []string{
		"time", "level", "msg", "session_hash", "model", "prompt_tokens", "cached_tokens",
		"cause", "messages", "common_prefix_messages",
	}
	got := make([]string, 0, len(rows[0]))
	for key := range rows[0] {
		got = append(got, key)
	}
	require.ElementsMatch(t, want, got, "a non-history cause keeps the old exact key set")
}

// Revert check: this pins the entire non-history miss record byte-for-byte
// (timestamp normalized via ReplaceAttr), closing user acceptance to the
// exact current non-history output.
func TestLogCacheMiss_NonHistoryRecordByteIdentical(t *testing.T) {
	var output bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{
		Level: slog.LevelInfo,
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if len(groups) == 0 && a.Key == slog.TimeKey {
				return slog.String(slog.TimeKey, "2000-01-01T00:00:00Z")
			}
			return a
		},
	})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	d := PreparedCacheDiagnostic(missMessages(), nil)
	cur := NewCacheRequestObs(d, "p/m", time.Unix(1, 0))
	prev := prevObsWithDiff(cur, 4, 2)
	prev.Model = "p/old"
	prev.Descriptors = nil
	cur.Descriptors = nil
	LogCacheMiss(CacheMissLog{
		SessionHash: "s", Model: "p/m", PromptTokens: 40000, CachedTokens: 1000,
		Cause: CacheMissModelChanged, Messages: 6, Common: 2, PrevMessages: 4, Cur: cur, Prev: prev,
	})
	want := `{"time":"2000-01-01T00:00:00Z","level":"INFO","msg":"agent: prompt cache miss","session_hash":"s","model":"p/m","prompt_tokens":40000,"cached_tokens":1000,"cause":"model_changed","messages":6,"common_prefix_messages":2}` + "\n"
	require.Equal(t, want, output.String())
}

// Break: initialize messageBytes with 0 instead of 2.
func TestPreparedCacheDiagnosticMessageBytesMatchWholeEncoding(t *testing.T) {
	for _, messages := range [][]fantasy.Message{nil, {}, missMessages()[:1], missMessages()} {
		encoded, err := json.Marshal(messages)
		require.NoError(t, err)
		require.EqualValues(t, len(encoded)+1, PreparedCacheDiagnostic(messages, nil).MessageBytes)
	}
}
