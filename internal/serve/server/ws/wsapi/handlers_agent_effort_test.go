package wsapi

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"testing"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent"
	"github.com/PHPCraftdream/rush/internal/app"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/stretchr/testify/require"
)

type effortCaptureCoordinator struct {
	fakeAlwaysBusyCoordinator
	smart, fast *agent.ModelOverride
}

func (c *effortCaptureCoordinator) RunWithOverrides(_ context.Context, _, _ string, smart, fast *agent.ModelOverride, _ ...message.Attachment) (*fantasy.AgentResult, error) {
	c.smart, c.fast = smart, fast
	return nil, nil
}

func (c *effortCaptureCoordinator) InterruptAndSend(_ context.Context, _, _ string, smart, fast *agent.ModelOverride, _ ...message.Attachment) error {
	c.smart, c.fast = smart, fast
	return nil
}
func (c *effortCaptureCoordinator) IsSessionBusy(string) bool { return false }

// Not parallel: it swaps the default logger.
func TestWebAgentHandlersDoNotLogPrompt(t *testing.T) {
	var logged syncLog
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	// Both models come with the message, so no handler reads a session.
	raw, err := json.Marshal(SendMessagePayload{
		SessionID: "quiet", Content: "prompt-sentinel",
		SmartModel: &ModelOverrideWire{Provider: "smart", Model: "smart-model"},
		FastModel:  &ModelOverrideWire{Provider: "fast", Model: "fast-model"},
	})
	require.NoError(t, err)
	msg := WSMessage{ID: "quiet", Payload: raw}
	a := &app.App{AgentCoordinator: &effortCaptureCoordinator{}}
	handleSendMessage(t.Context(), a, newTestClient(), msg)
	handleInterruptAndSend(t.Context(), a, newTestClient(), msg)
	handleInjectMessage(t.Context(), &app.App{}, newTestClient(), msg)

	// Fails if any of the three log lines gets p.Content back.
	require.NotContains(t, logged.String(), "prompt-sentinel")
	for _, handler := range []string{"HandleSendMessage", "HandleInterruptAndSend", "HandleInjectMessage"} {
		require.Contains(t, logged.String(), handler)
	}
}

type syncLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *syncLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *syncLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func TestWebAgentHandlersPassReasoningEffort(t *testing.T) {
	t.Parallel()
	payload := SendMessagePayload{
		SessionID: "effort", Content: "prompt",
		SmartModel: &ModelOverrideWire{Provider: "smart", Model: "smart-model", ReasoningEffort: "high"},
		FastModel:  &ModelOverrideWire{Provider: "fast", Model: "fast-model", ReasoningEffort: "low"},
	}
	for _, tc := range []struct {
		name string
		run  func(context.Context, *app.App, *Client, WSMessage)
	}{
		{"send", handleSendMessage},
		{"interrupt", func(ctx context.Context, a *app.App, c *Client, m WSMessage) { handleInterruptAndSend(ctx, a, c, m) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			coordinator := &effortCaptureCoordinator{}
			a := &app.App{AgentCoordinator: coordinator}
			raw, err := json.Marshal(payload)
			require.NoError(t, err)
			tc.run(t.Context(), a, newTestClient(), WSMessage{ID: "effort", Payload: raw})
			require.NotNil(t, coordinator.smart)
			require.NotNil(t, coordinator.fast)
			require.Equal(t, "high", coordinator.smart.ReasoningEffort)
			require.Equal(t, "low", coordinator.fast.ReasoningEffort)
			require.Equal(t, "smart-model", coordinator.smart.Model)
			require.Equal(t, "fast-model", coordinator.fast.Model)
		})
	}
}
