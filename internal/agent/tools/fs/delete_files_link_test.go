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
	"github.com/PHPCraftdream/rush/internal/agent/tools/toolcore"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/kit/fs/fsext"
	"github.com/PHPCraftdream/rush/internal/kit/sys/platform"
	"github.com/stretchr/testify/require"
)

// linkToDir makes link lead to the directory target: a junction on Windows,
// which needs no privilege, a symlink elsewhere.
// longTempDir spells the temp directory as the tools resolve it: a Windows
// runner's TEMP is an 8.3 alias, macOS reaches it through a link.
func longTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	return dir
}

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
	workspace, outside := longTempDir(t), longTempDir(t)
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
	workspace, outside := longTempDir(t), longTempDir(t)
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
	workspace, outside := longTempDir(t), longTempDir(t)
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
	workspace := longTempDir(t)
	tool := NewFSListTool(permission.FolderScope{}, workspace, config.ToolLs{}, nil)
	raw, err := json.Marshal(FSListParams{Items: []FSListItem{{Path: `\\rush-test.invalid\share`}}})
	require.NoError(t, err)

	resp, err := tool.Run(deleteFilesCtx(), fantasy.ToolCall{ID: "l1", Name: FSListToolName, Input: string(raw)})

	require.NoError(t, err)
	require.Contains(t, resp.Content, "network path is outside the folder scope")
}

func TestSkillsPathDoesNotFollowLinkOutOfSkillsDirectory(t *testing.T) {
	skillsDir, outside := longTempDir(t), longTempDir(t)
	linkToDir(t, outside, filepath.Join(skillsDir, "alias"))
	require.NoError(t, os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("s"), 0o644))

	require.False(t, isInSkillsPath(filepath.Join(skillsDir, "alias", "secret.txt"), []string{skillsDir}))
	require.False(t, isInSkillsPath(filepath.Join(skillsDir, "alias"), []string{skillsDir}))
}

// linkToFile makes link a file symlink; skips where symlink creation is unavailable.
func linkToFile(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("skipping: symlink creation unavailable: %v", err)
	}
}

func TestResolveWriteDestinationFollowsLinks(t *testing.T) {
	t.Parallel()
	dir := longTempDir(t)
	real := filepath.Join(dir, "real.txt")
	require.NoError(t, os.WriteFile(real, []byte("x"), 0o644))

	link := filepath.Join(dir, "link.txt")
	linkToFile(t, real, link)
	got, err := resolveWriteDestination(link)
	require.NoError(t, err)
	require.Equal(t, real, got)

	// A dangling link resolves to its (not yet existing) target.
	linkToFile(t, filepath.Join(dir, "absent.txt"), filepath.Join(dir, "dangling.txt"))
	got, err = resolveWriteDestination(filepath.Join(dir, "dangling.txt"))
	require.NoError(t, err)
	require.Equal(t, filepath.Join(dir, "absent.txt"), got)

	// A plain new path resolves to itself.
	got, err = resolveWriteDestination(filepath.Join(dir, "new.txt"))
	require.NoError(t, err)
	require.Equal(t, filepath.Join(dir, "new.txt"), got)
}

func TestResolveWriteDestinationRefusesLinkCycle(t *testing.T) {
	t.Parallel()
	dir := longTempDir(t)
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	linkToFile(t, b, a)
	linkToFile(t, a, b)
	_, err := resolveWriteDestination(a)
	require.Error(t, err)
}

func TestResolveWriteDestinationFollowsLinkedDirectory(t *testing.T) {
	t.Parallel()
	workspace, outside := longTempDir(t), longTempDir(t)
	linkToDir(t, outside, filepath.Join(workspace, "alias"))
	require.NoError(t, os.WriteFile(filepath.Join(outside, "f.txt"), []byte("x"), 0o644))
	got, err := resolveWriteDestination(filepath.Join(workspace, "alias", "f.txt"))
	require.NoError(t, err)
	require.Equal(t, filepath.Join(outside, "f.txt"), got)
}

