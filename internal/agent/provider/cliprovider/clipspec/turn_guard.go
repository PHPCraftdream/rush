// A CLI's whole turn is one agent step, so the caps and the loop rule that act
// between steps are applied here, to the run's output lines.

package clipspec

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strconv"
	"sync"

	"charm.land/fantasy"
)

// RunGuard limits one CLI run.
type RunGuard struct {
	BudgetUSD float64 // > 0: claude's --max-budget-usd
	MaxTokens int64   // > 0: stop once the stream reports more
	// Loop is the agent's repeated-call rule, fed one finished tool call per step.
	Loop func([]fantasy.StepResult) (LoopStop, bool)
	// Notices is the run's diagnostic writer; may be nil.
	Notices io.Writer
}

// costUnenforced holds the models already warned about.
var costUnenforced sync.Map

type runGuardKey struct{}

// WithRunGuard is set by the agent for each turn.
func WithRunGuard(ctx context.Context, g RunGuard) context.Context {
	return context.WithValue(ctx, runGuardKey{}, g)
}

// loopStopKey keys LoopStop in a finish part's ProviderMetadata.
const loopStopKey = "cliprovider.loop"

// LoopStop reports that the stream was stopped for repeating one tool call.
type LoopStop struct {
	ToolName  string `json:"tool_name"`
	Count     int    `json:"count"`
	Threshold int    `json:"threshold"`
}

// Options implements fantasy.ProviderOptionsData.
func (*LoopStop) Options() {}

// MarshalJSON implements json.Marshaler.
func (l *LoopStop) MarshalJSON() ([]byte, error) {
	type wire LoopStop
	return json.Marshal((*wire)(l))
}

// UnmarshalJSON implements json.Unmarshaler.
func (l *LoopStop) UnmarshalJSON(data []byte) error {
	type wire LoopStop
	return json.Unmarshal(data, (*wire)(l))
}

// StreamLoop returns the loop stop a finish part carries.
func StreamLoop(metadata fantasy.ProviderMetadata) (LoopStop, bool) {
	l, ok := metadata[loopStopKey].(*LoopStop)
	if !ok {
		return LoopStop{}, false
	}
	return *l, true
}

// loopHistory is how many finished calls are kept; not less than the rule's window.
const loopHistory = 32

// clipBound caps one retained tool argument or result. The loop rule needs
// only a signature; a single CLI line can be arbitrarily large, so the guard
// keeps the SHA-256 checksum of the whole payload instead of the payload.
const clipBound = 256 << 10

// clip returns s, or a fixed short summary naming the full length and the
// SHA-256 checksum of the whole string. The loop rule hashes the retained
// text, so the digest keeps distinct oversized calls distinct: they must not
// turn into false repeats. The summary is itself under the bound, so clipping
// is idempotent — the `start` prefix is not clipped again in `add`.
func clip(s string) string {
	if len(s) <= clipBound {
		return s
	}
	sum := sha256.Sum256([]byte(s))
	return fmt.Sprintf("[clipped: %d bytes; sha256 %s]", len(s), hex.EncodeToString(sum[:]))
}

// TurnGuard applies a RunGuard to one run. Nil-safe; used by one goroutine.
type TurnGuard struct {
	guard       RunGuard
	claude      bool
	model       string
	budgetFails bool

	calls   map[string]fantasy.ToolCallContent
	steps   []fantasy.StepResult
	done    fantasy.Usage // finished requests
	current fantasy.Usage // the request being streamed
	loop    *LoopStop
	stopped bool
}

// NewTurnGuard returns nil without a RunGuard and for title generation.
func NewTurnGuard(ctx context.Context, spec CLISpec) *TurnGuard {
	g, ok := ctx.Value(runGuardKey{}).(RunGuard)
	if !ok || ctx.Value(TitleGenerationContextKey) == true {
		return nil
	}
	return &TurnGuard{
		guard: g, claude: spec.Binary == "claude", model: spec.ModelID,
		budgetFails: ctx.Value(budgetStopFailsKey{}) == true,
		calls:       map[string]fantasy.ToolCallContent{},
	}
}

// Args adds claude's own spend cap; the other CLIs have none, and report no
// cost either, so their cap is only warned about.
func (t *TurnGuard) Args(args []string) []string {
	if t == nil || t.guard.BudgetUSD <= 0 {
		return args
	}
	if !t.claude {
		t.warnCostUnenforced()
		return args
	}
	return append(args, "--max-budget-usd", strconv.FormatFloat(t.guard.BudgetUSD, 'f', 4, 64))
}

// warnCostUnenforced says it once per model per process.
func (t *TurnGuard) warnCostUnenforced() {
	if _, seen := costUnenforced.LoadOrStore(t.model, struct{}{}); seen {
		return
	}
	slog.Warn("--max-cost is not enforced for this model: the CLI reports no cost and there is no price for it", "model", t.model)
	if t.guard.Notices != nil {
		fmt.Fprintf(t.guard.Notices, "warning: --max-cost is not enforced for %s: the CLI reports no cost and rush has no price for it\n", t.model)
	}
}

// Stopped reports that Line asked for the run to be stopped.
func (t *TurnGuard) Stopped() bool { return t != nil && t.stopped }

// Usage is the finish part's usage: reported is the CLI's own total, which a
// stopped run has not printed yet.
func (t *TurnGuard) Usage(reported fantasy.Usage) fantasy.Usage {
	if !t.Stopped() || reported.TotalTokens >= t.tokens() {
		return reported
	}
	u := addUsage(t.done, t.current)
	u.TotalTokens = t.tokens()
	return u
}

