package promptcache

import (
	"context"
	"slices"
	"time"

	"charm.land/fantasy"
)

// SessionPrefix is what a session's last turn request began with. Compaction
// sends it again, so the provider reads the history from its cache.
type SessionPrefix struct {
	Provider, Model string
	// System is the leading system messages exactly as sent.
	System  []fantasy.Message
	Tools   []fantasy.AgentTool
	Options fantasy.ProviderOptions
	Marker  fantasy.ProviderOptions
	At      time.Time

	items       int
	first, last historyItem
}

// CapturePrefix copies the prefix of a prepared turn request. The tools keep
// only their definitions and cannot execute anything.
func CapturePrefix(provider, model string, sent []fantasy.Message, tools []fantasy.AgentTool, opts, marker fantasy.ProviderOptions) SessionPrefix {
	head := 0
	for head < len(sent) && sent[head].Role == fantasy.MessageRoleSystem {
		head++
	}
	defs := make([]fantasy.AgentTool, len(tools))
	for i, tool := range tools {
		defs[i] = definitionTool{info: tool.Info(), opts: tool.ProviderOptions()}
	}
	p := SessionPrefix{
		Provider: provider, Model: model,
		System:  slices.Clone(sent[:head]),
		Tools:   defs,
		Options: opts, Marker: marker,
		At: time.Now(),
	}
	items := historyItems(sent[head:])
	if p.items = len(items); p.items > 0 {
		p.first, p.last = items[0], items[p.items-1]
	}
	return p
}

// Continues reports whether history still starts with what the turn sent. A
// window-trimmed or rewritten history does not, so it would miss the cache.
func (p SessionPrefix) Continues(history []fantasy.Message) bool {
	items := historyItems(history)
	return p.items > 0 && len(items) >= p.items && items[0] == p.first && items[p.items-1] == p.last
}

// historyItem is one message part; value shares the part's string.
type historyItem struct {
	kind  byte
	value string
}

// historyItems flattens messages to their parts: the stored history may group
// tool results into messages differently from the live turn.
func historyItems(msgs []fantasy.Message) []historyItem {
	var items []historyItem
	for _, msg := range msgs {
		for _, part := range msg.Content {
			if text, ok := fantasy.AsMessagePart[fantasy.TextPart](part); ok {
				if text.Text != "" {
					items = append(items, historyItem{'t', text.Text})
				}
			} else if call, ok := fantasy.AsMessagePart[fantasy.ToolCallPart](part); ok {
				items = append(items, historyItem{'c', call.ToolCallID})
			} else if result, ok := fantasy.AsMessagePart[fantasy.ToolResultPart](part); ok {
				items = append(items, historyItem{'r', result.ToolCallID})
			}
		}
	}
	return items
}

// Request puts the captured system messages before msgs, whose last element is
// the new instruction, and marks the two history messages before it.
func (p SessionPrefix) Request(msgs []fantasy.Message) []fantasy.Message {
	out := append(slices.Clone(p.System), msgs...)
	for i := len(p.System); i < len(out); i++ {
		out[i].ProviderOptions = nil
		if i >= len(out)-3 && i < len(out)-1 {
			out[i].ProviderOptions = p.Marker
		}
	}
	return out
}

// definitionTool is a tool as the provider sees it, with no implementation.
type definitionTool struct {
	info fantasy.ToolInfo
	opts fantasy.ProviderOptions
}

func (t definitionTool) Info() fantasy.ToolInfo                   { return t.info }
func (t definitionTool) ProviderOptions() fantasy.ProviderOptions { return t.opts }
func (definitionTool) SetProviderOptions(fantasy.ProviderOptions) {}

func (definitionTool) Run(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error) {
	return fantasy.NewTextErrorResponse("tools are disabled while summarizing"), nil
}
