package promptcache

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"charm.land/fantasy"
	"charm.land/fantasy/providers/openai"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/transportnote"
	"github.com/stretchr/testify/require"
)

func diagnosticTestMessage(parts ...fantasy.MessagePart) fantasy.Message {
	return fantasy.Message{Role: fantasy.MessageRoleAssistant, Content: parts}
}

func testShortHash(s string) string {
	h := sha256.New()
	var n [8]byte
	binary.LittleEndian.PutUint64(n[:], uint64(len(s)))
	_, _ = h.Write(n[:])
	_, _ = h.Write([]byte(s))
	sum := h.Sum(nil)
	return fmt.Sprintf("%04x", binary.LittleEndian.Uint16(sum[:2]))
}

func testOtherHash(s string) string {
	h := sha256.New()
	var n [8]byte
	binary.LittleEndian.PutUint64(n[:], uint64(len(s)))
	_, _ = h.Write(n[:])
	_, _ = h.Write([]byte(s))
	return fmt.Sprintf("%02x", h.Sum(nil)[0])
}

// testOptionKeyShape renders the provider_option_keys shape exactly as
// cacheMessageDescriptorShape does: message digest, all eight per-part digests,
// the overflow digest, and the overflow flag. It is derived only from the
// descriptor produced by cacheDescribeMessage.
func testOptionKeyShape(msg fantasy.Message) string {
	d, _ := cacheDescribeMessage(msg)
	parts := make([]string, 8)
	for i := range parts {
		parts[i] = fmt.Sprintf("%02x", d[descPartOpts+i])
	}
	shape := fmt.Sprintf("message=%04x,parts=%s,extra=%02x",
		binary.LittleEndian.Uint16(d[descMessageOpts:]), strings.Join(parts, ","), d[descExtraOpts])
	if d[descFlags]&descFlagOptionOverflow != 0 {
		shape += ",overflow"
	}
	return shape
}

func testPartOption(key string) fantasy.ProviderOptions {
	return fantasy.ProviderOptions{openai.Name: &openai.ResponsesProviderOptions{}, key: &openai.ResponsesProviderOptions{}}
}

// thirdPartOptions builds a three-text-part message; addKey puts a provider
// option key on the third content part (part index 2), which the old
// parts=%04x shape could not reveal.
func thirdPartOptions(addKey bool) fantasy.Message {
	part := fantasy.TextPart{Text: "third"}
	if addKey {
		part.ProviderOptions = fantasy.ProviderOptions{openai.Name: &openai.ResponsesProviderOptions{}, "third-part-key": &openai.ResponsesProviderOptions{}}
	}
	return fantasy.Message{Role: fantasy.MessageRoleAssistant, Content: []fantasy.MessagePart{fantasy.TextPart{Text: "first"}, fantasy.TextPart{Text: "second"}, part}}
}

func testMissFields(t *testing.T, previous, current *CacheRequestObs) map[string]any {
	t.Helper()
	var output bytes.Buffer
	prior := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(prior) })
	LogCacheMiss(CacheMissLog{
		SessionHash: "s", Model: "p/m", PromptTokens: 40_000, CachedTokens: 1_000,
		Cause: CacheMissHistoryChanged, Messages: 1, Common: 0, Cur: current, Prev: previous,
	})
	var row map[string]any
	require.NoError(t, json.Unmarshal(bytes.TrimSpace(output.Bytes()), &row))
	return row
}

