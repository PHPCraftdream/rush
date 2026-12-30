package tools

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/tools/fs"
	"github.com/PHPCraftdream/rush/internal/store/history"
	"github.com/stretchr/testify/require"
)

func TestEditAndWriteKeepFileMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no Unix permission bits")
	}
	t.Setenv("RUSH_GLOBAL_DATA", t.TempDir())
	t.Setenv("RUSH_GLOBAL_CONFIG", t.TempDir())
	dir := t.TempDir()
	path := filepath.Join(dir, "deploy.sh")
	require.NoError(t, os.WriteFile(path, []byte("echo one\n"), 0o600))
	require.NoError(t, os.Chmod(path, 0o750))
	tracker := &mockEditFileTracker{lastRead: time.Now().Add(time.Minute)}
	ctx := context.WithValue(t.Context(), SessionIDContextKey, "keep-mode")
	run := func(tool fantasy.AgentTool, name string, params any, want string) {
		input, err := json.Marshal(params)
		require.NoError(t, err)
		response, err := tool.Run(ctx, fantasy.ToolCall{ID: name, Name: name, Input: string(input)})
		require.NoError(t, err)
		require.False(t, response.IsError, response.Content)
		content, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, want, string(content))
		info, err := os.Stat(path)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o750), info.Mode().Perm())
	}
	run(NewEditTool(&mockPermissionService{}, &mockHistoryService{}, tracker, dir), EditToolName,
		EditParams{FilePath: path, OldString: "one", NewString: "two"}, "echo two\n")
	run(NewWriteTool(&mockPermissionService{}, &mockHistoryService{}, tracker, dir), WriteToolName,
		WriteParams{FilePath: path, Content: "echo three\n"}, "echo three\n")
}

func TestEditNoWriteProofPrecedesPermissionsAndHistory(t *testing.T) {
	t.Setenv("RUSH_GLOBAL_DATA", t.TempDir())
	t.Setenv("RUSH_GLOBAL_CONFIG", t.TempDir())
	for _, tc := range []struct {
		name, content, old, replacement, reason string
		all                                     bool
	}{
		{"missing replacement", "alpha\nbeta\n", "missing", "new", "missing_old", false},
		{"missing all replacements", "alpha\nbeta\n", "missing", "new", "missing_old", true},
		{"missing deletion", "alpha\nbeta\n", "missing", "", "missing_old", false},
		{"missing all deletions", "alpha\nbeta\n", "missing", "", "missing_old", true},
		{"equal replacement", "alpha\nbeta\n", "beta", "beta", "equal_content", false},
		{"equal all replacements", "alpha\nbeta\n", "beta", "beta", "equal_content", true},
		{"equal CRLF replacement", "alpha\r\nbeta\r\n", "beta", "beta", "equal_content", false},
		{"multiple matches", "alpha\nalpha\n", "alpha", "new", "multiple_matches", false},
		{"multiple equal matches", "alpha\nalpha\n", "alpha", "alpha", "multiple_matches", false},
		{"multiple deletions", "alpha\nalpha\n", "alpha", "", "multiple_matches", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "fixture.txt")
			require.NoError(t, os.WriteFile(path, []byte(tc.content), 0o600))
			tracker := &mockEditFileTracker{lastRead: time.Now().Add(time.Second)}
			ctx := context.WithValue(t.Context(), SessionIDContextKey, "edit-effect")
			// Nil services make any permission/history access fail this test.
			tool := NewEditTool(nil, nil, tracker, dir)
			input, err := json.Marshal(EditParams{FilePath: path, OldString: tc.old, NewString: tc.replacement, ReplaceAll: tc.all})
			require.NoError(t, err)
			response, err := tool.Run(ctx, fantasy.ToolCall{ID: "edit", Name: EditToolName, Input: string(input)})
			require.NoError(t, err)
			require.True(t, response.IsError)
			content, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, tc.content, string(content), "native edit changed bytes despite rejection")
			if tc.reason == "" {
				require.Empty(t, response.Metadata, "unproven errors must remain conservative")
				return
			}
			var metadata EditEffectMetadata
			require.NoError(t, json.Unmarshal([]byte(response.Metadata), &metadata))
			require.True(t, metadata.EditEffect.NoWrite)
			require.Equal(t, tc.reason, metadata.EditEffect.Reason)
		})
	}
}

