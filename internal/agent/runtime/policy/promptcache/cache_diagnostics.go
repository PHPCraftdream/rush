package promptcache

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"hash/fnv"
	"sort"
	"strings"

	"charm.land/fantasy"
)

// CachePreparedDiagnostic describes logical request values, never wire bytes.
// Fingerprints are observations, not evidence that a provider reused a cache.
type CachePreparedDiagnostic struct {
	PrefixFingerprint  string                   `json:"prefix_fingerprint"`
	ToolsFingerprint   string                   `json:"tools_fingerprint"`
	PrefixBytes        int64                    `json:"prefix_logical_bytes"`
	ToolsBytes         int64                    `json:"tools_logical_bytes"`
	MessageBytes       int64                    `json:"message_logical_bytes"`
	ToolCount          int                      `json:"tool_count"`
	MessageDigests     []string                 `json:"-"`
	MessageKinds       []string                 `json:"-"`
	MessageRoles       []string                 `json:"-"`
	MessageDescriptors []CacheMessageDescriptor `json:"-"`
}

// CacheMessageDescriptor is exactly 32 bytes per message and contains only
// bounded shape metadata and digests. It never stores message content, IDs,
// file bytes, or provider-option values.
type CacheMessageDescriptor [32]byte

// Layout: count:u8, flags:u8, eight packed ordered part kinds:u32, total logical
// bytes:u24, four exact part sizes:u8 each (255 means saturated), message option
// key digest:u16, first eight per-part option key digests:u8 each, overflow-part
// option digest:u8, tool-input JSON bytes:u16/hash:u16, text hash:u16, other
// content hash:u8, tail-kind hash:u8. Total: exactly 32 bytes. Flags identify
// count/kind/size/byte saturation or omitted parts; no content or option values.
const (
	descCount       = 0
	descFlags       = 1
	descKinds       = 2
	descTotal       = 6
	descSizes       = 9
	descMessageOpts = 13
	descPartOpts    = 15
	descExtraOpts   = 23
	descInputBytes  = 24
	descInputHash   = 26
	descTextHash    = 28
	descOtherHash   = 30
	descTailKinds   = 31
)

const (
	descFlagCallID byte = 1 << iota
	descFlagKindOverflow
	descFlagTotalOverflow
	descFlagSizeOverflow
	descFlagInputOverflow
	descFlagCountOverflow
	descFlagOptionOverflow
)

const (
	kindOther byte = iota
	kindText
	kindToolCall
	kindToolResult
	kindReasoning
	kindFile
)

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
		return "", 0
	}
	return hex.EncodeToString(w.h.Sum(nil)), w.n
}

// PreparedCacheDiagnostic computes descriptors in the existing ordered
// per-message pass; only fixed-size summaries are retained for later miss logs.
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
	digests := make([]string, len(messages))
	kinds := make([]string, len(messages))
	roles := make([]string, len(messages))
	descriptors := make([]CacheMessageDescriptor, len(messages))
	// The size of the whole history as JSON, without encoding it a second time.
	messageBytes := int64(2)
	if len(messages) == 0 {
		_, messageBytes = cacheLogicalDigest(messages)
	}
	for i := range messages {
		digest, size := cacheLogicalDigest(messages[i])
		messageBytes += size
		descriptors[i], kinds[i] = cacheDescribeMessage(messages[i])
		if len(digest) > 16 {
			digest = digest[:16]
		}
		digests[i] = digest
		roles[i] = string(messages[i].Role)
	}
	return CachePreparedDiagnostic{
		PrefixFingerprint: prefix, ToolsFingerprint: toolHash,
		PrefixBytes: prefixBytes, ToolsBytes: toolBytes,
		MessageBytes: messageBytes, ToolCount: len(tools),
		MessageDigests: digests, MessageKinds: kinds, MessageRoles: roles,
		MessageDescriptors: descriptors,
	}
}

