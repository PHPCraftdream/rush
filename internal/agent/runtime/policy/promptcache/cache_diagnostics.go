package promptcache

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"hash"

	"charm.land/fantasy"
)

// CachePreparedDiagnostic describes logical request values, never wire bytes.
// Fingerprints are observations, not evidence that a provider reused a cache.
type CachePreparedDiagnostic struct {
	PrefixFingerprint string `json:"prefix_fingerprint"`
	ToolsFingerprint  string `json:"tools_fingerprint"`
	PrefixBytes       int64  `json:"prefix_logical_bytes"`
	ToolsBytes        int64  `json:"tools_logical_bytes"`
	MessageBytes      int64  `json:"message_logical_bytes"`
	ToolCount         int    `json:"tool_count"`
	// MessageDigests holds one short digest per message, in order, so the next
	// request of the session can tell where its history stopped matching this one.
	MessageDigests []string `json:"-"`
	// MessageKinds and MessageRoles are computed in the same pass as the
	// digests so a cache miss line can name the first differing message's
	// short stable kind and role without a second history walk. They never
	// carry content and are never serialized.
	MessageKinds []string `json:"-"`
	MessageRoles []string `json:"-"`
}

type cacheDigestWriter struct {
	h hash.Hash
	n int64
}

func (w *cacheDigestWriter) Write(p []byte) (int, error) {
	n, err := w.h.Write(p)
	w.n += int64(n)
	return n, err
}

func cacheLogicalDigest(value any) (string, int64) {
	w := &cacheDigestWriter{h: sha256.New()}
	if err := json.NewEncoder(w).Encode(value); err != nil {
		// An unencodable extension is unknown, not an empty request.
		return "", 0
	}
	return hex.EncodeToString(w.h.Sum(nil)), w.n
}

func PreparedCacheDiagnostic(messages []fantasy.Message, tools []fantasy.AgentTool) CachePreparedDiagnostic {
	prefixEnd := 0
	for prefixEnd < len(messages) && messages[prefixEnd].Role == fantasy.MessageRoleSystem {
		prefixEnd++
	}
	prefix, prefixBytes := cacheLogicalDigest(messages[:prefixEnd])
	definitions := make([]struct {
		Info    fantasy.ToolInfo
		Options fantasy.ProviderOptions
	}, len(tools))
	for i, tool := range tools {
		definitions[i].Info = tool.Info()
		definitions[i].Options = tool.ProviderOptions()
	}
	toolHash, toolBytes := cacheLogicalDigest(definitions)
	_, messageBytes := cacheLogicalDigest(messages)
	digests := make([]string, len(messages))
	kinds := make([]string, len(messages))
	roles := make([]string, len(messages))
	for i := range messages {
		d, _ := cacheLogicalDigest(messages[i])
		if len(d) > 16 {
			d = d[:16]
		}
		digests[i] = d
		kinds[i] = cacheMessageKind(messages[i])
		roles[i] = string(messages[i].Role)
	}
	return CachePreparedDiagnostic{
		PrefixFingerprint: prefix, ToolsFingerprint: toolHash,
		PrefixBytes: prefixBytes, ToolsBytes: toolBytes,
		MessageBytes: messageBytes, ToolCount: len(tools),
		MessageDigests: digests, MessageKinds: kinds, MessageRoles: roles,
	}
}

// cacheMessageKind names a message's shape with a short stable kind: text,
// tool_call, tool_result, reasoning, file, or mixed for more than one part
// family. A message with no recognized parts is other; no content is ever
// included. Both value and pointer message part forms are recognized, since
// cloneMessagePart preserves pointer forms.
func cacheMessageKind(m fantasy.Message) string {
	var text, call, result, reasoning, file bool
	for _, part := range m.Content {
		switch part.(type) {
		case fantasy.TextPart, *fantasy.TextPart:
			text = true
		case fantasy.ToolCallPart, *fantasy.ToolCallPart:
			call = true
		case fantasy.ToolResultPart, *fantasy.ToolResultPart:
			result = true
		case fantasy.ReasoningPart, *fantasy.ReasoningPart:
			reasoning = true
		case fantasy.FilePart, *fantasy.FilePart:
			file = true
		}
	}
	recognized := 0
	for _, set := range []bool{text, call, result, reasoning, file} {
		if set {
			recognized++
		}
	}
	switch {
	case recognized == 0:
		return "other"
	case recognized > 1:
		return "mixed"
	case text:
		return "text"
	case call:
		return "tool_call"
	case result:
		return "tool_result"
	case reasoning:
		return "reasoning"
	default:
		return "file"
	}
}
