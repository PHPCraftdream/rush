// Provider add validation tests and isCatwalkKnown type recognition.
package providers

import (
	"os"
	"testing"

	"charm.land/catwalk/pkg/catwalk"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProvidersAdd_Refusals(t *testing.T) {
	for _, tc := range []struct {
		name string
		args string
		want string
	}{
		{"duplicate id", "with-peak --name Other --type openai-compat --api-key $OTHER_KEY --enable=false", "already exists"},
		{"unknown type", "new-provider --name New --type nonexistent --enable=false", "unsupported provider type"},
		{"cli type", "new-provider --name New --type cli --enable=false", "CLI providers"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, path, _, err := cmdtest.RunProvidersCmdInIsolatedAppFull(t, providersAddCmd, peakFixtureJSON, tc.args, "")
			require.ErrorContains(t, err, tc.want)
			data, readErr := os.ReadFile(path)
			require.NoError(t, readErr)
			assert.NotContains(t, string(data), "OTHER_KEY")
			assert.NotContains(t, string(data), "new-provider")
		})
	}
}

func TestIsCatwalkKnown(t *testing.T) {
	tests := []struct {
		typ    catwalk.Type
		expect bool
	}{
		{catwalk.TypeOpenAI, true},
		{catwalk.TypeAnthropic, true},
		{"gemini", true},
		{"azure", true},
		{"vertexai", true},
		{"bedrock", true},
		{"xai", true},
		{"zai", true},
		{"groq", true},
		{"openrouter", true},
		{"synthetic", true},
		{"huggingface", true},
		{"copilot", true},
		{"vercel", true},
		{"hyper", true},
		{catwalk.TypeOpenAICompat, false},
		{"cli", false},
		{"unknown", false},
		{"", false},
	}

	for _, tt := range tests {
		t.Run(string(tt.typ), func(t *testing.T) {
			assert.Equal(t, tt.expect, isCatwalkKnown(tt.typ))
		})
	}
}
