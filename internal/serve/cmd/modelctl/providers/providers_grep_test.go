// Provider grep filtering tests: matchesGrep behavior (id, name, type,
// case-insensitivity, empty pattern) and the providers-grep level
// TestProvidersGrep_Filters.
package providers

import (
	"strings"
	"testing"

	"charm.land/catwalk/pkg/catwalk"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProvidersGrep_Filters(t *testing.T) {
	t.Parallel()
	providers := map[string]config.ProviderConfig{
		"openai":    {Name: "OpenAI", Type: catwalk.TypeOpenAI},
		"anthropic": {Name: "Anthropic", Type: catwalk.TypeAnthropic},
		"zai":       {Name: "Z.AI", Type: catwalk.TypeOpenAICompat},
	}

	matched := 0
	for id, p := range providers {
		if matchesGrep(id, p, "anthropic") {
			matched++
		}
	}
	assert.Equal(t, 1, matched, "only anthropic should match 'anthropic'")

	matched = 0
	for id, p := range providers {
		if matchesGrep(id, p, "z") {
			matched++
		}
	}
	assert.Equal(t, 1, matched, "only zai should match 'z'")
}

func TestMatchesGrep(t *testing.T) {
	tests := []struct {
		id       string
		provider config.ProviderConfig
		pattern  string
		expect   bool
	}{
		{
			id:       "openai",
			provider: config.ProviderConfig{Name: "OpenAI", Type: catwalk.TypeOpenAI},
			pattern:  "openai",
			expect:   true,
		},
		{
			id:       "openai",
			provider: config.ProviderConfig{Name: "OpenAI", Type: catwalk.TypeOpenAI},
			pattern:  "gpt",
			expect:   false,
		},
		{
			id:       "zai",
			provider: config.ProviderConfig{Name: "Z.AI", Type: catwalk.TypeOpenAICompat},
			pattern:  "z.ai",
			expect:   true,
		},
		{
			id:       "anthropic",
			provider: config.ProviderConfig{Name: "Anthropic", Type: catwalk.TypeAnthropic},
			pattern:  "anthropic",
			expect:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.id+"_"+tt.pattern, func(t *testing.T) {
			result := matchesGrep(tt.id, tt.provider, strings.ToLower(tt.pattern))
			require.Equal(t, tt.expect, result)
		})
	}
}

func TestMatchesGrep_EmptyPattern(t *testing.T) {
	p := config.ProviderConfig{Name: "OpenAI", Type: catwalk.TypeOpenAI}
	assert.True(t, matchesGrep("openai", p, ""), "empty pattern should match everything")
}

func TestMatchesGrep_CaseInsensitive(t *testing.T) {
	p := config.ProviderConfig{Name: "OpenAI", Type: catwalk.TypeOpenAI}
	assert.True(t, matchesGrep("openai", p, "openai"))
	assert.True(t, matchesGrep("OPENAI", p, "openai"))
}

func TestMatchesGrep_ByType(t *testing.T) {
	p := config.ProviderConfig{Name: "My Provider", Type: catwalk.TypeAnthropic}
	assert.True(t, matchesGrep("custom-id", p, "anthropic"))
	assert.False(t, matchesGrep("custom-id", p, "gemini"))
}

func TestMatchesGrep_ByName(t *testing.T) {
	p := config.ProviderConfig{Name: "Z.AI", Type: catwalk.TypeOpenAICompat}
	assert.True(t, matchesGrep("zai", p, "z"))
	assert.True(t, matchesGrep("zai", p, "openai"))
}

// Task #267 (lane helps, fix round 1): `providers enable` only clears
// providers.<id>.disable (providers_write.go RunE); it never fetches models.
// The Short must say it does NOT refresh the model list and must point at
// `fetch-models` rather than implying a refresh happens. The Long
// additionally distinguishes fetch-models (does not store its fetched model
// list) from `update <id>` (fetches and stores), without claiming either is
// generally read-only: an expired Codex OAuth token may still cause a durable
// OAuth journal write. Revert-check: restoring the old Short "Enable a
// provider and refresh its model list" or any "read-only" claim turns
// assertions red.

func TestProvidersEnableShort_DoesNotClaimModelRefresh(t *testing.T) {
	require.Contains(t, providersEnableCmd.Short, "does not refresh")
	require.Contains(t, providersEnableCmd.Short, "fetch-models")
	require.NotContains(t, providersEnableCmd.Short, "Enable a provider and refresh")
}

func TestProvidersEnableLong_DistinguishesFetchModelsFromUpdate(t *testing.T) {
	require.Contains(t, providersEnableCmd.Long, "does not touch the")
	// fetch-models does not store its fetched model list; however, an expired
	// Codex OAuth token may cause a durable OAuth journal write.
	require.Contains(t, providersEnableCmd.Long, `fetch-models <id>" queries the`)
	require.Contains(t, providersEnableCmd.Long, "does not store its fetched model")
	flat := strings.Join(strings.Fields(providersEnableCmd.Long), " ")
	require.Contains(t, flat, "list; however, an expired Codex OAuth token may cause a durable OAuth journal write")
	require.NotContains(t, providersEnableCmd.Long, "read-only")
	require.NotContains(t, providersEnableCmd.Short, "read-only")
	// update <id> is the fetch-and-store path.
	require.Contains(t, providersEnableCmd.Long, `update <id>"`)
	require.Contains(t, flat, "stores it on the provider entry")
}

func TestProvidersFetchModelsHelp_DistinguishesModelStorageFromOAuthJournal(t *testing.T) {
	short := strings.Join(strings.Fields(providersFetchModelsCmd.Short), " ")
	long := strings.Join(strings.Fields(providersFetchModelsCmd.Long), " ")

	require.Contains(t, short, "fetched model list isn't stored")
	require.NotContains(t, strings.ToLower(short), "read-only")
	require.NotContains(t, strings.ToLower(long), "read-only")
	require.Contains(t, long, "does NOT store the fetched model list")
	require.NotContains(t, long, "does NOT write anything to rush.json")
	require.Contains(t, long, "An expired Codex OAuth token can cause a durable OAuth journal write")
}

// Task #267 (lane helps, final follow-up): `providers show` and
// `providers grep` previously registered only a Short (no Long). Added the
// smallest useful Long, verified against the implementations:
//   - show prints the merged effective provider view with the API key always
//     masked (makeProviderListItem/cliout.MaskKey), or one JSON object via
//     --json;
//   - grep is a case-insensitive substring filter on id/name/type printing a
//     table like list's but WITHOUT its PEAK column (list header:
//     ID/NAME/TYPE/STATUS/MODELS/API_KEY/BASE_URL/PEAK in providers.go; grep's
//     tabwriter header omits PEAK), and prints a "no providers matched"
//     notice to stderr when nothing matches. The Long must not claim grep
//     prints the same table as list or is equivalent to it.
// Revert-check: emptying either Long turns the assertions red.

func TestProvidersShowLong_DescribesMaskingAndJSON(t *testing.T) {
	require.NotEmpty(t, providersShowCmd.Long)
	long := strings.Join(strings.Fields(providersShowCmd.Long), " ")
	require.Contains(t, long, "masked")
	require.Contains(t, long, "peak-hours")
	require.Contains(t, long, "--json")
}

func TestProvidersGrepLong_DescribesFilterAndListTable(t *testing.T) {
	require.NotEmpty(t, providersGrepCmd.Long)
	long := strings.Join(strings.Fields(providersGrepCmd.Long), " ")
	require.Contains(t, long, "case-insensitive")
	require.Contains(t, long, `rush providers list`)
	require.Contains(t, long, "without that command's PEAK column")
	require.NotContains(t, strings.ToLower(long), "same table")
	require.NotContains(t, strings.ToLower(long), "equivalent to")
	require.NotContains(t, strings.ToLower(long), "identical to")
	require.Contains(t, long, "stderr")
}
