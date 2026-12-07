package providers

// Task #267 (lane helps, fix round 1): `providers enable` only clears
// providers.<id>.disable (providers_write.go RunE); it never fetches models.
// The Short must say it does NOT refresh the model list, and must point at
// `fetch-models` (the read-only live query) rather than implying a refresh
// happens. The Long additionally distinguishes fetch-models (read-only) from
// `update <id>` (fetches and stores). Revert-check: restoring the old Short
// "Enable a provider and refresh its model list" or the old Long's
// "to refresh its model list afterwards" phrasing turns assertions red.

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestProvidersEnableShort_DoesNotClaimModelRefresh(t *testing.T) {
	require.Contains(t, providersEnableCmd.Short, "does not refresh")
	require.Contains(t, providersEnableCmd.Short, "fetch-models")
	require.NotContains(t, providersEnableCmd.Short, "Enable a provider and refresh")
}

func TestProvidersEnableLong_DistinguishesFetchModelsFromUpdate(t *testing.T) {
	require.Contains(t, providersEnableCmd.Long, "does not touch the")
	// fetch-models is the read-only live query.
	require.Contains(t, providersEnableCmd.Long, `fetch-models <id>" queries the`)
	require.Contains(t, providersEnableCmd.Long, "read-only")
	// update <id> is the fetch-and-store path.
	require.Contains(t, providersEnableCmd.Long, `update <id>"`)
	require.Contains(t, providersEnableCmd.Long, "stores it on the provider entry")
}
