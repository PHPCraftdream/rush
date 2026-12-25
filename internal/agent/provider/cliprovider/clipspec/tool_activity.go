package clipspec

import (
	"context"
	"encoding/json"
	"strconv"
	"sync"
)

// ToolActivity is the turn watchdog's view of a CLI stream. Nil funcs are skipped.
type ToolActivity struct {
	Alive    func() // the CLI emitted an event
	Started  func(id, name string)
	Finished func()
}

type toolActivityKey struct{}

type toolTrackerKey struct{}

// WithToolActivity is set by the agent before calling Stream.
func WithToolActivity(ctx context.Context, a ToolActivity) context.Context {
	return context.WithValue(ctx, toolActivityKey{}, a)
}

// ToolTracker pairs the tool starts and ends of one CLI stream, so that a
// stream that ends early cannot leave the watchdog paused. Nil-safe.
type ToolTracker struct {
	mu     sync.Mutex
	to     ToolActivity
	open   map[string]bool
	calls  int
	closed bool
}

// TrackTools creates the stream's tracker (nil without a ToolActivity) and
// returns a ctx that hands it to the MCP server.
func TrackTools(ctx context.Context) (context.Context, *ToolTracker) {
	a, ok := ctx.Value(toolActivityKey{}).(ToolActivity)
	if !ok {
		return ctx, nil
	}
	t := &ToolTracker{to: a, open: map[string]bool{}}
	return context.WithValue(ctx, toolTrackerKey{}, t), t
}

// ToolTrackerFrom returns the tracker TrackTools put into ctx.
func ToolTrackerFrom(ctx context.Context) *ToolTracker {
	t, _ := ctx.Value(toolTrackerKey{}).(*ToolTracker)
	return t
}

// Call brackets one MCP tool call; the returned func ends it.
func (t *ToolTracker) Call(name string) func() {
	if t == nil {
		return func() {}
	}
	t.mu.Lock()
	t.calls++
	key := "mcp:" + strconv.Itoa(t.calls)
	t.mu.Unlock()
	t.start(key, name)
	return func() { t.end(key) }
}

func (t *ToolTracker) start(key, name string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed || t.open[key] {
		return
	}
	t.open[key] = true
	if t.to.Started != nil {
		t.to.Started(key, name)
	}
}

func (t *ToolTracker) end(key string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.endLocked(key)
}

func (t *ToolTracker) endLocked(key string) {
	if !t.open[key] {
		return
	}
	delete(t.open, key)
	if t.to.Finished != nil {
		t.to.Finished()
	}
}

// endCLI ends the calls seen in CLI events; MCP calls end on their own.
func (t *ToolTracker) endCLI() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for key := range t.open {
		if key[0] == 'c' {
			t.endLocked(key)
		}
	}
}

// Busy reports a tool call still running.
func (t *ToolTracker) Busy() bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.open) > 0
}

// Close releases everything still open.
func (t *ToolTracker) Close() {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for key := range t.open {
		t.endLocked(key)
	}
	t.closed = true
}

// Line reports one CLI output line: any JSON event is a sign of life, and
// codex, claude/qwen and gemini tool events bracket the CLI's own tools.
func (t *ToolTracker) Line(line []byte) {
	if t == nil || !json.Valid(line) {
		return
	}
	if t.to.Alive != nil {
		t.to.Alive()
	}
	var ev struct {
		Type     string `json:"type"`
		ToolID   string `json:"tool_id"`
		ToolName string `json:"tool_name"`
		Item     struct {
			ID   string `json:"id"`
			Type string `json:"type"`
		} `json:"item"`
		Message json.RawMessage `json:"message"`
	}
	// A type mismatch in one field leaves the others decoded.
	_ = json.Unmarshal(line, &ev)
	switch ev.Type {
	case "item.started", "item.completed":
		switch ev.Item.Type {
		// Not todo_list: it stays open for the whole turn.
		case "command_execution", "mcp_tool_call", "web_search", "collab_tool_call":
			if ev.Type == "item.started" {
				t.start("cli:"+ev.Item.ID, ev.Item.Type)
			} else {
				t.end("cli:" + ev.Item.ID)
			}
		}
	case "tool_use":
		if ev.ToolID != "" {
			t.start("cli:"+ev.ToolID, ev.ToolName)
		}
	case "tool_result":
		t.end("cli:" + ev.ToolID)
	case "assistant", "user":
		var msg struct {
			Content []struct {
				Type      string `json:"type"`
				ID        string `json:"id"`
				Name      string `json:"name"`
				ToolUseID string `json:"tool_use_id"`
			} `json:"content"`
		}
		if json.Unmarshal(ev.Message, &msg) != nil {
			return
		}
		for _, c := range msg.Content {
			switch c.Type {
			case "tool_use":
				t.start("cli:"+c.ID, c.Name)
			case "tool_result":
				t.end("cli:" + c.ToolUseID)
			}
		}
	case "result", "turn.completed", "turn.failed":
		t.endCLI()
	}
}