func TestCacheDiagnostic_FirstDiffDescriptorFields(t *testing.T) {
	mk := func(message fantasy.Message) *CacheRequestObs {
		return NewCacheRequestObs(PreparedCacheDiagnostic([]fantasy.Message{message}, nil), "p/m", time.Unix(1, 0))
	}
	text := func(value string) fantasy.Message { return diagnosticTestMessage(fantasy.TextPart{Text: value}) }
	call := func(id, input string) fantasy.Message {
		return diagnosticTestMessage(fantasy.ToolCallPart{ToolCallID: id, ToolName: "tool", Input: input})
	}
	oldOptions := fantasy.Message{Role: fantasy.MessageRoleAssistant, ProviderOptions: fantasy.ProviderOptions{openai.Name: &openai.ResponsesProviderOptions{}}, Content: []fantasy.MessagePart{fantasy.TextPart{Text: "same"}}}
	newOptions := oldOptions
	newOptions.ProviderOptions = fantasy.ProviderOptions{openai.Name: &openai.ResponsesProviderOptions{}, "new-option": &openai.ResponsesProviderOptions{}}
	oldJSON, newJSON := `{"a":1, "b":2}`, `{"b":2,"a":1 }`
	require.Len(t, oldJSON, len(newJSON), "tool JSON encodings have equal byte length")
	cases := []struct {
		name                      string
		old, cur                  fantasy.Message
		field, oldShape, newShape string
	}{
		{"same text bytes changed", text("secret A"), text("secret B"), FirstDiffTextContent, "hash=" + testShortHash("secret A"), "hash=" + testShortHash("secret B")},
		{"option key added", oldOptions, newOptions, FirstDiffProviderOptionKeys, testOptionKeyShape(oldOptions), testOptionKeyShape(newOptions)},
		{"tool input JSON reencoded equal length", call("same-id", oldJSON), call("same-id", newJSON), FirstDiffToolInputJSON, fmt.Sprintf("bytes=14,hash=%s", testShortHash(oldJSON)), fmt.Sprintf("bytes=14,hash=%s", testShortHash(newJSON))},
		{"text bytes changed", text("short"), text("longer"), FirstDiffPartBytes, "total=5,sizes=5", "total=6,sizes=6"},
		{"message-level options", oldOptions, newOptions, FirstDiffProviderOptionKeys, testOptionKeyShape(oldOptions), testOptionKeyShape(newOptions)},
		{"option key added at third part", thirdPartOptions(false), thirdPartOptions(true), FirstDiffProviderOptionKeys, testOptionKeyShape(thirdPartOptions(false)), testOptionKeyShape(thirdPartOptions(true))},
		{"part size changed", text("short"), text("longer"), FirstDiffPartBytes, "total=5,sizes=5", "total=6,sizes=6"},
		{"reasoning part dropped", diagnosticTestMessage(fantasy.ReasoningPart{Text: "reason"}, fantasy.TextPart{Text: "same"}), text("same"), FirstDiffPartKinds, "parts=2,kinds=reasoning,text", "parts=1,kinds=text"},
		{"part added", text("same"), diagnosticTestMessage(fantasy.TextPart{Text: "same"}, fantasy.FilePart{Data: []byte("data")}), FirstDiffPartKinds, "parts=1,kinds=text", "parts=2,kinds=text,file"},
		{"call id added", call("", `{}`), call("call-secret", `{}`), FirstDiffCallIDPresent, "absent", "present"},
		{"reasoning text changed", diagnosticTestMessage(fantasy.ReasoningPart{Text: "alpha"}), diagnosticTestMessage(fantasy.ReasoningPart{Text: "bravo"}), FirstDiffOtherContent, "hash=" + testOtherHash("alpha"), "hash=" + testOtherHash("bravo")},
		{"provider option value ignored", fantasy.Message{Role: fantasy.MessageRoleAssistant, ProviderOptions: fantasy.ProviderOptions{openai.Name: &openai.ResponsesProviderOptions{}}, Content: []fantasy.MessagePart{fantasy.TextPart{Text: "same"}}}, oldOptions, FirstDiffSameShapeOtherBytes, "parts=1,kinds=text", "parts=1,kinds=text"},
		{"call ID value ignored", call("id-one", `{}`), call("id-two", `{}`), FirstDiffSameShapeOtherBytes, "parts=1,kinds=tool_call", "parts=1,kinds=tool_call"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			previous, current := mk(tc.old), mk(tc.cur)
			field, oldShape, newShape := cacheFirstDescriptorDiff(previous.Descriptors[0], current.Descriptors[0])
			require.Equal(t, tc.field, field)
			require.Equal(t, tc.oldShape, oldShape)
			require.Equal(t, tc.newShape, newShape)
			row := testMissFields(t, previous, current)
			require.Equal(t, tc.field, row["first_diff_field"])
			require.Equal(t, tc.oldShape, row["first_diff_old"])
			require.Equal(t, tc.newShape, row["first_diff_new"])
		})
	}
}

func TestCacheDiagnostic_DescriptorBoundAndRequiredShape(t *testing.T) {
	parts := []fantasy.MessagePart{
		fantasy.TextPart{Text: "t"},
		fantasy.ToolCallPart{ToolCallID: "id", Input: `{}`},
		fantasy.ReasoningPart{Text: "r"},
		fantasy.FilePart{Data: []byte("f")},
		fantasy.ToolResultPart{ToolCallID: "result", Output: fantasy.ToolResultOutputContentText{Text: "out"}},
	}
	m := fantasy.Message{Role: fantasy.MessageRoleAssistant, Content: parts}
	d := PreparedCacheDiagnostic([]fantasy.Message{m}, nil)
	desc := d.MessageDescriptors[0]
	require.Len(t, desc, 32)
	require.Equal(t, byte(5), desc[descCount])
	require.Equal(t, kindText, desc[descKinds]&15)
	require.Equal(t, kindToolCall, desc[descKinds]>>4)
	require.Equal(t, kindReasoning, desc[descKinds+1]&15)
	require.Equal(t, kindFile, desc[descKinds+1]>>4)
	require.EqualValues(t, 2, binary.LittleEndian.Uint16(desc[descInputBytes:]))
	require.Equal(t, byte(1), desc[descSizes])
	require.Equal(t, byte(2), desc[descSizes+1])
	require.Equal(t, byte(1), desc[descSizes+2])
	require.Equal(t, byte(1), desc[descSizes+3])
}

