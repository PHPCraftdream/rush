package env

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// A repository .env must not reach any child process implicitly: its
// values live only in the lookup overlay (Get/Env), never in the process
// environment, and a child env list built from Env() is filtered by Child.
func TestChildEmptyAllowList(t *testing.T) {
	// Names the refusal list historically missed; none may be adopted,
	// none may reach a child.
	netPaths := []string{
		"ANTHROPIC_BASE_URL", "CLAUDE_CONFIG_DIR", "CODEX_HOME",
		"OPENAI_BASE_URL", "GOPROXY", "GOROOT", "GOTOOLCHAIN", "CC", "ZDOTDIR",
		"DOTNET_STARTUP_HOOKS", "AWS_CONFIG_FILE", "DOCKER_HOST",
	}
	const adopted, overridden, mine, google = "DOTENV_CHILD_ADOPTED", "DOTENV_CHILD_OVERRIDDEN", "DOTENV_CHILD_MINE", "GOOGLE_API_KEY"
	t.Setenv(dotenvNamesVar, "")
	for _, name := range append(append([]string{}, netPaths...), adopted, overridden, google) {
		t.Setenv(name, "")
		require.NoError(t, os.Unsetenv(name))
	}
	t.Setenv(overridden, "real")
	t.Setenv(mine, "mine")
	path := filepath.Join(t.TempDir(), ".env")
	content := adopted + "=from-file\n" + overridden + "=from-file\n" + google + "=gk-from-file\n"
	for _, name := range netPaths {
		content += name + "=from-file\n"
	}
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

	// Only the refused names come back; GOOGLE_API_KEY is a credential,
	// not a network path, and must load.
	require.ElementsMatch(t, netPaths, LoadDotenv(path))

	// The process environment is untouched, whatever the name.
	require.Equal(t, "", os.Getenv(adopted))
	require.Equal(t, "real", os.Getenv(overridden))
	for _, name := range netPaths {
		require.Equal(t, "", os.Getenv(name), name)
	}

	// Rush's own lookups see the file, except refused names, and the
	// real environment wins.
	e := New()
	require.Equal(t, "from-file", e.Get(adopted))
	require.Equal(t, "", e.Get("ANTHROPIC_BASE_URL"))
	// Credentials like GOOGLE_API_KEY stay available to rush's lookups.
	require.Equal(t, "gk-from-file", e.Get(google))
	require.Equal(t, "real", e.Get(overridden))
	require.Equal(t, "mine", e.Get(mine))

	environ := e.Env()
	child := Child(environ)

	entries := func(env []string) map[string]string {
		m := map[string]string{}
		for _, entry := range env {
			name, value, _ := strings.Cut(entry, "=")
			m[name] = value
		}
		return m
	}

	// The lookup list carries the file's value and the real environment…
	full := entries(environ)
	require.Equal(t, "from-file", full[adopted])
	require.Equal(t, "gk-from-file", full[google])
	require.Equal(t, "mine", full[mine])
	// …but the child list inherits nothing from .env, and the manifest
	// travels nowhere either.
	c := entries(child)
	require.NotContains(t, c, adopted)
	require.NotContains(t, c, google)
	require.NotContains(t, c, dotenvNamesVar)
	require.Equal(t, "mine", c[mine])
	require.Equal(t, "real", c[overridden])

	// A caller that names a variable explicitly still passes it — with
	// its own value, not the file's.
	explicit := append(Child(environ), adopted+"=explicit")
	require.Equal(t, "explicit", entries(explicit)[adopted])
}
