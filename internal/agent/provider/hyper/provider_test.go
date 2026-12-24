package hyper

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"charm.land/fantasy"
	"github.com/stretchr/testify/require"
)

func streamParts(t *testing.T, sent ...fantasy.StreamPart) []fantasy.StreamPart {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, part := range sent {
			data, err := json.Marshal(part)
			if err != nil {
				t.Errorf("marshal part: %v", err)
				return
			}
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", part.Type, data)
		}
	}))
	t.Cleanup(server.Close)
	provider, err := New(WithBaseURL(server.URL), WithHTTPClient(server.Client()))
	require.NoError(t, err)
	model, err := provider.LanguageModel(t.Context(), "model")
	require.NoError(t, err)
	stream, err := model.Stream(t.Context(), fantasy.Call{})
	require.NoError(t, err)
	var got []fantasy.StreamPart
	for part := range stream {
		got = append(got, part)
	}
	return got
}

// Revert-check: provider.go Stream: yield a bare Finish when none arrived.
func TestStreamWithoutEndEventFails(t *testing.T) {
	delta := fantasy.StreamPart{Type: fantasy.StreamPartTypeTextDelta, ID: "0", Delta: "half"}
	got := streamParts(t, delta)
	require.Len(t, got, 2)
	require.Equal(t, "half", got[0].Delta)
	require.Equal(t, fantasy.StreamPartTypeError, got[1].Type)
	require.Error(t, got[1].Error)

	got = streamParts(t, delta, fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonStop})
	require.Len(t, got, 2)
	require.Equal(t, fantasy.StreamPartTypeFinish, got[1].Type)
}