func TestCacheDiagnostic_ToolResultIDDoesNotSetCallIDPresent(t *testing.T) {
	resultMsg := fantasy.Message{Role: fantasy.MessageRoleTool, Content: []fantasy.MessagePart{
		fantasy.ToolResultPart{ToolCallID: "nonempty-result-id", Output: fantasy.ToolResultOutputContentText{Text: "out"}},
	}}
	d := PreparedCacheDiagnostic([]fantasy.Message{resultMsg}, nil)
	require.Zero(t, d.MessageDescriptors[0][descFlags]&descFlagCallID)

	callMsg := fantasy.Message{Role: fantasy.MessageRoleAssistant, Content: []fantasy.MessagePart{
		fantasy.ToolCallPart{ToolCallID: "nonempty-call-id", Input: `{}`},
	}}
	d = PreparedCacheDiagnostic([]fantasy.Message{callMsg}, nil)
	require.NotZero(t, d.MessageDescriptors[0][descFlags]&descFlagCallID)
}

func TestCacheDiagnostic_LogsContainNoSentinel(t *testing.T) {
	const sentinel = "LEAK-SENTINEL-883104"
	var output bytes.Buffer
	prior := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(prior) })
	value := sentinel
	m := fantasy.Message{
		Role:            fantasy.MessageRoleAssistant,
		ProviderOptions: fantasy.ProviderOptions{openai.Name: &openai.ResponsesProviderOptions{PromptCacheKey: &value}},
		Content: []fantasy.MessagePart{
			fantasy.TextPart{Text: sentinel, ProviderOptions: fantasy.ProviderOptions{openai.Name: &openai.ResponsesProviderOptions{PromptCacheKey: &value}}},
			fantasy.ToolCallPart{ToolCallID: sentinel, ToolName: "tool", Input: `{"arg":"` + sentinel + `"}`, ProviderOptions: fantasy.ProviderOptions{openai.Name: &openai.ResponsesProviderOptions{PromptCacheKey: &value}}},
			fantasy.FilePart{Data: []byte(sentinel)},
		},
	}
	cur := NewCacheRequestObs(PreparedCacheDiagnostic([]fantasy.Message{m}, nil), "p/m", time.Unix(1, 0))
	prevMsg := m
	prevMsg.Content = append([]fantasy.MessagePart(nil), m.Content...)
	prevMsg.Content[0] = fantasy.TextPart{Text: sentinel + "changed"}
	prev := NewCacheRequestObs(PreparedCacheDiagnostic([]fantasy.Message{prevMsg}, nil), "p/m", time.Unix(0, 0))
	LogCacheRequest(CacheRequestLog{SessionHash: "session-hash", Model: "p/m", PreparedAt: time.Unix(1, 0), Evidence: CacheEvidenceReported, PromptTokens: 40_000, CachedTokens: 1_000})
	LogCacheMiss(CacheMissLog{SessionHash: "session-hash", Model: "p/m", PromptTokens: 40_000, CachedTokens: 1_000, Cause: CacheMissHistoryChanged, Common: 0, Cur: cur, Prev: prev})
	require.NotContains(t, output.String(), sentinel)
	require.Contains(t, output.String(), "agent: cache request")
	require.Contains(t, output.String(), "agent: prompt cache miss")
	require.Contains(t, output.String(), "first_diff_field")
}

func TestLogCacheRequest_FrameModesAreWebsocketOnly(t *testing.T) {
	var output bytes.Buffer
	prior := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(prior) })
	LogCacheRequest(CacheRequestLog{SessionHash: "s", Model: "p/m", HasTransport: true, Transport: transportnote.TransportObs{Transport: transportnote.TransportWebSocket, FrameMode: transportnote.FrameModeFull}})
	LogCacheRequest(CacheRequestLog{SessionHash: "s", Model: "p/m", HasTransport: true, Transport: transportnote.TransportObs{Transport: transportnote.TransportWebSocket, FrameMode: transportnote.FrameModeDelta, DeltaItems: 3}})
	LogCacheRequest(CacheRequestLog{SessionHash: "s", Model: "p/m", HasTransport: true, Transport: transportnote.TransportObs{Transport: transportnote.TransportHTTP}})
	var rows []map[string]any
	for _, line := range bytes.Split(bytes.TrimSpace(output.Bytes()), []byte("\n")) {
		var row map[string]any
		require.NoError(t, json.Unmarshal(line, &row))
		rows = append(rows, row)
	}
	require.Len(t, rows, 3)
	require.Equal(t, transportnote.FrameModeFull, rows[0]["frame_mode"])
	require.NotContains(t, rows[0], "delta_items")
	require.Equal(t, transportnote.FrameModeDelta, rows[1]["frame_mode"])
	require.EqualValues(t, 3, rows[1]["delta_items"])
	require.NotContains(t, rows[2], "frame_mode")
	require.NotContains(t, rows[2], "delta_items")
}
