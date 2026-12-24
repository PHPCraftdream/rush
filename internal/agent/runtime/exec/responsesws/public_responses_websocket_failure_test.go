package responsesws

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/provider/nettransport"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

func TestPublicResponsesWebSocketServerRejectionKeepsProviderText(t *testing.T) {
	const delta = `{"type":"response.output_text.delta","item_id":"m","output_index":0,"content_index":0,"delta":"partial"}`
	for _, tc := range []struct {
		name     string
		events   []string
		message  string
		overflow bool
	}{
		{
			name:    "quota",
			events:  []string{`{"type":"error","code":"insufficient_quota","message":"You exceeded your current quota","param":null,"sequence_number":1}`},
			message: "insufficient_quota: You exceeded your current quota",
		},
		{
			name:    "rate limit",
			events:  []string{`{"type":"error","status":429,"error":{"type":"requests","code":"rate_limit_exceeded","message":"slow down"}}`},
			message: "rate_limit_exceeded: slow down",
		},
		{
			name:     "context overflow",
			events:   []string{`{"type":"response.failed","response":{"status":"failed","error":{"code":"context_length_exceeded","message":"too long"}}}`},
			message:  "context_length_exceeded: too long",
			overflow: true,
		},
		{
			name:    "after output",
			events:  []string{delta, `{"type":"response.failed","response":{"status":"failed","error":{"code":"server_error","message":"broke midway"}}}`},
			message: "server_error: broke midway",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer conn.Close()
				for {
					if _, _, err := conn.ReadMessage(); err != nil {
						return
					}
					requests.Add(1)
					for _, event := range tc.events {
						if conn.WriteMessage(websocket.TextMessage, []byte(event)) != nil {
							return
						}
					}
				}
			}))
			t.Cleanup(server.Close)
			policy := PublicResponsesPolicy{
				APIKey: "public-test-key", Client: publicResponsesLocalClient(server),
				Network: nettransport.ResolveNetworkConfig(nil, &config.NetworkConfig{Proxy: config.ProxyNone}),
			}
			model := publicResponsesTestModel(t, server, func(context.Context) (PublicResponsesPolicy, error) { return policy, nil })
			ctx, cancel := context.WithTimeout(publicResponsesTestContext(t), 5*time.Second)
			defer cancel()

			_, err := collectPublicResponsesStream(ctx, model, fantasy.Call{Prompt: fantasy.Prompt{fantasy.NewUserMessage("hello")}})

			require.Error(t, err)
			require.Contains(t, err.Error(), tc.message)
			var providerErr *fantasy.ProviderError
			require.ErrorAs(t, err, &providerErr)
			require.Contains(t, providerErr.Message, tc.message)
			require.Equal(t, tc.overflow, providerErr.IsContextTooLarge())
			require.False(t, providerErr.IsRetryable())
			var exchangeErr *nettransport.ResponsesWSError
			require.ErrorAs(t, err, &exchangeErr)
			require.True(t, exchangeErr.NoReplay())
			require.EqualValues(t, 1, requests.Load())
		})
	}
}