// Metadata adds the loop stop to the finish part's metadata.
func (t *TurnGuard) Metadata(metadata fantasy.ProviderMetadata) fantasy.ProviderMetadata {
	if t == nil || t.loop == nil {
		return metadata
	}
	if metadata == nil {
		metadata = fantasy.ProviderMetadata{}
	}
	metadata[loopStopKey] = t.loop
	return metadata
}

func addUsage(a, b fantasy.Usage) fantasy.Usage {
	a.InputTokens += b.InputTokens
	a.OutputTokens += b.OutputTokens
	a.CacheCreationTokens += b.CacheCreationTokens
	a.CacheReadTokens += b.CacheReadTokens
	return a
}

func (t *TurnGuard) tokens() int64 {
	u := addUsage(t.done, t.current)
	return u.InputTokens + u.OutputTokens + u.CacheCreationTokens + u.CacheReadTokens
}

type guardLine struct {
	Type string `json:"type"`
	// claude/qwen
	Event struct {
		Type    string       `json:"type"`
		Usage   requestUsage `json:"usage"`
		Message struct {
			Usage requestUsage `json:"usage"`
		} `json:"message"`
	} `json:"event"`
	Message json.RawMessage `json:"message"`
	// gemini
	ToolID     string          `json:"tool_id"`
	ToolName   string          `json:"tool_name"`
	Parameters json.RawMessage `json:"parameters"`
	Status     string          `json:"status"`
	Output     json.RawMessage `json:"output"`
	Error      json.RawMessage `json:"error"`
	// codex
	Item struct {
		Type             string          `json:"type"`
		Command          string          `json:"command"`
		AggregatedOutput string          `json:"aggregated_output"`
		Server           string          `json:"server"`
		Tool             string          `json:"tool"`
		Arguments        json.RawMessage `json:"arguments"`
		Result           json.RawMessage `json:"result"`
		Error            json.RawMessage `json:"error"`
	} `json:"item"`
}

// Line reads one output line and reports, once, that the run must be stopped.
func (t *TurnGuard) Line(line []byte) bool {
	if t == nil || t.stopped {
		return false
	}
	var ev guardLine
	// A type mismatch in one field leaves the others decoded.
	_ = json.Unmarshal(line, &ev)
	switch ev.Type {
	case "stream_event":
		t.observeUsage(ev)
		t.stopped = t.guard.MaxTokens > 0 && t.tokens() > t.guard.MaxTokens
	case "assistant", "user":
		t.observeBlocks(ev.Message)
	case "tool_use":
		t.start(ev.ToolID, ev.ToolName, string(ev.Parameters))
	case "tool_result":
		t.finish(ev.ToolID, ev.Status+string(ev.Output)+string(ev.Error))
	case "item.completed":
		item := ev.Item
		switch item.Type {
		case "command_execution":
			t.add(fantasy.ToolCallContent{ToolName: item.Type, Input: item.Command}, item.AggregatedOutput)
		case "mcp_tool_call":
			t.add(fantasy.ToolCallContent{ToolName: item.Server + "__" + item.Tool, Input: string(item.Arguments)},
				string(item.Result)+string(item.Error))
		}
	}
	return t.stopped
}

func (t *TurnGuard) observeUsage(ev guardLine) {
	switch ev.Event.Type {
	case "message_start":
		u := ev.Event.Message.Usage
		t.done = addUsage(t.done, t.current)
		t.current = fantasy.Usage{
			InputTokens: u.InputTokens, OutputTokens: u.OutputTokens,
			CacheCreationTokens: u.CacheCreationInputTokens, CacheReadTokens: u.CacheReadInputTokens,
		}
	case "message_delta": // the request's output so far
		if ev.Event.Usage.OutputTokens > 0 {
			t.current.OutputTokens = ev.Event.Usage.OutputTokens
		}
	}
}

// observeBlocks reads claude's and qwen's tool_use and tool_result blocks.
func (t *TurnGuard) observeBlocks(message json.RawMessage) {
	var msg struct {
		Content []struct {
			Type      string          `json:"type"`
			ID        string          `json:"id"`
			Name      string          `json:"name"`
			Input     json.RawMessage `json:"input"`
			ToolUseID string          `json:"tool_use_id"`
			Content   json.RawMessage `json:"content"`
		} `json:"content"`
	}
	if json.Unmarshal(message, &msg) != nil {
		return
	}
	for _, c := range msg.Content {
		switch c.Type {
		case "tool_use":
			t.start(c.ID, c.Name, string(c.Input))
		case "tool_result":
			t.finish(c.ToolUseID, string(c.Content))
		}
	}
}

func (t *TurnGuard) start(id, name, input string) {
	t.calls[id] = fantasy.ToolCallContent{ToolCallID: id, ToolName: name, Input: clip(input)}
}

func (t *TurnGuard) finish(id, output string) {
	call, ok := t.calls[id]
	if !ok {
		return
	}
	delete(t.calls, id)
	t.add(call, output)
}

func (t *TurnGuard) add(call fantasy.ToolCallContent, output string) {
	call.Input = clip(call.Input)
	output = clip(output)
	if t.guard.Loop == nil {
		return
	}
	t.steps = append(t.steps, fantasy.StepResult{Response: fantasy.Response{Content: fantasy.ResponseContent{
		call,
		fantasy.ToolResultContent{
			ToolCallID: call.ToolCallID, ToolName: call.ToolName,
			Result: fantasy.ToolResultOutputContentText{Text: output},
		},
	}}})
	if len(t.steps) > loopHistory {
		t.steps = slices.Delete(t.steps, 0, len(t.steps)-loopHistory)
	}
	if stop, found := t.guard.Loop(t.steps); found {
		t.loop, t.stopped = &stop, true
	}
}