// cacheDescribeMessage builds the 32-byte per-message descriptor. Several
// resolution limits are accepted by design: call-ID presence collapses to one
// message-wide bit (per-part presence and call-ID values are not compared);
// tool-call input content is hashed by a separate inputHash accumulator
// (cacheHashPart/writeHashText) of which the descriptor retains only the
// first two bytes (16 bits) plus a 16-bit saturation-capped total input byte
// length, so equal-length content changes are detectable except under hash
// collisions; per-part provider-option key digests keep only the first eight
// parts, with the remaining parts folded into a one-byte overflow digest.
// The retained truncated hash families are: 16-bit message-option digest,
// 16-bit text hash, 16-bit tool-input hash, 8-bit other-content hash,
// 8-bit per-part option key digests, 8-bit overflow-option digest, and
// 8-bit tail-kind digest. The full message digest is not stored in the
// descriptor, so equal descriptors may be caused either by values the
// descriptor deliberately does not inspect (provider-option values, call-ID
// values) or by collisions in these truncated retained hashes; such
// equal-descriptor cases resolve to same_shape_other_bytes.
func cacheDescribeMessage(m fantasy.Message) (d CacheMessageDescriptor, kind string) {
	messageOptionHash := cacheOptionHash(m.ProviderOptions, 'm', ^uint32(0))
	copy(d[descMessageOpts:descMessageOpts+2], messageOptionHash[:2])
	textHash, inputHash, otherHash, tailKindHash := sha256.New(), sha256.New(), sha256.New(), fnv.New32a()
	count := len(m.Content)
	if count > 255 {
		count = 255
		d[descFlags] |= descFlagCountOverflow
	}
	d[descCount] = byte(count)
	if len(m.Content) > 8 {
		d[descFlags] |= descFlagKindOverflow
	}
	if len(m.Content) > 4 {
		d[descFlags] |= descFlagSizeOverflow
	}
	var total, inputBytes uint64
	extraOptionHash := fnv.New32a()
	var text, call, result, reasoning, file bool
	for i, part := range m.Content {
		kind, partBytes := cachePartShape(part)
		if i < 8 {
			at := descKinds + i/2
			if i%2 == 0 {
				d[at] = kind & 0x0f
			} else {
				d[at] |= (kind & 0x0f) << 4
			}
		} else {
			_, _ = tailKindHash.Write([]byte{kind})
		}
		if i < 4 {
			size := partBytes
			if size > 255 {
				size = 255
				d[descFlags] |= descFlagSizeOverflow
			}
			d[descSizes+i] = byte(size)
		}
		switch kind {
		case kindText:
			text = true
		case kindToolCall:
			call = true
		case kindToolResult:
			result = true
		case kindReasoning:
			reasoning = true
		case kindFile:
			file = true
		}
		total += partBytes
		idPresent, options := cachePartMetadata(part)
		if idPresent {
			d[descFlags] |= descFlagCallID
		}
		optionHash := cacheOptionHash(options, 'p', uint32(i))
		if i < 8 {
			d[descPartOpts+i] = byte(optionHash[0])
		} else if len(options) > 0 {
			writeOptionHash(extraOptionHash, uint32(i), options)
			d[descFlags] |= descFlagOptionOverflow
		}
		cacheHashPart(part, textHash, inputHash, otherHash, &inputBytes)
	}
	if total > 0xffffff {
		total = 0xffffff
		d[descFlags] |= descFlagTotalOverflow
	}
	d[descTotal] = byte(total)
	d[descTotal+1] = byte(total >> 8)
	d[descTotal+2] = byte(total >> 16)
	if inputBytes > 65535 {
		inputBytes = 65535
		d[descFlags] |= descFlagInputOverflow
	}
	binary.LittleEndian.PutUint16(d[descInputBytes:], uint16(inputBytes))
	copy(d[descInputHash:descInputHash+2], inputHash.Sum(nil)[:2])
	copy(d[descTextHash:descTextHash+2], textHash.Sum(nil)[:2])
	d[descOtherHash] = otherHash.Sum(nil)[0]
	d[descTailKinds] = byte(tailKindHash.Sum32())
	d[descExtraOpts] = byte(extraOptionHash.Sum32())
	families := 0
	for _, present := range []bool{text, call, result, reasoning, file} {
		if present {
			families++
		}
	}
	switch {
	case families == 0:
		kind = "other"
	case families > 1:
		kind = "mixed"
	case text:
		kind = "text"
	case call:
		kind = "tool_call"
	case result:
		kind = "tool_result"
	case reasoning:
		kind = "reasoning"
	default:
		kind = "file"
	}
	return d, kind
}

func cacheOptionHash(options fantasy.ProviderOptions, scope byte, index uint32) [4]byte {
	h := fnv.New32a()
	writeOptionHash(h, index, options)
	var out [4]byte
	binary.LittleEndian.PutUint32(out[:], h.Sum32())
	out[0] ^= scope
	return out
}

