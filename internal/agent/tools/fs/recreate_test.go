package fs

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/tools/toolcore"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/PHPCraftdream/rush/internal/store/filetracker"
	"github.com/PHPCraftdream/rush/internal/store/history"
	"github.com/stretchr/testify/require"
)

func recreateServices(t *testing.T, sessionID string) (history.Service, filetracker.Service) {
	t.Helper()
	dbDir := t.TempDir()
	conn, err := db.Connect(t.Context(), dbDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Release(dbDir) })
	q := db.New(conn)
	_, err = q.CreateSession(t.Context(), db.CreateSessionParams{ID: sessionID, Title: "file history recreation"})
	require.NoError(t, err)
	return history.NewService(q, conn), filetracker.NewService(q)
}

func recreateRunEdit(t *testing.T, tool fantasy.AgentTool, sessionID string, params EditParams) fantasy.ToolResponse {
	t.Helper()
	raw, err := json.Marshal(params)
	require.NoError(t, err)
	resp, err := tool.Run(context.WithValue(t.Context(), toolcore.SessionIDContextKey, sessionID), fantasy.ToolCall{
		ID: "recreate-edit", Name: EditToolName, Input: string(raw),
	})
	require.NoError(t, err)
	return resp
}

func recreateRunWrite(t *testing.T, tool fantasy.AgentTool, sessionID string, params WriteParams) fantasy.ToolResponse {
	t.Helper()
	raw, err := json.Marshal(params)
	require.NoError(t, err)
	resp, err := tool.Run(context.WithValue(t.Context(), toolcore.SessionIDContextKey, sessionID), fantasy.ToolCall{
		ID: "recreate-write", Name: WriteToolName, Input: string(raw),
	})
	require.NoError(t, err)
	return resp
}

func recreateCollapsedResponse(resp fantasy.ToolResponse) string {
	return strings.Join(strings.Fields(resp.Content), " ")
}

// This catches skipping CreateVersion(newContent) after an edit.
func TestRecreateEditPreservesHistoryVersions(t *testing.T) {
	workingDir := longTempDir(t)
	const sessionID = "recreate-edit-history"
	files, tracker := recreateServices(t, sessionID)
	tool := NewEditTool(&deleteFilesAllowService{}, files, tracker, workingDir)
	path := filepath.Join(workingDir, "recreated.txt")

	resp := recreateRunEdit(t, tool, sessionID, EditParams{FilePath: path, NewString: "first"})
	require.False(t, resp.IsError, recreateCollapsedResponse(resp))
	resp = recreateRunEdit(t, tool, sessionID, EditParams{FilePath: path, OldString: "first", NewString: "changed"})
	require.False(t, resp.IsError, recreateCollapsedResponse(resp))
	resp = recreateRunEdit(t, tool, sessionID, EditParams{FilePath: path, OldString: "changed", NewString: "third"})
	require.False(t, resp.IsError, recreateCollapsedResponse(resp))
	require.NoError(t, os.Remove(path))
	resp = recreateRunEdit(t, tool, sessionID, EditParams{FilePath: path, NewString: "latest"})
	require.False(t, resp.IsError, recreateCollapsedResponse(resp))
	require.Contains(t, recreateCollapsedResponse(resp), "File created")

	versions, err := files.ListBySession(t.Context(), sessionID)
	require.NoError(t, err)
	require.Len(t, versions, 6)
	for i, content := range []string{"", "first", "changed", "third", "", "latest"} {
		require.Equal(t, int64(i), versions[i].Version)
		require.Equal(t, content, versions[i].Content)
	}
	latest, err := files.GetByPathAndSession(t.Context(), path, sessionID)
	require.NoError(t, err)
	require.Equal(t, "latest", latest.Content)
	diskContent, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "latest", string(diskContent))
}

// This catches Create using InitialVersion instead of next version.
func TestRecreateHistoryCreateAppendsAfterManyVersions(t *testing.T) {
	const sessionID = "recreate-direct-history"
	files, _ := recreateServices(t, sessionID)
	path := filepath.Join(longTempDir(t), "direct.txt")
	require.NoError(t, os.WriteFile(path, []byte("disk content"), 0o600))

	first, err := files.Create(t.Context(), sessionID, path, "snapshot-0")
	require.NoError(t, err)
	require.Equal(t, int64(0), first.Version)
	for i, content := range []string{"snapshot-1", "snapshot-2", "snapshot-3", "snapshot-4"} {
		version, err := files.CreateVersion(t.Context(), sessionID, path, content)
		require.NoError(t, err)
		require.Equal(t, int64(i+1), version.Version)
	}
	latest, err := files.Create(t.Context(), sessionID, path, "newest")
	require.NoError(t, err)
	require.Equal(t, int64(5), latest.Version)

	versions, err := files.ListBySession(t.Context(), sessionID)
	require.NoError(t, err)
	require.Len(t, versions, 6)
	require.Equal(t, "newest", versions[5].Content)
}

// This catches ignoring readErr and overwriting unreadable bytes.
func TestRecreateWriteRefusesUnreadableExistingFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not enforce POSIX read permission bits")
	}

	workingDir := longTempDir(t)
	const sessionID = "recreate-unreadable-write"
	files, tracker := recreateServices(t, sessionID)
	path := filepath.Join(workingDir, "write-only.txt")
	const original = "keep existing bytes"
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	_, err := files.Create(t.Context(), sessionID, path, original)
	require.NoError(t, err)
	beforeHistory, err := files.ListBySession(t.Context(), sessionID)
	require.NoError(t, err)
	beforeInfo, err := os.Stat(path)
	require.NoError(t, err)
	beforeMode := beforeInfo.Mode().Perm()

	if err := os.Chmod(path, 0o200); err != nil {
		t.Skipf("cannot make fixture unreadable: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, beforeMode) })
	if _, err := os.ReadFile(path); err == nil {
		_ = os.Chmod(path, beforeMode)
		t.Skip("process can read a write-only file")
	}

	tool := NewWriteTool(&deleteFilesAllowService{}, files, tracker, workingDir)
	resp := recreateRunWrite(t, tool, sessionID, WriteParams{FilePath: path, Content: "replacement"})
	require.True(t, resp.IsError, recreateCollapsedResponse(resp))
	require.Contains(t, recreateCollapsedResponse(resp), "Nothing was written")
	require.True(t, tracker.LastReadTime(t.Context(), sessionID, path).IsZero())
	deniedInfo, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o200), deniedInfo.Mode().Perm())
	require.NoError(t, os.Chmod(path, beforeMode))
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, original, string(content))
	afterInfo, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, beforeMode, afterInfo.Mode().Perm())
	afterHistory, err := files.ListBySession(t.Context(), sessionID)
	require.NoError(t, err)
	require.Equal(t, beforeHistory, afterHistory)
}
