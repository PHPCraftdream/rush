package fs

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/safety/permission"
	"github.com/PHPCraftdream/rush/internal/agent/tools/toolcore"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/PHPCraftdream/rush/internal/store/filetracker"
	"github.com/PHPCraftdream/rush/internal/store/history"
	"github.com/stretchr/testify/require"
)

const historyRegressionSessionID = "session-history-regression"

// historyRegressionFixture shares real SQLite-backed services and an OS disk.
type historyRegressionFixture struct {
	conn        *sql.DB
	workingDir  string
	sessionID   string
	files       history.Service
	tracker     filetracker.Service
	permissions permission.Service
}

func newHistoryRegressionFixture(t *testing.T) *historyRegressionFixture {
	t.Helper()

	dbDir := t.TempDir()
	conn, err := db.Connect(t.Context(), dbDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Release(dbDir) })
	q := db.New(conn)
	_, err = q.CreateSession(t.Context(), db.CreateSessionParams{
		ID: historyRegressionSessionID, Title: "history regression test",
	})
	require.NoError(t, err)

	workingDir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)

	return &historyRegressionFixture{
		conn:        conn,
		workingDir:  workingDir,
		sessionID:   historyRegressionSessionID,
		files:       history.NewService(q, conn),
		tracker:     filetracker.NewService(q),
		permissions: &historyRegressionAllowPermission{},
	}
}

func (f *historyRegressionFixture) scope(t *testing.T, ops ...permission.FileOp) permission.FolderScope {
	t.Helper()
	scope, err := permission.BuildFolderScope(permission.FolderScopeSpec{
		WorkingDir: f.workingDir,
		Entries: []permission.FolderScopeEntry{{
			Dir: f.workingDir,
			Ops: ops,
		}},
	})
	require.NoError(t, err)
	return scope
}

func (f *historyRegressionFixture) writeAndRecordRead(t *testing.T, raw string) string {
	t.Helper()
	path := filepath.Join(f.workingDir, "file.txt")
	require.NoError(t, os.WriteFile(path, []byte(raw), 0o600))
	f.tracker.RecordRead(t.Context(), f.sessionID, path)
	return path
}

func (f *historyRegressionFixture) seed(t *testing.T, raw, historyContent string) (string, history.File) {
	t.Helper()
	path := f.writeAndRecordRead(t, raw)
	baseline, err := f.files.Create(t.Context(), f.sessionID, path, historyContent)
	require.NoError(t, err)
	return path, baseline
}

func (f *historyRegressionFixture) run(t *testing.T, tool fantasy.AgentTool, name string, params any) fantasy.ToolResponse {
	t.Helper()
	input, err := json.Marshal(params)
	require.NoError(t, err)
	response, err := tool.Run(context.WithValue(t.Context(), toolcore.SessionIDContextKey, f.sessionID), fantasy.ToolCall{
		ID: "history-regression-call", Name: name, Input: string(input),
	})
	require.NoError(t, err)
	return response
}

type historyRegressionAllowPermission struct{ permission.Service }

func (*historyRegressionAllowPermission) Request(context.Context, permission.CreatePermissionRequest) (bool, error) {
	return true, nil
}

