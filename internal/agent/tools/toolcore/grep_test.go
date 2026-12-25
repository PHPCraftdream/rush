// Grep search tests over a real directory: ignore-file handling and which
// files are searched.

package toolcore

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// searchDir runs the grep tool's search over a directory on disk.
func searchDir(t *testing.T, pattern, dir string) []GrepMatch {
	t.Helper()
	matches, _, _, err := SearchFilesFS(t.Context(), pattern, os.DirFS(dir), ".", dir, dir, "", 100)
	require.NoError(t, err)
	return matches
}

func TestGrepWithIgnoreFiles(t *testing.T) {
	t.Parallel()
	tempDir := t.TempDir()

	// Create test files
	testFiles := map[string]string{
		"file1.txt":           "hello world",
		"file2.txt":           "hello world",
		"ignored/file3.txt":   "hello world",
		"node_modules/lib.js": "hello world",
		"secret.key":          "hello world",
	}

	for path, content := range testFiles {
		fullPath := filepath.Join(tempDir, path)
		require.NoError(t, os.MkdirAll(filepath.Dir(fullPath), 0o755))
		require.NoError(t, os.WriteFile(fullPath, []byte(content), 0o644))
	}

	// Create .gitignore file
	gitignoreContent := "ignored/\n*.key\n"
	require.NoError(t, os.WriteFile(filepath.Join(tempDir, ".gitignore"), []byte(gitignoreContent), 0o644))

	// Create .rushignore file
	rushignoreContent := "node_modules/\n"
	require.NoError(t, os.WriteFile(filepath.Join(tempDir, ".rushignore"), []byte(rushignoreContent), 0o644))

	matches := searchDir(t, "hello world", tempDir)

	// Convert matches to a set of file paths for easier testing
	foundFiles := make(map[string]bool)
	for _, match := range matches {
		foundFiles[filepath.Base(match.Path)] = true
	}

	// Should find file1.txt and file2.txt
	require.True(t, foundFiles["file1.txt"], "Should find file1.txt")
	require.True(t, foundFiles["file2.txt"], "Should find file2.txt")

	// Should NOT find ignored files
	require.False(t, foundFiles["file3.txt"], "Should not find file3.txt (ignored by .gitignore)")
	require.False(t, foundFiles["lib.js"], "Should not find lib.js (ignored by .rushignore)")
	require.False(t, foundFiles["secret.key"], "Should not find secret.key (ignored by .gitignore)")

	// Should find exactly 2 matches
	require.Equal(t, 2, len(matches), "Should find exactly 2 matches")
}

func TestSearchImplementations(t *testing.T) {
	t.Parallel()
	tempDir := t.TempDir()

	for path, content := range map[string]string{
		"file1.go":         "package main\nfunc main() {\n\tfmt.Println(\"hello world\")\n}",
		"file2.js":         "console.log('hello world');",
		"file3.txt":        "hello world from text file",
		"binary.exe":       "\x00\x01\x02\x03",
		"empty.txt":        "",
		"subdir/nested.go": "package nested\n// hello world comment",
		".hidden.txt":      "hello world in hidden file",
		"file4.txt":        "hello world from a banana",
		"file5.txt":        "hello world from a grape",
	} {
		fullPath := filepath.Join(tempDir, path)
		require.NoError(t, os.MkdirAll(filepath.Dir(fullPath), 0o755))
		require.NoError(t, os.WriteFile(fullPath, []byte(content), 0o644))
	}

	require.NoError(t, os.WriteFile(filepath.Join(tempDir, ".gitignore"), []byte("file4.txt\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(tempDir, ".rushignore"), []byte("file5.txt\n"), 0o644))

	matches := searchDir(t, "hello world", tempDir)

	require.Len(t, matches, 4)
	for _, match := range matches {
		require.NotEmpty(t, match.Path)
		require.NotZero(t, match.LineNum)
		require.NotEmpty(t, match.LineText)
		require.NotZero(t, match.ModTime)
		require.NotContains(t, match.Path, ".hidden.txt")
		require.NotContains(t, match.Path, "file4.txt")
		require.NotContains(t, match.Path, "file5.txt")
		require.NotContains(t, match.Path, "binary.exe")
	}
}