func writeOptionHash(h hash.Hash32, index uint32, options fantasy.ProviderOptions) {
	var position [4]byte
	binary.LittleEndian.PutUint32(position[:], index)
	_, _ = h.Write(position[:])
	keys := make([]string, 0, len(options))
	for key := range options {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		var size [4]byte
		binary.LittleEndian.PutUint32(size[:], uint32(len(key)))
		_, _ = h.Write(size[:])
		_, _ = h.Write([]byte(key))
	}
	_, _ = h.Write([]byte{0})
}

func cachePartShape(part fantasy.MessagePart) (byte, uint64) {
	switch p := part.(type) {
	case fantasy.TextPart:
		return kindText, uint64(len(p.Text))
	case *fantasy.TextPart:
		if p != nil {
			return kindText, uint64(len(p.Text))
		}
	case fantasy.ToolCallPart:
		return kindToolCall, uint64(len(p.Input))
	case *fantasy.ToolCallPart:
		if p != nil {
			return kindToolCall, uint64(len(p.Input))
		}
	case fantasy.ToolResultPart:
		return kindToolResult, uint64(toolResultLogicalBytes(p.Output))
	case *fantasy.ToolResultPart:
		if p != nil {
			return kindToolResult, uint64(toolResultLogicalBytes(p.Output))
		}
	case fantasy.ReasoningPart:
		return kindReasoning, uint64(len(p.Text))
	case *fantasy.ReasoningPart:
		if p != nil {
			return kindReasoning, uint64(len(p.Text))
		}
	case fantasy.FilePart:
		return kindFile, uint64(len(p.Data))
	case *fantasy.FilePart:
		if p != nil {
			return kindFile, uint64(len(p.Data))
		}
	}
	if raw, err := json.Marshal(part); err == nil {
		return kindOther, uint64(len(raw))
	}
	return kindOther, 0
}

func toolResultLogicalBytes(output fantasy.ToolResultOutputContent) int {
	switch o := output.(type) {
	case fantasy.ToolResultOutputContentText:
		return len(o.Text)
	case *fantasy.ToolResultOutputContentText:
		if o != nil {
			return len(o.Text)
		}
	case fantasy.ToolResultOutputContentError:
		if o.Error != nil {
			return len(o.Error.Error())
		}
	case *fantasy.ToolResultOutputContentError:
		if o != nil && o.Error != nil {
			return len(o.Error.Error())
		}
	case fantasy.ToolResultOutputContentMedia:
		return len(o.Data) + len(o.Text)
	case *fantasy.ToolResultOutputContentMedia:
		if o != nil {
			return len(o.Data) + len(o.Text)
		}
	}
	return 0
}

func cachePartMetadata(part fantasy.MessagePart) (bool, fantasy.ProviderOptions) {
	switch p := part.(type) {
	case fantasy.TextPart:
		return false, p.ProviderOptions
	case *fantasy.TextPart:
		if p != nil {
			return false, p.ProviderOptions
		}
	case fantasy.ToolCallPart:
		return p.ToolCallID != "", p.ProviderOptions
	case *fantasy.ToolCallPart:
		if p != nil {
			return p.ToolCallID != "", p.ProviderOptions
		}
	case fantasy.ToolResultPart:
		return false, p.ProviderOptions
	case *fantasy.ToolResultPart:
		if p != nil {
			return false, p.ProviderOptions
		}
	case fantasy.ReasoningPart:
		return false, p.ProviderOptions
	case *fantasy.ReasoningPart:
		if p != nil {
			return false, p.ProviderOptions
		}
	case fantasy.FilePart:
		return false, p.ProviderOptions
	case *fantasy.FilePart:
		if p != nil {
			return false, p.ProviderOptions
		}
	}
	return false, nil
}

func cacheHashPart(part fantasy.MessagePart, textHash, inputHash, otherHash hash.Hash, inputBytes *uint64) {
	switch p := part.(type) {
	case fantasy.TextPart:
		writeHashText(textHash, p.Text)
	case *fantasy.TextPart:
		if p != nil {
			writeHashText(textHash, p.Text)
		}
	case fantasy.ToolCallPart:
		*inputBytes += uint64(len(p.Input))
		writeHashText(inputHash, p.Input)
		writeHashText(otherHash, p.ToolName)
	case *fantasy.ToolCallPart:
		if p != nil {
			*inputBytes += uint64(len(p.Input))
			writeHashText(inputHash, p.Input)
			writeHashText(otherHash, p.ToolName)
		}
	case fantasy.ReasoningPart:
		writeHashText(otherHash, p.Text)
	case *fantasy.ReasoningPart:
		if p != nil {
			writeHashText(otherHash, p.Text)
		}
	case fantasy.FilePart:
		writeHashBytes(otherHash, p.Data)
	case *fantasy.FilePart:
		if p != nil {
			writeHashBytes(otherHash, p.Data)
		}
	case fantasy.ToolResultPart:
		hashToolResult(otherHash, p.Output)
	case *fantasy.ToolResultPart:
		if p != nil {
			hashToolResult(otherHash, p.Output)
		}
	default:
		if raw, err := json.Marshal(part); err == nil {
			writeHashBytes(otherHash, raw)
		}
	}
}

