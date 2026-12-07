package providers

// Task #267 (lane helps, final follow-up): `providers show` and
// `providers grep` previously registered only a Short (no Long). Added the
// smallest useful Long, verified against the implementations:
//   - show prints the merged effective provider view with the API key always
//     masked (makeProviderListItem/cliout.MaskKey), or one JSON object via
//     --json;
//   - grep is a case-insensitive substring filter on id/name/type printing a
//     table like list's but WITHOUT its PEAK column (grep's tabwriter header
//     has no PEAK field; fix round 1), and prints a "no providers matched"
//     notice to stderr when nothing matches.
// Revert-check: emptying either Long turns the assertions red.

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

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
	require.Contains(t, long, "stderr")
}
