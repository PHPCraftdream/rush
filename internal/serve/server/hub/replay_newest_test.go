package hub

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/PHPCraftdream/rush/internal/serve/server/wire"
)

// replayTo registers a late client with a queue of size n and returns what the
// replay put into it.
func replayTo(t *testing.T, h *Hub, n int) []wire.WSMessage {
	t.Helper()
	c := newClient(nil, nil)
	c.ResizeSendChan(n)
	h.register <- c
	var raws [][]byte
	select {
	case raw := <-c.send:
		raws = append(raws, raw)
	case <-time.After(5 * time.Second):
		t.Fatal("nothing was replayed")
	}
	// Run is one goroutine: the barrier is served after the replay finished.
	<-h.WaitDelivery()
	for len(c.send) > 0 {
		raws = append(raws, <-c.send)
	}
	msgs := make([]wire.WSMessage, len(raws))
	for i, raw := range raws {
		require.NoError(t, json.Unmarshal(raw, &msgs[i]))
	}
	return msgs
}

func TestHub_ReplayKeepsNewestEvents(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := NewHub()
	go h.Run(ctx)

	for i := range 100 {
		h.Broadcast("noise", i)
	}
	waitHubDrained(t, h)

	msgs := replayTo(t, h, 16)
	require.Len(t, msgs, 14)
	for i, m := range msgs {
		var got int
		require.NoError(t, json.Unmarshal(m.Payload, &got))
		require.Equal(t, 86+i, got)
	}
}

func TestHub_ReplayOmitsAgentBusy(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := NewHub()
	go h.Run(ctx)

	h.Broadcast(wire.EventAgentBusy, wire.AgentBusyPayload{SessionID: "s", Busy: false})
	h.Broadcast("noise", 1)
	waitHubDrained(t, h)

	msgs := replayTo(t, h, 16)
	require.Len(t, msgs, 1)
	require.Equal(t, "noise", msgs[0].Type)
}
