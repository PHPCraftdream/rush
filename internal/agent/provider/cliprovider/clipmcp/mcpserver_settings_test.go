package clipmcp

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

// A settings file rush cannot read as plain JSON stays byte for byte. Each case
// fails if registration goes on past the read error.
func TestRegisterMCP_UnreadableSettingsLeftUntouched(t *testing.T) {
	bodies := map[string]string{
		"comment":            "{\n  // mine\n  \"theme\": \"dark\"\n}\n",
		"trailing comma":     `{"theme":"dark",}`,
		"array":              `["theme"]`,
		"servers not object": `{"theme":"dark","mcpServers":["x"]}`,
	}
	for dir, register := range map[string]func(string, string, string) error{
		".qwen": RegisterQwenMCP, ".gemini": RegisterGeminiMCP,
	} {
		for name, body := range bodies {
			t.Run(dir+"/"+name, func(t *testing.T) {
				home := isolateHomeDir(t)
				path := filepath.Join(home, dir, "settings.json")
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
				require.NoError(t, os.WriteFile(path, []byte(body), 0o600))

				require.ErrorContains(t, register("rush-x", "127.0.0.1:5001", "token"), "left untouched")

				got, err := os.ReadFile(path)
				require.NoError(t, err)
				require.Equal(t, body, string(got))
			})
		}
	}
}

// Fails if the byte order mark is no longer stripped, or a blank file is refused.
func TestRegisterMCP_ByteOrderMarkAndBlankFile(t *testing.T) {
	for name, body := range map[string]string{
		"bom":   "\xef\xbb\xbf{\"theme\":\"dark\"}",
		"blank": " \n",
	} {
		t.Run(name, func(t *testing.T) {
			home := isolateHomeDir(t)
			path := filepath.Join(home, ".qwen", "settings.json")
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
			require.NoError(t, os.WriteFile(path, []byte(body), 0o600))

			require.NoError(t, RegisterQwenMCP("rush-x", "127.0.0.1:5001", "token"))

			url, ok := readQwenMCPServerURL(t, home, "rush-x")
			require.True(t, ok)
			require.Equal(t, "http://127.0.0.1:5001/mcp", url)
			if name == "bom" {
				got, err := os.ReadFile(path)
				require.NoError(t, err)
				require.Contains(t, string(got), `"theme": "dark"`)
			}
		})
	}
}

// The files carry the bridge token. Fails if a write passes 0o644 again.
func TestRegisterMCP_SettingsStayPrivate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file modes are not enforced on Windows")
	}
	home := isolateHomeDir(t)
	path := filepath.Join(home, ".gemini", "settings.json")
	mode := func() os.FileMode {
		info, err := os.Stat(path)
		require.NoError(t, err)
		return info.Mode().Perm()
	}

	require.NoError(t, RegisterGeminiMCP("rush-x", "127.0.0.1:5001", "token"))
	require.Equal(t, os.FileMode(0o600), mode(), "new file")

	require.NoError(t, os.Chmod(path, 0o640))
	require.NoError(t, RegisterGeminiMCP("rush-y", "127.0.0.1:5002", "token"))
	require.Equal(t, os.FileMode(0o640), mode(), "register keeps the mode")
	DeregisterGeminiMCP("rush-x", "127.0.0.1:5001")
	require.Equal(t, os.FileMode(0o640), mode(), "deregister keeps the mode")
}