// Regression: Pass oldContent instead of raw to commitFileChange.
func TestHistoryRegressionRawMixedEndingsLatestVersion(t *testing.T) {
	endings := []struct {
		name   string
		raw    string
		first  string
		second string
	}{
		{
			name:   "mixed",
			raw:    "alpha\nvictim\r\nomega\n",
			first:  "alpha\nfirst\r\nomega\n",
			second: "alpha\nsecond\r\nomega\n",
		},
		{
			name:   "crlf",
			raw:    "alpha\r\nvictim\r\nomega\r\n",
			first:  "alpha\r\nfirst\r\nomega\r\n",
			second: "alpha\r\nsecond\r\nomega\r\n",
		},
	}
	editors := []struct {
		name  string
		apply func(*testing.T, *historyRegressionFixture, string, string)
	}{
		{
			name: "edit",
			apply: func(t *testing.T, f *historyRegressionFixture, old, next string) {
				tool := NewEditTool(f.permissions, f.files, f.tracker, f.workingDir)
				resp := f.run(t, tool, EditToolName, EditParams{FilePath: "file.txt", OldString: old, NewString: next})
				require.False(t, resp.IsError)
			},
		},
		{
			name: "multiedit",
			apply: func(t *testing.T, f *historyRegressionFixture, old, next string) {
				tool := NewMultiEditTool(f.permissions, f.files, f.tracker, f.workingDir)
				resp := f.run(t, tool, MultiEditToolName, MultiEditParams{
					FilePath: "file.txt",
					Edits:    []MultiEditOperation{{OldString: old, NewString: next}},
				})
				require.False(t, resp.IsError)
			},
		},
		{
			name: "fs_replace",
			apply: func(t *testing.T, f *historyRegressionFixture, old, next string) {
				tool := NewFSReplaceTool(f.scope(t, permission.FileOpRead, permission.FileOpReplace), f.permissions, f.files, f.tracker, f.workingDir, OSDisk())
				resp := f.run(t, tool, FSReplaceToolName, FSReplaceParams{
					Items: []FSReplaceItem{{Path: "file.txt", OldString: old, NewString: next}},
				})
				require.False(t, resp.IsError)
			},
		},
		{
			name: "fs_write_lines",
			apply: func(t *testing.T, f *historyRegressionFixture, _, next string) {
				tool := NewFSWriteLinesTool(f.scope(t, permission.FileOpWriteLines), f.permissions, f.files, f.tracker, f.workingDir, OSDisk())
				resp := f.run(t, tool, FSWriteLinesToolName, FSWriteLinesParams{
					Items: []FSWriteLinesItem{{Path: "file.txt", StartLine: 2, EndLine: 2, Content: next}},
				})
				require.False(t, resp.IsError)
			},
		},
	}

	for _, ending := range endings {
		for _, editor := range editors {
			t.Run(ending.name+"/"+editor.name, func(t *testing.T) {
				f := newHistoryRegressionFixture(t)
				path := f.writeAndRecordRead(t, ending.raw)
				versions, err := f.files.ListBySession(t.Context(), f.sessionID)
				require.NoError(t, err)
				require.Empty(t, versions, "the disk baseline must not be pre-seeded into history")

				editor.apply(t, f, "victim", "first")
				diskContent, err := os.ReadFile(path)
				require.NoError(t, err)
				require.Equal(t, ending.first, string(diskContent))
				versions, err = f.files.ListBySession(t.Context(), f.sessionID)
				require.NoError(t, err)
				require.Len(t, versions, 2)
				require.Equal(t, []string{ending.raw, ending.first}, []string{versions[0].Content, versions[1].Content})

				editor.apply(t, f, "first", "second")
				diskContent, err = os.ReadFile(path)
				require.NoError(t, err)
				require.Equal(t, ending.second, string(diskContent))
				versions, err = f.files.ListBySession(t.Context(), f.sessionID)
				require.NoError(t, err)
				require.Len(t, versions, 3)
				require.Equal(t, []string{ending.raw, ending.first, ending.second}, []string{
					versions[0].Content, versions[1].Content, versions[2].Content,
				})
			})
		}
	}
}

