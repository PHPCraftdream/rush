package cfgmodel

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"charm.land/catwalk/pkg/catwalk"
	"github.com/PHPCraftdream/rush/internal/config/model/envresolve"
	"github.com/stretchr/testify/require"
)

func TestTestConnectionGoogleKeyStaysOutOfURL(t *testing.T) {
	var query, header string
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		query, header = r.URL.RawQuery, r.Header.Get("x-goog-api-key")
	}))
	t.Cleanup(server.Close)
	p := ProviderConfig{ID: "my-google", Type: catwalk.TypeGoogle, BaseURL: server.URL, APIKey: "google-key"}

	require.NoError(t, p.TestConnection(envresolve.IdentityResolver()))

	// Fails if the key goes back into testURL.
	require.Empty(t, query)
	require.Equal(t, "google-key", header)

	// A network error carries the URL.
	server.Close()
	err := p.TestConnection(envresolve.IdentityResolver())
	require.Error(t, err)
	require.NotContains(t, err.Error(), "google-key")
}

// Breaking change: removing Copy validation would allow an absolute, escaping, or reserved source into creation wiring.
func TestWorktreeCopyPatternValidation(t *testing.T) {
	for _, pattern := range []string{"../secret", "/tmp/secret", `C:/private`, `\\server\share`, "", "config/../secret", ".rush/config", "bad/["} {
		err := (&WorktreeOptions{Copy: []string{pattern}}).Validate()
		require.Error(t, err, pattern)
		require.Contains(t, err.Error(), "options.worktree.copy[0]")
	}
	require.NoError(t, ValidateWorktreeCopyPattern("nested/**/settings.json"))
	require.NoError(t, (&WorktreeOptions{Copy: []string{"config/*.local", "nested/**/settings.json"}}).Validate())
}

// Fails if an unset layout means anything but per_tree, or an explicit one is
// overridden.
func TestStoreEffectiveLayout(t *testing.T) {
	require.Equal(t, "per_tree", StoreOptions{}.EffectiveLayout())
	require.Equal(t, "single", StoreOptions{Layout: "single"}.EffectiveLayout())
	require.Equal(t, "per_tree", StoreOptions{Layout: "per_tree"}.EffectiveLayout())
}
