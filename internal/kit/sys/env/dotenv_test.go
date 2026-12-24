package env

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLoadDotenv(t *testing.T) {
	// Each fails if its case or prefix leaves dotenvRefused.
	refused := []string{
		"APPDATA", "CRUSH_GLOBAL_DATA", "HOME", "HOMEDRIVE", "HOMEPATH",
		"HTTPS_PROXY", "LOCALAPPDATA", "NODE_EXTRA_CA_CERTS",
		"NODE_TLS_REJECT_UNAUTHORIZED", "RUSH_GLOBAL_DATA", "RUSH_GLOBAL_DIR",
		"SSL_CERT_FILE", "USERPROFILE", "Xdg_Data_Home", "http_proxy",
		"rush_global_config",
	}
	const ordinary, present = "DOTENV_TEST_API_KEY", "DOTENV_TEST_PRESENT"
	content := ordinary + "=from-file\n" + present + "=from-file\n"
	before := map[string]string{}
	t.Setenv(dotenvNamesVar, "")
	for _, name := range refused {
		content += name + "=from-file\n"
		t.Setenv(name, "")
		require.NoError(t, os.Unsetenv(name))
	}
	// Set after the unsets: Windows folds the case of names.
	t.Setenv("HOME", "real-home")
	before["HOME"] = "real-home"
	t.Setenv(ordinary, "")
	require.NoError(t, os.Unsetenv(ordinary))
	t.Setenv(present, "real")
	path := filepath.Join(t.TempDir(), ".env")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

	require.Equal(t, refused, LoadDotenv(path))

	for _, name := range refused {
		require.Equal(t, before[name], os.Getenv(name), name)
	}
	// Fails if LoadDotenv stops setting ordinary keys.
	require.Equal(t, "from-file", os.Getenv(ordinary))
	// Fails if LoadDotenv overwrites a variable of the real environment.
	require.Equal(t, "real", os.Getenv(present))
	require.Empty(t, LoadDotenv(filepath.Join(t.TempDir(), "absent")))

	// Fails if WithoutDotenv stops matching name and value, or LoadDotenv
	// records a variable it did not set.
	kept, withheld := WithoutDotenv([]string{
		ordinary + "=from-file", present + "=real", ordinary + "=changed", "OTHER=x",
	})
	require.Equal(t, []string{present + "=real", ordinary + "=changed", "OTHER=x"}, kept)
	require.Equal(t, []string{ordinary}, withheld)
	// Fails if LoadDotenv stops publishing the names it set.
	require.Equal(t, ordinary, os.Getenv(dotenvNamesVar))
}

// A child rush has no .env of its own, only the parent's variables and list.
func TestLoadDotenvInheritsNames(t *testing.T) {
	const inherited = "DOTENV_TEST_INHERITED"
	t.Setenv(inherited, "secret")
	t.Setenv(dotenvNamesVar, inherited+",DOTENV_TEST_GONE")
	require.Empty(t, LoadDotenv(filepath.Join(t.TempDir(), "absent")))

	// Fails if LoadDotenv ignores the list, or WithoutDotenv keeps it.
	kept, withheld := WithoutDotenv([]string{
		inherited + "=secret", dotenvNamesVar + "=" + inherited, "OTHER=x",
	})
	require.Equal(t, []string{"OTHER=x"}, kept)
	require.Equal(t, []string{inherited}, withheld)
}