// Break by returning an empty ToolResponse on CreateVersion failure.
func TestHistoryRegressionInsertFailureAfterDiskWrite(t *testing.T) {
	const raw = "alpha\nvictim\r\nomega\n"
	const expected = "alpha\nupdated\r\nomega\n"

	writers := []struct {
		name string
		run  func(*testing.T, *historyRegressionFixture)
	}{
		{
			name: "edit",
			run: func(t *testing.T, f *historyRegressionFixture) {
				tool := NewEditTool(f.permissions, f.files, f.tracker, f.workingDir)
				resp := f.run(t, tool, EditToolName, EditParams{FilePath: "file.txt", OldString: "victim", NewString: "updated"})
				require.True(t, resp.IsError)
				require.Contains(t, strings.Join(strings.Fields(resp.Content), " "), "File changed on disk, but history was not saved")
			},
		},
		{
			name: "multiedit",
			run: func(t *testing.T, f *historyRegressionFixture) {
				tool := NewMultiEditTool(f.permissions, f.files, f.tracker, f.workingDir)
				resp := f.run(t, tool, MultiEditToolName, MultiEditParams{FilePath: "file.txt", Edits: []MultiEditOperation{{OldString: "victim", NewString: "updated"}}})
				require.True(t, resp.IsError)
				require.Contains(t, strings.Join(strings.Fields(resp.Content), " "), "File changed on disk, but history was not saved")
			},
		},
		{
			name: "fs_replace",
			run: func(t *testing.T, f *historyRegressionFixture) {
				tool := NewFSReplaceTool(f.scope(t, permission.FileOpRead, permission.FileOpReplace), f.permissions, f.files, f.tracker, f.workingDir, OSDisk())
				resp := f.run(t, tool, FSReplaceToolName, FSReplaceParams{Items: []FSReplaceItem{{Path: "file.txt", OldString: "victim", NewString: "updated"}}})
				require.True(t, resp.IsError)
				require.Contains(t, strings.Join(strings.Fields(resp.Content), " "), "File changed on disk, but history was not saved")
			},
		},
		{
			name: "fs_write_lines",
			run: func(t *testing.T, f *historyRegressionFixture) {
				tool := NewFSWriteLinesTool(f.scope(t, permission.FileOpWriteLines), f.permissions, f.files, f.tracker, f.workingDir, OSDisk())
				resp := f.run(t, tool, FSWriteLinesToolName, FSWriteLinesParams{Items: []FSWriteLinesItem{{Path: "file.txt", StartLine: 2, EndLine: 2, Content: "updated"}}})
				require.True(t, resp.IsError)
				require.Contains(t, strings.Join(strings.Fields(resp.Content), " "), "File changed on disk, but history was not saved")
			},
		},
		{
			name: "write",
			run: func(t *testing.T, f *historyRegressionFixture) {
				tool := NewWriteTool(f.permissions, f.files, f.tracker, f.workingDir)
				resp := f.run(t, tool, WriteToolName, WriteParams{FilePath: "file.txt", Content: expected})
				require.True(t, resp.IsError)
				require.Contains(t, strings.Join(strings.Fields(resp.Content), " "), "File changed on disk, but history was not saved")
			},
		},
		{
			name: "fs_write",
			run: func(t *testing.T, f *historyRegressionFixture) {
				tool := NewFSWriteTool(f.scope(t, permission.FileOpOverwrite), f.permissions, f.files, f.tracker, f.workingDir, OSDisk())
				resp := f.run(t, tool, FSWriteToolName, FSWriteParams{Items: []FSWriteItem{{Path: "file.txt", Content: expected}}})
				require.True(t, resp.IsError)
				require.Contains(t, strings.Join(strings.Fields(resp.Content), " "), "File changed on disk, but history was not saved")
			},
		},
	}

	for _, hasBaseline := range []bool{false, true} {
		baselineName := "unseeded"
		if hasBaseline {
			baselineName = "seeded"
		}
		for _, writer := range writers {
			t.Run(baselineName+"/"+writer.name, func(t *testing.T) {
				f := newHistoryRegressionFixture(t)
				var path string
				if hasBaseline {
					path, _ = f.seed(t, raw, raw)
				} else {
					path = f.writeAndRecordRead(t, raw)
				}
				_, err := f.conn.ExecContext(t.Context(), `
					CREATE TRIGGER reject_history_regression_insert
					BEFORE INSERT ON files
					BEGIN
						SELECT RAISE(ABORT, 'history insert rejected');
					END;
				`)
				require.NoError(t, err)

				writer.run(t, f)
				diskContent, err := os.ReadFile(path)
				require.NoError(t, err)
				require.Equal(t, expected, string(diskContent))
			})
		}
	}
}
