package providers

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"charm.land/catwalk/pkg/catwalk"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/stretchr/testify/assert"
)

func TestPingProviderGeminiKeyStaysOutOfURL(t *testing.T) {
	var query, header string
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		query, header = r.URL.RawQuery, r.Header.Get("x-goog-api-key")
	}))
	t.Cleanup(server.Close)

	res := pingProvider(t.Context(), &config.Config{}, "g", config.ProviderConfig{
		Type: catwalk.Type("gemini"), BaseURL: server.URL, APIKey: "gemini-key",
	})

	assert.True(t, res.OK, res.Error)
	// Fails if the key goes back into the endpoint.
	assert.Equal(t, server.URL+"/models", res.Endpoint)
	assert.Empty(t, query)
	assert.Equal(t, "gemini-key", header)
}

func TestDefaultBaseURLFor(t *testing.T) {
	cases := []struct {
		typ  string
		want string
	}{
		{"anthropic", "https://api.anthropic.com/v1"},
		{"Anthropic", "https://api.anthropic.com/v1"}, // case-insensitive
		{"gemini", "https://generativelanguage.googleapis.com/v1beta"},
		{"openai", "https://api.openai.com/v1"},
		{"openai-compat", "https://api.openai.com/v1"}, // fallback
		{"random-thing", "https://api.openai.com/v1"},
	}
	for _, tc := range cases {
		t.Run(tc.typ, func(t *testing.T) {
			got := defaultBaseURLFor(config.ProviderConfig{Type: catwalk.Type(tc.typ)})
			assert.Equal(t, tc.want, got)
		})
	}
}