func hashToolResult(h hash.Hash, output fantasy.ToolResultOutputContent) {
	switch o := output.(type) {
	case fantasy.ToolResultOutputContentText:
		writeHashText(h, o.Text)
	case *fantasy.ToolResultOutputContentText:
		if o != nil {
			writeHashText(h, o.Text)
		}
	case fantasy.ToolResultOutputContentError:
		if o.Error != nil {
			writeHashText(h, o.Error.Error())
		}
	case *fantasy.ToolResultOutputContentError:
		if o != nil && o.Error != nil {
			writeHashText(h, o.Error.Error())
		}
	case fantasy.ToolResultOutputContentMedia:
		writeHashText(h, o.Text)
		writeHashText(h, o.Data)
	case *fantasy.ToolResultOutputContentMedia:
		if o != nil {
			writeHashText(h, o.Text)
			writeHashText(h, o.Data)
		}
	}
}

func writeHashText(h hash.Hash, value string) {
	writeHashBytes(h, []byte(value))
}

func writeHashBytes(h hash.Hash, value []byte) {
	var length [8]byte
	binary.LittleEndian.PutUint64(length[:], uint64(len(value)))
	_, _ = h.Write(length[:])
	_, _ = h.Write(value)
}

func cacheMessageKind(m fantasy.Message) string {
	_, kind := cacheDescribeMessage(m)
	return kind
}

// Closed first_diff_field vocabulary, in precedence order.
const (
	FirstDiffPartKinds          = "part_kinds"
	FirstDiffProviderOptionKeys = "provider_option_keys"
	FirstDiffCallIDPresent      = "call_id_present"
	FirstDiffToolInputJSON      = "tool_input_json"
	FirstDiffPartBytes          = "part_bytes"
	FirstDiffTextContent        = "text_content"
	FirstDiffOtherContent       = "other_content"

	// FirstDiffSameShapeOtherBytes covers descriptors whose full 32 bytes are
	// identical while the message digest differed (the full digest is not
	// stored in the descriptor). The descriptor retains only truncated
	// hashes — 16-bit message-option, text, and tool-input hashes; 8-bit
	// other-content, per-part option, overflow-option, and tail-kind
	// digests — so equality can also arise from a collision in those
	// retained hashes rather than only from values the descriptor
	// deliberately does not inspect (changed provider-option values or changed
	// nonempty call-ID values). Reporting part_bytes would falsely claim a
	// byte-size mechanism. The shapes are derived only from the descriptor and
	// may be equal.
	FirstDiffSameShapeOtherBytes = "same_shape_other_bytes"
)

func cacheDescriptorKindName(kind byte) string {
	switch kind {
	case kindText:
		return "text"
	case kindToolCall:
		return "tool_call"
	case kindToolResult:
		return "tool_result"
	case kindReasoning:
		return "reasoning"
	case kindFile:
		return "file"
	default:
		return "other"
	}
}

func cacheDescriptorKinds(d CacheMessageDescriptor) string {
	count := int(d[descCount])
	countShape := fmt.Sprint(count)
	if d[descFlags]&descFlagCountOverflow != 0 {
		countShape = ">255"
	}
	parts := make([]string, min(count, 8))
	for i := range parts {
		packed := d[descKinds+i/2]
		kind := packed & 0x0f
		if i%2 != 0 {
			kind = packed >> 4
		}
		parts[i] = cacheDescriptorKindName(kind)
	}
	if d[descFlags]&descFlagKindOverflow != 0 {
		parts = append(parts, "more")
	}
	return fmt.Sprintf("parts=%s,kinds=%s", countShape, strings.Join(parts, ","))
}

