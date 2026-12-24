// Tests of the grep tool's own time limit and of what its walk visits.

package toolcore

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"testing/fstest"
	"time"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/stretchr/testify/require"
)

// deniedFS refuses to open the named paths.
type deniedFS struct {
	inner  fs.FS
	denied map[string]bool
}

func (d deniedFS) Open(name string) (fs.File, error) {
	if d.denied[name] {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrPermission}
	}
	return d.inner.Open(name)
}

// Revert-check: stop counting skipped entries in searchFilesFS.
func TestSearchFilesFSNotesUnreadableEntries(t *testing.T) {
	t.Parallel()
	tree := fstest.MapFS{
		"ok.txt":          {Data: []byte("needle\n")},
		"secret.txt":      {Data: []byte("needle\n")},
		"locked/deep.txt": {Data: []byte("needle\n")},
	}

	matches, _, note, err := SearchFilesFS(t.Context(), "needle",
		deniedFS{inner: tree, denied: map[string]bool{"secret.txt": true, "locked": true}},
		".", ".", ".", "", 100)

	require.NoError(t, err)
	require.Len(t, matches, 1)
	require.Contains(t, note, "2 files or directories could not be read")
}

func writeGrepTree(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	}
	return dir
}

func runGrepTool(ctx context.Context, t *testing.T, dir string, timeout time.Duration, params GrepParams) fantasy.ToolResponse {
	t.Helper()
	input, err := json.Marshal(params)
	require.NoError(t, err)
	tool := NewGrepTool(dir, config.ToolGrep{Timeout: &timeout})
	resp, err := tool.Run(ctx, fantasy.ToolCall{ID: "grep-call", Name: GrepToolName, Input: string(input)})
	require.NoError(t, err)
	return resp
}

// onSecondFile runs stall before the walk scans its second file.
func onSecondFile(ctx context.Context, stall func()) context.Context {
	seen := 0
	return context.WithValue(ctx, regexWalkHookKey{}, func(string) {
		seen++
		if seen == 2 {
			stall()
		}
	})
}

func TestGrepToolReturnsPartialMatchesOnItsOwnTimeout(t *testing.T) {
	t.Parallel()
	dir := writeGrepTree(t, map[string]string{"a.txt": "needle first\n", "b.txt": "needle second\n"})
	const limit = 2 * time.Second
	ctx := onSecondFile(t.Context(), func() { time.Sleep(2 * limit) })

	resp := runGrepTool(ctx, t, dir, limit, GrepParams{Pattern: "needle"})

	require.False(t, resp.IsError, resp.Content)
	require.Contains(t, resp.Content, "needle first")
	require.NotContains(t, resp.Content, "needle second")
	require.Contains(t, resp.Content, "results are incomplete")
	require.Contains(t, resp.Content, "more specific path")
	require.Contains(t, resp.Metadata, `"truncated":true`)
}

func TestGrepToolTimeoutWithoutMatchesIsNotReportedAsAbsence(t *testing.T) {
	t.Parallel()
	dir := writeGrepTree(t, map[string]string{"a.txt": "other\n", "b.txt": "needle\n"})
	const limit = 2 * time.Second
	ctx := onSecondFile(t.Context(), func() { time.Sleep(2 * limit) })

	resp := runGrepTool(ctx, t, dir, limit, GrepParams{Pattern: "needle"})

	require.False(t, resp.IsError, resp.Content)
	require.Contains(t, resp.Content, "No matches found before the time limit")
	require.Contains(t, resp.Content, "results are incomplete")
	require.NotContains(t, resp.Content, "No files found")
}

func TestGrepToolCallerCancellationIsAnError(t *testing.T) {
	t.Parallel()
	dir := writeGrepTree(t, map[string]string{"a.txt": "needle first\n", "b.txt": "needle second\n"})
	cancelCtx, cancel := context.WithCancel(t.Context())
	defer cancel()

	resp := runGrepTool(onSecondFile(cancelCtx, cancel), t, dir, time.Hour, GrepParams{Pattern: "needle"})

	require.True(t, resp.IsError, resp.Content)
	require.Contains(t, resp.Content, context.Canceled.Error())
	require.NotContains(t, resp.Content, "needle first")
}

func TestGrepToolCallerDeadlineIsAnError(t *testing.T) {
	t.Parallel()
	dir := writeGrepTree(t, map[string]string{"a.txt": "needle first\n", "b.txt": "needle second\n"})
	const deadline = 2 * time.Second
	deadlineCtx, cancel := context.WithTimeout(t.Context(), deadline)
	defer cancel()
	ctx := onSecondFile(deadlineCtx, func() { time.Sleep(2 * deadline) })

	resp := runGrepTool(ctx, t, dir, time.Hour, GrepParams{Pattern: "needle"})

	require.True(t, resp.IsError, resp.Content)
	require.Contains(t, resp.Content, context.DeadlineExceeded.Error())
	require.NotContains(t, resp.Content, "needle first")
}

func TestGrepToolSkipsHiddenDirectories(t *testing.T) {
	t.Parallel()
	dir := writeGrepTree(t, map[string]string{
		"kept.txt":         "needle\n",
		".hidden/deep.txt": "needle\n",
	})

	resp := runGrepTool(t.Context(), t, dir, time.Hour, GrepParams{Pattern: "needle"})
	require.Contains(t, resp.Content, "kept.txt")
	require.NotContains(t, resp.Content, "deep.txt")

	resp = runGrepTool(t.Context(), t, dir, time.Hour, GrepParams{Pattern: "needle", Path: ".hidden"})
	require.Contains(t, resp.Content, "deep.txt")
}

func TestGrepToolAppliesIgnoreRulesAboveSearchPath(t *testing.T) {
	t.Parallel()
	dir := writeGrepTree(t, map[string]string{
		".gitignore":                "skipme/\n",
		"sub/kept.txt":              "needle\n",
		"sub/skipme/dependency.txt": "needle\n",
	})

	resp := runGrepTool(t.Context(), t, dir, time.Hour, GrepParams{Pattern: "needle", Path: "sub"})

	require.Contains(t, resp.Content, "kept.txt")
	require.NotContains(t, resp.Content, "dependency.txt")
}

func TestGrepToolSearchesAnIgnoredDirectoryAskedForByPath(t *testing.T) {
	t.Parallel()
	dir := writeGrepTree(t, map[string]string{
		".gitignore":                 "skipme/\n",
		"skipme/.gitignore":          "nested/\n",
		"skipme/pkg/asked.txt":       "needle\n",
		"skipme/nested/excluded.txt": "needle\n",
	})

	for _, path := range []string{"skipme", "skipme/pkg"} {
		resp := runGrepTool(t.Context(), t, dir, time.Hour, GrepParams{Pattern: "needle", Path: path})
		require.Contains(t, resp.Content, "asked.txt", path)
		require.NotContains(t, resp.Content, "excluded.txt", path)
	}
}
