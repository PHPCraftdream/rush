package discover

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestDiscoverProviderCatalogReadsTheContextWindowShapes pins the window
// shapes providers use. opencode reports "limit": {"context": N}; before this
// every such model had a window of 0 (unknown, no proactive trimming).
func TestDiscoverProviderCatalogReadsTheContextWindowShapes(t *testing.T) {
	t.Parallel()
	client, _ := routedClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":[
			{"id":"limit-style","limit":{"context":4194304,"output":4194304}},
			{"id":"top-level","context_window":272000,"limit":{"context":1}},
			{"id":"openrouter-style","context_length":131072},
			{"id":"vllm-style","max_model_len":32768},
			{"id":"no-window","limit":{"output":4096}},
			{"id":"bad-window","limit":{"context":-5},"context_length":"x"}
		]}`))
	})
	models, err := DiscoverProviderCatalog(context.Background(), Config{ID: "p", BaseURL: unreachableBase, APIKey: "k", HTTPClient: client}, &mockResolver{})
	require.NoError(t, err)
	got := map[string]int64{}
	for _, m := range models {
		got[m.ID] = m.ContextWindow
	}
	require.Equal(t, map[string]int64{
		"limit-style":      4194304,
		"top-level":        272000,
		"openrouter-style": 131072,
		"vllm-style":       32768,
		"no-window":        0,
		"bad-window":       0,
	}, got)
}