func TestOSDiskWriteFileReplacesTargetNotLink(t *testing.T) {
	t.Parallel()
	dir := longTempDir(t)
	target, link := filepath.Join(dir, "target.txt"), filepath.Join(dir, "link.txt")
	require.NoError(t, os.WriteFile(target, []byte("old"), 0o644))
	linkToFile(t, target, link)
	require.NoError(t, osDisk{}.WriteFile(t.Context(), link, []byte("new"), 0o644))
	data, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, "new", string(data))
	linkInfo, lstatErr := os.Lstat(link)
	require.NoError(t, lstatErr, "the link itself must survive the write")
	require.Equal(t, os.ModeSymlink, linkInfo.Mode()&os.ModeSymlink, "the link must stay a symlink, not become a regular file")
}

func TestOSDiskWriteFileRefusesForbiddenDestination(t *testing.T) {
	dir := longTempDir(t)
	target, link := filepath.Join(dir, "target.txt"), filepath.Join(dir, "link.txt")
	require.NoError(t, os.WriteFile(target, []byte("keep"), 0o644))
	linkToFile(t, target, link)
	t.Setenv(toolcore.ForbiddenWritesEnv, target)

	err := osDisk{}.WriteFile(t.Context(), link, []byte("new"), 0o644)

	require.Error(t, err)
	require.Contains(t, err.Error(), toolcore.ForbiddenWritesEnv)
	data, readErr := os.ReadFile(target)
	require.NoError(t, readErr)
	require.Equal(t, "keep", string(data), "the protected target must be untouched")
	_, lstatErr := os.Lstat(link)
	require.NoError(t, lstatErr, "the link itself must survive the refused write")
}

// fsWriteScope compiles a scope that grants create/overwrite on the whole
// workspace but carves denied out of it.
func fsWriteScope(t *testing.T, workspace string) permission.FolderScope {
	t.Helper()
	scope, err := permission.BuildFolderScope(permission.FolderScopeSpec{
		WorkingDir: workspace,
		Entries: []permission.FolderScopeEntry{
			{Dir: ".", Ops: []permission.FileOp{permission.FileOpCreate, permission.FileOpOverwrite}},
			{Dir: "restricted"},
		},
	})
	require.NoError(t, err)
	return scope
}

func fsWriteRun(t *testing.T, tool fantasy.AgentTool, items []FSWriteItem) (fantasy.ToolResponse, error) {
	t.Helper()
	raw, err := json.Marshal(FSWriteParams{Items: items})
	require.NoError(t, err)
	return tool.Run(deleteFilesCtx(), fantasy.ToolCall{ID: "w1", Name: FSWriteToolName, Input: string(raw)})
}

// Regression (P0): ResolveScopedPath resolves only the longest EXISTING
// prefix, so a create on a DANGLING file symlink used to be scope-checked as
// the link path inside the allowed scope, and the real disk's WriteFile then
// followed the link and created its target inside the denied carve-out. The
// runner must resolve the actual OS destination, authorize IT, and refuse
// the item — creating nothing anywhere and leaving unrelated files alone.
func TestFSWriteDeniesCreateThroughDanglingLinkIntoDeniedScope(t *testing.T) {
	workspace := longTempDir(t)
	require.NoError(t, os.Mkdir(filepath.Join(workspace, "restricted"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "keep.txt"), []byte("keep"), 0o644))
	linkToFile(t, filepath.Join("restricted", "new.txt"), filepath.Join(workspace, "escape"))

	tool := NewFSWriteTool(fsWriteScope(t, workspace), &deleteFilesAllowService{}, &eolTestHistory{}, &eolTestTracker{}, workspace, nil)
	resp, err := fsWriteRun(t, tool, []FSWriteItem{{Path: "escape", Content: "evil"}})

	require.NoError(t, err)
	require.True(t, resp.IsError, resp.Content)
	require.Contains(t, resp.Content, "denied")
	_, statErr := os.Stat(filepath.Join(workspace, "restricted", "new.txt"))
	require.True(t, os.IsNotExist(statErr), "the denied target must not be created")
	linkInfo, lstatErr := os.Lstat(filepath.Join(workspace, "escape"))
	require.NoError(t, lstatErr)
	require.Equal(t, os.ModeSymlink, linkInfo.Mode()&os.ModeSymlink, "the link must survive the denial")
	data, readErr := os.ReadFile(filepath.Join(workspace, "keep.txt"))
	require.NoError(t, readErr)
	require.Equal(t, "keep", string(data), "the unrelated file must be untouched")
}