func cacheMessageDescriptorShape(field string, d CacheMessageDescriptor) string {
	switch field {
	case FirstDiffPartKinds, FirstDiffSameShapeOtherBytes:
		return cacheDescriptorKinds(d)
	case FirstDiffProviderOptionKeys:
		// Show every descriptor option digest so a key-set difference at any
		// part index is visible in the shape, not concealed by truncation.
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
	case FirstDiffCallIDPresent:
		if d[descFlags]&descFlagCallID != 0 {
			return "present"
		}
		return "absent"
	case FirstDiffToolInputJSON:
		length := fmt.Sprint(binary.LittleEndian.Uint16(d[descInputBytes:]))
		if d[descFlags]&descFlagInputOverflow != 0 {
			length = ">65535"
		}
		return fmt.Sprintf("bytes=%s,hash=%04x", length, binary.LittleEndian.Uint16(d[descInputHash:]))
	case FirstDiffTextContent:
		return fmt.Sprintf("hash=%04x", binary.LittleEndian.Uint16(d[descTextHash:]))
	case FirstDiffOtherContent:
		return fmt.Sprintf("hash=%02x", d[descOtherHash])
	default:
		total := uint32(d[descTotal]) | uint32(d[descTotal+1])<<8 | uint32(d[descTotal+2])<<16
		totalShape := fmt.Sprint(total)
		if d[descFlags]&descFlagTotalOverflow != 0 {
			totalShape = ">16777215"
		}
		parts := make([]string, min(int(d[descCount]), 4))
		for i := range parts {
			parts[i] = fmt.Sprint(d[descSizes+i])
		}
		shape := strings.Join(parts, ",")
		if d[descFlags]&descFlagSizeOverflow != 0 {
			shape += ",overflow"
		}
		return fmt.Sprintf("total=%s,sizes=%s", totalShape, shape)
	}
}

func cacheFirstDescriptorDiff(old, cur CacheMessageDescriptor) (field, oldShape, newShape string) {
	switch {
	case old[descCount] != cur[descCount] || old[descFlags]&descFlagCountOverflow != cur[descFlags]&descFlagCountOverflow || !equalBytes(old[descKinds:descKinds+4], cur[descKinds:descKinds+4]) || old[descFlags]&descFlagKindOverflow != cur[descFlags]&descFlagKindOverflow || old[descTailKinds] != cur[descTailKinds]:
		field = FirstDiffPartKinds
	case !equalBytes(old[descMessageOpts:descMessageOpts+2], cur[descMessageOpts:descMessageOpts+2]) || !equalBytes(old[descPartOpts:descPartOpts+8], cur[descPartOpts:descPartOpts+8]) || old[descExtraOpts] != cur[descExtraOpts] || old[descFlags]&descFlagOptionOverflow != cur[descFlags]&descFlagOptionOverflow:
		field = FirstDiffProviderOptionKeys
	case old[descFlags]&descFlagCallID != cur[descFlags]&descFlagCallID:
		field = FirstDiffCallIDPresent
	case !equalBytes(old[descInputBytes:descInputBytes+2], cur[descInputBytes:descInputBytes+2]) || !equalBytes(old[descInputHash:descInputHash+2], cur[descInputHash:descInputHash+2]) || old[descFlags]&descFlagInputOverflow != cur[descFlags]&descFlagInputOverflow:
		field = FirstDiffToolInputJSON
	case !equalBytes(old[descTotal:descTotal+3], cur[descTotal:descTotal+3]) || !equalBytes(old[descSizes:descSizes+4], cur[descSizes:descSizes+4]) || old[descFlags]&descFlagTotalOverflow != cur[descFlags]&descFlagTotalOverflow || old[descFlags]&descFlagSizeOverflow != cur[descFlags]&descFlagSizeOverflow:
		field = FirstDiffPartBytes
	case !equalBytes(old[descTextHash:descTextHash+2], cur[descTextHash:descTextHash+2]):
		field = FirstDiffTextContent
	case old[descOtherHash] != cur[descOtherHash]:
		field = FirstDiffOtherContent
	default:
		// The preceding cases cover all 32 descriptor bytes, so this branch is
		// reached only when the descriptors are identical (the full message
		// digest is not stored in the descriptor); the difference can come
		// either from un-inspected values (option values, call-ID values) or
		// from collisions in the retained truncated hashes (16-bit
		// message-option/text/input hashes; 8-bit other, per-part option,
		// tail-kind, overflow-option digests).
		field = FirstDiffSameShapeOtherBytes
	}
	return field, cacheMessageDescriptorShape(field, old), cacheMessageDescriptorShape(field, cur)
}

func equalBytes(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
