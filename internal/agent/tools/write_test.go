package tools

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/tools/toolcore"
	"github.com/PHPCraftdream/rush/internal/kit/fs/fsext"
	"github.com/PHPCraftdream/rush/internal/kit/sys/platform"
	"github.com/stretchr/testify/require"
)

type mockFileTrackerService struct{}

func (m mockFileTrackerService) RecordRead(ctx context.Context, sessionID, path string) {}

func (m mockFileTrackerService) LastReadTime(ctx context.Context, sessionID, path string) time.Time {
	return time.Now()
}

func (m mockFileTrackerService) ListReadFiles(ctx context.Context, sessionID string) ([]string, error) {
	return nil, nil
}

func TestWriteToolForbiddenTargetThroughSymlinkedParent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation may require elevated privileges on Windows")
	}

	root := t.TempDir()
	realDir := filepath.Join(root, "real")
	aliasDir := filepath.Join(root, "alias")
	require.NoError(t, os.Mkdir(realDir, 0o755))
	require.NoError(t, os.Symlink(realDir, aliasDir))
	blocked := filepath.Join(realDir, "blocked.txt")
	t.Setenv(toolcore.ForbiddenWritesEnv, blocked)

	ctx := context.WithValue(context.Background(), SessionIDContextKey, "test-session")
	tool := NewWriteTool(&mockPermissionService{}, &mockHistoryService{}, mockFileTrackerService{}, root)
	input, err := json.Marshal(WriteParams{FilePath: filepath.Join("alias", "blocked.txt"), Content: "must not write"})
	require.NoError(t, err)
	resp, err := tool.Run(ctx, fantasy.ToolCall{ID: "test-call", Name: WriteToolName, Input: string(input)})
	require.NoError(t, err)
	require.True(t, resp.IsError)
	require.Contains(t, resp.Content, toolcore.ForbiddenWritesEnv)
	require.NoFileExists(t, blocked)
}

func TestWriteToolWritesEmptyNewFile(t *testing.T) {
	t.Parallel()

	workingDir := t.TempDir()
	ctx := context.WithValue(context.Background(), SessionIDContextKey, "test-session")

	tool := NewWriteTool(&mockPermissionService{}, &mockHistoryService{}, mockFileTrackerService{}, workingDir)

	input, err := json.Marshal(WriteParams{FilePath: "empty.txt", Content: ""})
	require.NoError(t, err)

	resp, err := tool.Run(ctx, fantasy.ToolCall{
		ID:    "test-call",
		Name:  WriteToolName,
		Input: string(input),
	})
	require.NoError(t, err)
	require.False(t, resp.IsError)

	b, err := os.ReadFile(filepath.Join(workingDir, "empty.txt"))
	require.NoError(t, err)
	require.Equal(t, "", string(b))
}

// linkDir makes link lead to the directory target: a junction on Windows,
// which needs no privilege, a symlink elsewhere.
func linkDir(t *testing.T, target, link string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		out, err := platform.Command(t.Context(), "cmd", "/c", "mklink", "/J", link, target).CombinedOutput()
		require.NoError(t, err, string(out))
		return
	}
	require.NoError(t, os.Symlink(target, link))
}

// deniedWriteTools are the tools that ask before writing, over one denying
// permission service.
func deniedWriteTools(perms *readAuthPermissionService, root string) map[string]fantasy.AgentTool {
	files, tracker := &mockHistoryService{}, mockFileTrackerService{}
	return map[string]fantasy.AgentTool{
		WriteToolName:     NewWriteTool(perms, files, tracker, root),
		EditToolName:      NewEditTool(perms, files, tracker, root),
		MultiEditToolName: NewMultiEditTool(perms, files, tracker, root),
		DownloadToolName:  NewDownloadTool(perms, root, http.DefaultClient),
	}
}

func TestWriteQuestionsNameTheTargetBehindALinkedDirectory(t *testing.T) {
	t.Parallel()

	workspace, outside := t.TempDir(), t.TempDir()
	linkDir(t, outside, filepath.Join(workspace, "alias"))
	require.NoError(t, os.WriteFile(filepath.Join(outside, "have.txt"), []byte("old text\n"), 0o644))
	have, fresh := filepath.Join("alias", "have.txt"), filepath.Join("alias", "new.txt")

	for _, tc := range []struct {
		tool   string
		params any
	}{
		{WriteToolName, WriteParams{FilePath: have, Content: "new text\n"}},
		{EditToolName, EditParams{FilePath: fresh, NewString: "x"}},
		{EditToolName, EditParams{FilePath: have, OldString: "old"}},
		{EditToolName, EditParams{FilePath: have, OldString: "old", NewString: "new"}},
		{MultiEditToolName, MultiEditParams{FilePath: fresh, Edits: []MultiEditOperation{{NewString: "x"}}}},
		{MultiEditToolName, MultiEditParams{FilePath: have, Edits: []MultiEditOperation{{OldString: "old", NewString: "new"}}}},
		{DownloadToolName, DownloadParams{URL: "http://example.invalid/f", FilePath: fresh}},
	} {
		perms := newReadAuthPermissionService(false)
		runReadAuthTool(t, deniedWriteTools(perms, workspace)[tc.tool], tc.tool, tc.params)

		require.Len(t, perms.requests, 1, tc.tool)
		raw, err := json.Marshal(perms.requests[0].Params)
		require.NoError(t, err)
		var asked struct {
			FilePath string `json:"file_path"`
		}
		require.NoError(t, json.Unmarshal(raw, &asked))
		for _, path := range []string{asked.FilePath, perms.requests[0].Path} {
			require.False(t, fsext.HasPrefix(path, workspace), "%s asks about %s", tc.tool, path)
		}
		want, err := os.Stat(outside)
		require.NoError(t, err)
		got, err := os.Stat(filepath.Dir(asked.FilePath))
		require.NoError(t, err)
		require.True(t, os.SameFile(want, got), "%s asks about %s", tc.tool, asked.FilePath)
		require.Contains(t, perms.requests[0].Description, asked.FilePath, tc.tool)
	}
}

// A write tool asks about a network path before anything opens it: opening
// the unreachable host would answer with an OS error and no question.
func TestWriteToolsAskBeforeOpeningANetworkPath(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("UNC paths exist on Windows only")
	}
	workspace := t.TempDir()
	t.Setenv(toolcore.ForbiddenWritesEnv, filepath.Join(workspace, "blocked.txt"))
	remote := `\\rush-test.invalid\share\f.txt`

	for name, params := range map[string]any{
		WriteToolName:     WriteParams{FilePath: remote, Content: "x"},
		EditToolName:      EditParams{FilePath: remote, NewString: "x"},
		MultiEditToolName: MultiEditParams{FilePath: remote, Edits: []MultiEditOperation{{NewString: "x"}}},
		DownloadToolName:  DownloadParams{URL: "http://example.invalid/f", FilePath: remote},
	} {
		perms := newReadAuthPermissionService(false)
		resp := runReadAuthTool(t, deniedWriteTools(perms, workspace)[name], name, params)

		require.True(t, resp.StopTurn, "%s: %s", name, resp.Content)
		require.Len(t, perms.requests, 1, name)
		require.Equal(t, remote, perms.requests[0].Path, name)
	}
}