func TestEditExternalChangeAllowsFreshReadAfterRejection(t *testing.T) {
	t.Setenv("RUSH_GLOBAL_DATA", t.TempDir())
	t.Setenv("RUSH_GLOBAL_CONFIG", t.TempDir())
	for _, old := range []string{"missing", "current"} {
		t.Run(old, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "fixture.txt")
			require.NoError(t, os.WriteFile(path, []byte("current\n"), 0o600))
			tracker := &mockEditFileTracker{lastRead: time.Now().Add(-time.Hour)}
			ctx := context.WithValue(t.Context(), SessionIDContextKey, "external-change")
			tool := NewEditTool(nil, nil, tracker, dir)
			input, err := json.Marshal(EditParams{FilePath: path, OldString: old, NewString: "current"})
			require.NoError(t, err)
			response, err := tool.Run(ctx, fantasy.ToolCall{ID: "edit", Name: EditToolName, Input: string(input)})
			require.NoError(t, err)
			require.True(t, response.IsError)
			require.Empty(t, response.Metadata, "external modification must permit the existing coverage reset")
			require.Equal(t, []string{path}, tracker.reads)
		})
	}
}

type editEffectFailingHistory struct {
	mockHistoryService
	err error
}

func (h *editEffectFailingHistory) GetByPathAndSession(context.Context, string, string) (history.File, error) {
	return history.File{}, sql.ErrNoRows
}

func (h *editEffectFailingHistory) Create(context.Context, string, string, string) (history.File, error) {
	return history.File{}, h.err
}

func TestEditPostWriteHistoryErrorHasNoNoWriteProof(t *testing.T) {
	t.Setenv("RUSH_GLOBAL_DATA", t.TempDir())
	t.Setenv("RUSH_GLOBAL_CONFIG", t.TempDir())
	dir := t.TempDir()
	path := filepath.Join(dir, "fixture.txt")
	require.NoError(t, os.WriteFile(path, []byte("alpha\n"), 0o600))
	failure := errors.New("history failed after disk write")
	ctx := context.WithValue(t.Context(), SessionIDContextKey, "edit-effect")
	tracker := &mockEditFileTracker{lastRead: time.Now().Add(time.Second)}
	tool := NewEditTool(&mockPermissionService{}, &editEffectFailingHistory{err: failure}, tracker, dir)
	input, err := json.Marshal(EditParams{FilePath: path, OldString: "alpha", NewString: "beta"})
	require.NoError(t, err)
	response, err := tool.Run(ctx, fantasy.ToolCall{ID: "edit", Name: EditToolName, Input: string(input)})
	require.NoError(t, err, "a history failure must not end the run")
	require.True(t, response.IsError)
	require.Contains(t, response.Content, "File changed on disk, but history was not saved")
	require.Contains(t, response.Content, failure.Error())
	require.Empty(t, response.Metadata)
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "beta\n", string(content), "history failure must not be mistaken for a no-write outcome")
}

func TestEditMultipleMatchesProofRequiresSentinelAndNoRefresh(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		err       error
		refreshed bool
		proof     bool
		typed     bool
	}{
		{"typed", fs.ErrEditMultipleMatches, false, true, true},
		{"generic same text", errors.New(fs.ErrEditMultipleMatches.Error()), false, false, false},
		{"typed refreshed", fs.ErrEditMultipleMatches, true, false, true},
		{"generic missing same text", errors.New(fs.ErrEditOldStringNotFound.Error()), false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			response := EditReplacementErrorResponse(tc.err, tc.refreshed)
			require.True(t, response.IsError)
			require.Equal(t, tc.err.Error(), response.Content)
			if tc.typed {
				// Identity oracle: the typed input must be the real fs sentinel,
				// not merely an error with equal text.
				require.ErrorIs(t, tc.err, fs.ErrEditMultipleMatches)
			}
			if !tc.proof {
				require.Empty(t, response.Metadata)
				return
			}
			var proof EditEffectMetadata
			require.NoError(t, json.Unmarshal([]byte(response.Metadata), &proof))
			require.True(t, proof.EditEffect.NoWrite)
			require.Equal(t, "multiple_matches", proof.EditEffect.Reason)
		})
	}
}