// Regression (P1): a relative link target must be joined against the
// RESOLVED parent of the link, not the caller's alias path, and internal
// ".." must be processed physically. alias -> real/sub, then
// real/sub/link -> ../x must land on real/x — the old resolver sent ".."
// back through the alias and produced workspace/x, overwriting an
// unrelated file.
func TestResolveWriteDestinationRelativeLinkThroughAlias(t *testing.T) {
	t.Parallel()
	workspace := longTempDir(t)
	require.NoError(t, os.MkdirAll(filepath.Join(workspace, "real", "sub"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "x"), []byte("keep"), 0o644))
	linkToDir(t, filepath.Join(workspace, "real", "sub"), filepath.Join(workspace, "alias"))
	linkToFile(t, filepath.Join("..", "x"), filepath.Join(workspace, "real", "sub", "link"))

	dest, err := resolveWriteDestination(filepath.Join(workspace, "alias", "link"))
	require.NoError(t, err)
	require.Equal(t, filepath.Join(workspace, "real", "x"), dest)

	require.NoError(t, osDisk{}.WriteFile(t.Context(), filepath.Join(workspace, "alias", "link"), []byte("made"), 0o644))
	made, readErr := os.ReadFile(filepath.Join(workspace, "real", "x"))
	require.NoError(t, readErr)
	require.Equal(t, "made", string(made))
	kept, readErr := os.ReadFile(filepath.Join(workspace, "x"))
	require.NoError(t, readErr)
	require.Equal(t, "keep", string(kept), "the unrelated workspace/x must be untouched")
	linkInfo, lstatErr := os.Lstat(filepath.Join(workspace, "alias", "link"))
	require.NoError(t, lstatErr)
	require.Equal(t, os.ModeSymlink, linkInfo.Mode()&os.ModeSymlink, "the link must stay a link, not become a file")
}

// Regression (intended behaviour): a dangling link whose target IS inside
// the scope still creates the file at the link's target, keeps the link a
// link, and leaves unrelated files untouched.
func TestFSWriteCreatesThroughDanglingLinkInsideScope(t *testing.T) {
	workspace := longTempDir(t)
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "other.txt"), []byte("keep"), 0o644))
	linkToFile(t, "new.txt", filepath.Join(workspace, "alias"))

	tool := NewFSWriteTool(fsWriteScope(t, workspace), &deleteFilesAllowService{}, &eolTestHistory{}, &eolTestTracker{}, workspace, nil)
	resp, err := fsWriteRun(t, tool, []FSWriteItem{{Path: "alias", Content: "made"}})

	require.NoError(t, err)
	require.False(t, resp.IsError, resp.Content)
	data, readErr := os.ReadFile(filepath.Join(workspace, "new.txt"))
	require.NoError(t, readErr)
	require.Equal(t, "made", string(data))
	linkInfo, lstatErr := os.Lstat(filepath.Join(workspace, "alias"))
	require.NoError(t, lstatErr)
	require.Equal(t, os.ModeSymlink, linkInfo.Mode()&os.ModeSymlink, "the link must stay a link, not become a file")
	other, readErr := os.ReadFile(filepath.Join(workspace, "other.txt"))
	require.NoError(t, readErr)
	require.Equal(t, "keep", string(other), "the unrelated file must be untouched")
}
