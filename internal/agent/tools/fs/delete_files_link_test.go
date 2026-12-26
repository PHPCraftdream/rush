package fs

// Links and junctions that leave the workspace.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/safety/permission"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/kit/fs/fsext"
	"github.com/PHPCraftdream/rush/internal/kit/sys/platform"
	"github.com/stretchr/testify/require"
)

// linkToDir makes link lead to the directory target: a junction on Windows,
// which needs no privilege, a symlink elsewhere.
func linkToDir(t *testing.T, target, link string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		out, err := platform.Command(t.Context(), "cmd", "/c", "mklink", "/J", link, target).CombinedOutput()
		require.NoError(t, err, string(out))
		return
	}
	require.NoError(t, os.Symlink(target, link))
}

type recordingDenyService struct {
	permission.Service
	requests []permission.CreatePermissionRequest
}

func (s *recordingDenyService) Request(_ context.Context, req permission.CreatePermissionRequest) (bool, error) {
	s.requests = append(s.requests, req)
	return false, nil
}

func TestDeleteFilesRefusesFileBehindLinkedDirectory(t *testing.T) {
	workspace, outside := t.TempDir(), t.TempDir()
	linkToDir(t, outside, filepath.Join(workspace, "alias"))
	keep := filepath.Join(outside, "keep.txt")
	require.NoError(t, os.WriteFile(keep, []byte("keep"), 0o644))

	tool := NewDeleteFilesTool(&deleteFilesAllowService{}, workspace, "")
	resp, err := deleteFilesRun(t, tool, DeleteFilesParams{Paths: []string{filepath.Join("alias", "keep.txt")}})

	require.NoError(t, err)
	require.True(t, resp.IsError, resp.Content)
	require.Contains(t, resp.Content, "outside_worktree")
	require.FileExists(t, keep)
}

func TestFSWriteQuestionNamesTargetBehindLinkedDirectory(t *testing.T) {
	workspace, outside := t.TempDir(), t.TempDir()
	linkToDir(t, outside, filepath.Join(workspace, "alias"))

	perms := &recordingDenyService{}
	tool := NewFSWriteTool(permission.FolderScope{}, perms, nil, nil, workspace, nil)
	raw, err := json.Marshal(FSWriteParams{Items: []FSWriteItem{{Path: filepath.Join("alias", "new.txt"), Content: "x"}}})
	require.NoError(t, err)
	_, err = tool.Run(deleteFilesCtx(), fantasy.ToolCall{ID: "w1", Name: FSWriteToolName, Input: string(raw)})
	require.NoError(t, err)

	require.Len(t, perms.requests, 1)
	asked, ok := perms.requests[0].Params.(FSWritePermissionsParams)
	require.True(t, ok)
	require.Len(t, asked.Paths, 1)
	require.False(t, fsext.HasPrefix(asked.Paths[0], workspace), asked.Paths[0])
	require.Equal(t, asked.Paths[0], perms.requests[0].Path)
	require.Contains(t, perms.requests[0].Description, asked.Paths[0])
}

func TestGlobToolOmitsFilesBehindLinksLeavingTheWorkspace(t *testing.T) {
	workspace, outside := t.TempDir(), t.TempDir()
	linkToDir(t, outside, filepath.Join(workspace, "alias"))
	require.NoError(t, os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("s"), 0o644))
	require.NoError(t, os.Mkdir(filepath.Join(workspace, "b"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "b", "own.txt"), []byte("o"), 0o644))
	tool := NewGlobTool(workspace)

	glob := func(pattern string) string {
		raw, err := json.Marshal(GlobParams{Pattern: pattern})
		require.NoError(t, err)
		resp, err := tool.Run(deleteFilesCtx(), fantasy.ToolCall{ID: "g1", Name: GlobToolName, Input: string(raw)})
		require.NoError(t, err)
		return resp.Content
	}

	for _, pattern := range []string{"alias/*", "*/secret.txt"} {
		require.NotContains(t, glob(pattern), "secret.txt", pattern)
	}
	for _, pattern := range []string{"{alias,b}/*", "**/*.txt"} {
		text := glob(pattern)
		require.Contains(t, text, "own.txt", pattern)
		require.NotContains(t, text, "secret", pattern)
	}
}

func TestFSListDoesNotOpenUnscopedNetworkPath(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("UNC paths exist on Windows only")
	}
	workspace := t.TempDir()
	tool := NewFSListTool(permission.FolderScope{}, workspace, config.ToolLs{}, nil)
	raw, err := json.Marshal(FSListParams{Items: []FSListItem{{Path: `\\rush-test.invalid\share`}}})
	require.NoError(t, err)

	resp, err := tool.Run(deleteFilesCtx(), fantasy.ToolCall{ID: "l1", Name: FSListToolName, Input: string(raw)})

	require.NoError(t, err)
	require.Contains(t, resp.Content, "network path is outside the folder scope")
}

func TestSkillsPathDoesNotFollowLinkOutOfSkillsDirectory(t *testing.T) {
	skillsDir, outside := t.TempDir(), t.TempDir()
	linkToDir(t, outside, filepath.Join(skillsDir, "alias"))
	require.NoError(t, os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("s"), 0o644))

	require.False(t, isInSkillsPath(filepath.Join(skillsDir, "alias", "secret.txt"), []string{skillsDir}))
	require.False(t, isInSkillsPath(filepath.Join(skillsDir, "alias"), []string{skillsDir}))
}
