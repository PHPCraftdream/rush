package fs

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/safety/permission"
	"github.com/PHPCraftdream/rush/internal/agent/tools/toolcore"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/stretchr/testify/require"
)

// Mutation: replacing AtomicCreateFile with AtomicRewriteFile overwrites the file created during permission.
func TestCreateToolsRefuseFileAppearingDuringPermission(t *testing.T) {
	const external = "B saved by the user"
	cases := []struct {
		name  string
		build func(*historyRegressionFixture) (fantasy.AgentTool, string, any)
	}{
		{
			name: "edit",
			build: func(f *historyRegressionFixture) (fantasy.AgentTool, string, any) {
				return NewEditTool(f.permissions, f.files, f.tracker, f.workingDir), EditToolName,
					EditParams{FilePath: "notes.txt", NewString: "A"}
			},
		},
		{
			name: "write",
			build: func(f *historyRegressionFixture) (fantasy.AgentTool, string, any) {
				return NewWriteTool(f.permissions, f.files, f.tracker, f.workingDir), WriteToolName,
					WriteParams{FilePath: "notes.txt", Content: "A"}
			},
		},
		{
			name: "multiedit",
			build: func(f *historyRegressionFixture) (fantasy.AgentTool, string, any) {
				return NewMultiEditTool(f.permissions, f.files, f.tracker, f.workingDir), MultiEditToolName,
					MultiEditParams{FilePath: "notes.txt", Edits: []MultiEditOperation{{NewString: "A"}}}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newHistoryRegressionFixture(t)
			service := permission.NewPermissionService(t.Context(), f.workingDir, false, nil, db.New(f.conn))
			f.permissions = service
			events := service.Subscribe(t.Context())
			tool, name, params := tc.build(f)
			input, err := json.Marshal(params)
			require.NoError(t, err)
			result := make(chan struct {
				response fantasy.ToolResponse
				err      error
			}, 1)
			go func() {
				ctx := context.WithValue(t.Context(), toolcore.SessionIDContextKey, f.sessionID)
				response, runErr := tool.Run(ctx, fantasy.ToolCall{ID: "stale-create", Name: name, Input: string(input)})
				result <- struct {
					response fantasy.ToolResponse
					err      error
				}{response, runErr}
			}()

			var permissionEvent permission.PermissionRequest
			select {
			case event := <-events:
				permissionEvent = event.Payload
			case completed := <-result:
				require.NoError(t, completed.err)
				require.FailNow(t, "tool returned before its real permission request", strings.Join(strings.Fields(completed.response.Content), " "))
			}
			path := filepath.Join(f.workingDir, "notes.txt")
			require.NoError(t, os.WriteFile(path, []byte(external), 0o600))
			service.Grant(permissionEvent)
			completed := <-result
			require.NoError(t, completed.err)
			collapsed := strings.Join(strings.Fields(completed.response.Content), " ")
			require.True(t, completed.response.IsError, collapsed)
			require.Contains(t, collapsed, "Read the current file and retry")

			disk, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, external, string(disk))
			versions, err := f.files.ListBySession(t.Context(), f.sessionID)
			require.NoError(t, err)
			require.Empty(t, versions)
		})
	}
}

// Mutation: removing write's post-permission content comparison clobbers a newly saved existing-file version.
func TestWriteRefusesContentChangedDuringPermission(t *testing.T) {
	f := newHistoryRegressionFixture(t)
	const original = "original user text"
	const external = "newer user text"
	path := filepath.Join(f.workingDir, "notes.txt")
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	service := permission.NewPermissionService(t.Context(), f.workingDir, false, nil, db.New(f.conn))
	f.permissions = service
	events := service.Subscribe(t.Context())
	tool := NewWriteTool(f.permissions, f.files, f.tracker, f.workingDir)
	input, err := json.Marshal(WriteParams{FilePath: "notes.txt", Content: "replacement user text"})
	require.NoError(t, err)
	result := make(chan struct {
		response fantasy.ToolResponse
		err      error
	}, 1)
	go func() {
		ctx := context.WithValue(t.Context(), toolcore.SessionIDContextKey, f.sessionID)
		response, runErr := tool.Run(ctx, fantasy.ToolCall{ID: "stale-write", Name: WriteToolName, Input: string(input)})
		result <- struct {
			response fantasy.ToolResponse
			err      error
		}{response, runErr}
	}()

	var permissionEvent permission.PermissionRequest
	select {
	case event := <-events:
		permissionEvent = event.Payload
	case completed := <-result:
		require.NoError(t, completed.err)
		require.FailNow(t, "tool returned before its real permission request", strings.Join(strings.Fields(completed.response.Content), " "))
	}
	require.NoError(t, os.WriteFile(path, []byte(external), 0o600))
	service.Grant(permissionEvent)
	completed := <-result
	require.NoError(t, completed.err)
	collapsed := strings.Join(strings.Fields(completed.response.Content), " ")
	require.True(t, completed.response.IsError, collapsed)
	require.Contains(t, collapsed, "file changed after permission was requested")
	disk, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, external, string(disk))
	versions, err := f.files.ListBySession(t.Context(), f.sessionID)
	require.NoError(t, err)
	require.Empty(t, versions)
}

// Mutation: moving MkdirAll back before Request leaves directories behind when permission is denied.
func TestMultiEditDeniedCreateLeavesNoDirectories(t *testing.T) {
	f := newHistoryRegressionFixture(t)
	service := permission.NewPermissionService(t.Context(), f.workingDir, false, nil, db.New(f.conn))
	f.permissions = service
	events := service.Subscribe(t.Context())
	tool := NewMultiEditTool(f.permissions, f.files, f.tracker, f.workingDir)
	input, err := json.Marshal(MultiEditParams{
		FilePath: "new/nested/note.txt",
		Edits:    []MultiEditOperation{{NewString: "A"}},
	})
	require.NoError(t, err)
	result := make(chan struct {
		response fantasy.ToolResponse
		err      error
	}, 1)
	go func() {
		ctx := context.WithValue(t.Context(), toolcore.SessionIDContextKey, f.sessionID)
		response, runErr := tool.Run(ctx, fantasy.ToolCall{ID: "denied-multiedit-create", Name: MultiEditToolName, Input: string(input)})
		result <- struct {
			response fantasy.ToolResponse
			err      error
		}{response, runErr}
	}()

	var permissionEvent permission.PermissionRequest
	select {
	case event := <-events:
		permissionEvent = event.Payload
	case completed := <-result:
		require.NoError(t, completed.err)
		require.FailNow(t, "tool returned before its real permission request", strings.Join(strings.Fields(completed.response.Content), " "))
	}
	require.NoDirExists(t, filepath.Join(f.workingDir, "new"))
	service.Deny(permissionEvent)
	completed := <-result
	require.NoError(t, completed.err)
	require.True(t, completed.response.IsError)
	require.True(t, completed.response.StopTurn)
	require.NoDirExists(t, filepath.Join(f.workingDir, "new"))
	require.NoFileExists(t, filepath.Join(f.workingDir, "new", "nested", "note.txt"))
	versions, err := f.files.ListBySession(t.Context(), f.sessionID)
	require.NoError(t, err)
	require.Empty(t, versions)
}
