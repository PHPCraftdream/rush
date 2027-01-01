package sessscan

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/PHPCraftdream/rush/internal/app"
	"github.com/PHPCraftdream/rush/internal/kit/sys/gitcmd"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdtest"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

func TestExtractFilePathsPreservesEscapedQuotesAndWindowsSeparators(t *testing.T) {
	input := `{"file_path":"C:\\work\\a\"b.go"}`
	require.Equal(t, []string{`C:\work\a"b.go`}, ExtractFilePaths("edit", input))
}

// Run from a git hook of another repository, `sessions diff` must still report
// the status of the files in its own checkout.
func TestSessionsDiffIgnoresGitHookEnv(t *testing.T) {
	a, workDir, dataDir := isolatedListEnvWithConfiguredDataDir(t)
	ctx := context.Background()
	commitFile := func(dir, name string) {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("original\n"), 0o644))
		for _, args := range [][]string{
			{"init", "-q"},
			{"config", "core.autocrlf", "false"},
			{"config", "user.email", "test@example.com"},
			{"config", "user.name", "test"},
			{"add", name},
			{"commit", "-q", "-m", "init"},
		} {
			_, err := gitcmd.In(ctx, dir, args...)
			require.NoError(t, err)
		}
	}
	other := t.TempDir()
	commitFile(other, "theirs.txt")
	commitFile(workDir, "mine.txt")
	require.NoError(t, os.WriteFile(filepath.Join(workDir, "mine.txt"), []byte("changed\n"), 0o644))

	sess, err := a.Sessions.CreateWithID(ctx, "diff-hook-env", "diff hook env")
	require.NoError(t, err)
	_, err = a.Messages.Create(ctx, sess.ID, message.CreateMessageParams{
		Role: message.Assistant,
		Parts: []message.ContentPart{message.ToolCall{
			ID: "c1", Name: "write", Input: `{"file_path":"mine.txt"}`,
		}},
	})
	require.NoError(t, err)
	// The command builds its own App; release the seed App first.
	a.Shutdown()

	diff := NewSessionsDiffCmd(cmdkit.SetupApp)
	for _, name := range []string{"data-dir", "cwd"} {
		if diff.Flags().Lookup(name) == nil {
			diff.Flags().String(name, "", "")
		}
	}
	if diff.Flags().Lookup("debug") == nil {
		diff.Flags().Bool("debug", false, "")
	}
	require.NoError(t, diff.Flags().Set("data-dir", dataDir))
	require.NoError(t, diff.Flags().Set("json", "true"))
	diff.SetContext(ctx)

	t.Setenv("GIT_DIR", filepath.Join(other, ".git"))
	t.Setenv("GIT_WORK_TREE", other)
	t.Setenv("GIT_INDEX_FILE", filepath.Join(other, ".git", "index"))

	out := cmdtest.CaptureStdout(t, func() {
		require.NoError(t, diff.RunE(diff, []string{sess.ID}))
	})

	var got diffOutput
	require.NoError(t, json.Unmarshal([]byte(out), &got), out)
	require.Equal(t, []diffFile{{Path: "mine.txt", Status: "M"}}, got.Files)
}

func TestExtractFilePathsRecognizesFileWriterSchemas(t *testing.T) {
	// Revert: remove fs_replace from fileWritingTools.
	cases := []struct {
		name  string
		input string
		paths []string
	}{
		{"edit", `{"file_path":"edit.txt"}`, []string{"edit.txt"}},
		{"write", `{"file_path":"write.txt"}`, []string{"write.txt"}},
		{"multiedit", `{"file_path":"multi.txt","edits":[{"old_string":"a","new_string":"b"}]}`, []string{"multi.txt"}},
		{"create", `{"file_path":"historical.txt"}`, []string{"historical.txt"}},
		{"download", `{"url":"https://example.invalid/file","file_path":"download.txt"}`, []string{"download.txt"}},
		{"fs_write", `{"items":[{"path":"write-a.txt","content":"a"},{"path":"write-b.txt","content":"b"}]}`, []string{"write-a.txt", "write-b.txt"}},
		{"fs_write_lines", `{"items":[{"path":"lines.txt","start_line":1,"end_line":1,"content":"a"}]}`, []string{"lines.txt"}},
		{"fs_replace", `{"items":[{"path":"replace.txt","old_string":"a","new_string":"b"}]}`, []string{"replace.txt"}},
		{"fs_delete", `{"items":[{"path":"delete-a.txt"}]}`, []string{"delete-a.txt"}},
		{"delete_files", `{"paths":["delete-b.txt"]}`, []string{"delete-b.txt"}},
		{"view", `{"file_path":"read-only.txt"}`, nil},
		{"unknown", `{"file_path":"unknown.txt"}`, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.paths, ExtractFilePaths(tc.name, tc.input))
		})
	}

	a, _, dataDir := newGrepCommandApp(t)
	sess, err := a.Sessions.CreateWithID(context.Background(), "diff-writer-schemas", "writer schema coverage")
	require.NoError(t, err)
	var want []string
	for i, tc := range cases {
		_, err := a.Messages.Create(context.Background(), sess.ID, message.CreateMessageParams{
			Role: message.Assistant,
			Parts: []message.ContentPart{message.ToolCall{
				ID: fmt.Sprintf("writer-%d", i), Name: tc.name, Input: tc.input,
			}},
		})
		require.NoError(t, err)
		want = append(want, tc.paths...)
	}
	sort.Strings(want)
	a.Shutdown()

	cmd := NewSessionsDiffCmd(cmdkit.SetupApp)
	ensureDiffRootFlags(t, cmd, dataDir)
	require.NoError(t, cmd.Flags().Set("json", "true"))
	var runErr error
	out, _ := cmdtest.CaptureStdoutAndStderr(t, func() { runErr = cmd.RunE(cmd, []string{sess.ID}) })
	require.NoError(t, runErr)
	var got diffOutput
	require.NoError(t, json.Unmarshal([]byte(out), &got), out)
	paths := make([]string, len(got.Files))
	for i, file := range got.Files {
		paths[i] = file.Path
	}
	require.Equal(t, want, paths)
}

func TestSessionsDiffMultieditUsesRootFilePath(t *testing.T) {
	// Revert: ignore multiedit root file_path.
	a, _, dataDir := newGrepCommandApp(t)
	sess, err := a.Sessions.CreateWithID(context.Background(), "diff-multiedit-root", "multiedit root path")
	require.NoError(t, err)
	_, err = a.Messages.Create(context.Background(), sess.ID, message.CreateMessageParams{
		Role: message.Assistant,
		Parts: []message.ContentPart{message.ToolCall{
			ID: "multi-1", Name: "multiedit",
			Input: `{"file_path":"note.txt","edits":[{"old_string":"old","new_string":"new"}]}`,
		}},
	})
	require.NoError(t, err)
	a.Shutdown()

	cmd := NewSessionsDiffCmd(cmdkit.SetupApp)
	ensureDiffRootFlags(t, cmd, dataDir)
	require.NoError(t, cmd.Flags().Set("json", "true"))
	var runErr error
	out, _ := cmdtest.CaptureStdoutAndStderr(t, func() { runErr = cmd.RunE(cmd, []string{sess.ID}) })
	require.NoError(t, runErr)
	var got diffOutput
	require.NoError(t, json.Unmarshal([]byte(out), &got), out)
	require.Equal(t, []diffFile{{Path: "note.txt"}}, got.Files)
}

func ensureDiffRootFlags(t *testing.T, cmd *cobra.Command, dataDir string) {
	t.Helper()
	for _, name := range []string{"data-dir", "cwd"} {
		if cmd.Flags().Lookup(name) == nil {
			cmd.Flags().String(name, "", "")
		}
	}
	if cmd.Flags().Lookup("debug") == nil {
		cmd.Flags().Bool("debug", false, "")
	}
	require.NoError(t, cmd.Flags().Set("data-dir", dataDir))
	require.NoError(t, cmd.Flags().Set("cwd", ""))
	cmd.SetContext(context.Background())
}

func newGrepCommandApp(t *testing.T) (*app.App, string, string) {
	t.Helper()
	global := cmdtest.IsolateConfigEnvForTests(t)
	workDir := filepath.Join(global, "grep-workspace")
	dataDir := filepath.Join(global, "grep-data")
	require.NoError(t, os.MkdirAll(workDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(workDir, "rush.json"), []byte(`{"options":{"store":{"layout":"single"}}}`), 0o600))
	orig, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(workDir))
	t.Cleanup(func() { _ = os.Chdir(orig) })

	cmd := NewSessionsGrepCmd(cmdkit.SetupApp)
	ensureGrepRootFlags(t, cmd, workDir, dataDir)
	a, err := cmdkit.SetupApp(cmd)
	require.NoError(t, err)
	t.Cleanup(a.Shutdown)
	require.Equal(t, dataDir, a.Config().Options.DataDirectory)
	require.Equal(t, "single", a.Config().Options.Store.EffectiveLayout())
	return a, workDir, dataDir
}

func ensureGrepRootFlags(t *testing.T, cmd *cobra.Command, cwd, dataDir string) {
	t.Helper()
	for _, name := range []string{"data-dir", "cwd"} {
		if cmd.Flags().Lookup(name) == nil {
			cmd.Flags().String(name, "", "")
		}
	}
	if cmd.Flags().Lookup("debug") == nil {
		cmd.Flags().Bool("debug", false, "")
	}
	require.NoError(t, cmd.Flags().Set("cwd", cwd))
	require.NoError(t, cmd.Flags().Set("data-dir", dataDir))
	cmd.SetContext(context.Background())
}

func addBrokenGrepSession(t *testing.T, a *app.App, id string) {
	t.Helper()
	ctx := context.Background()
	sess, err := a.Sessions.CreateWithID(ctx, id, "broken grep session")
	require.NoError(t, err)
	good, err := a.Messages.Create(ctx, sess.ID, message.CreateMessageParams{
		Role: message.User, Parts: []message.ContentPart{message.TextContent{Text: "MARK76 must not be hidden"}},
	})
	require.NoError(t, err)
	bad, err := a.Messages.Create(ctx, sess.ID, message.CreateMessageParams{Role: message.User})
	require.NoError(t, err)
	_, err = a.DB().ExecContext(ctx, `UPDATE messages SET parts = '[1]' WHERE id = ?`, bad.ID)
	require.NoError(t, err)
	require.NotEmpty(t, good.ID)
}

func runGrepCommand(t *testing.T, cwd, dataDir, pattern string, configure func(*cobra.Command)) (string, string, error) {
	t.Helper()
	cmd := NewSessionsGrepCmd(cmdkit.SetupApp)
	ensureGrepRootFlags(t, cmd, cwd, dataDir)
	if configure != nil {
		configure(cmd)
	}
	var runErr error
	stdout, stderr := cmdtest.CaptureStdoutAndStderr(t, func() { runErr = cmd.RunE(cmd, []string{pattern}) })
	return stdout, stderr, runErr
}

func TestSessionsGrepSessionUnreadableReturnsError(t *testing.T) {
	// Revert: return nil when reading a selected session fails.
	a, cwd, dataDir := newGrepCommandApp(t)
	addBrokenGrepSession(t, a, "grep-broken-selected")
	a.Shutdown()

	stdout, stderr, err := runGrepCommand(t, cwd, dataDir, "MARK76", func(cmd *cobra.Command) {
		require.NoError(t, cmd.Flags().Set("session", "grep-broken-selected"))
	})
	require.Error(t, err)
	require.Contains(t, strings.Join(strings.Fields(err.Error()), " "), "session grep-broken-selected is unreadable: failed to read messages")
	require.Empty(t, stdout)
	require.Empty(t, stderr)
}

func TestSessionsGrepUnreadableSessionWarnsOnStderrWithJSON(t *testing.T) {
	// Revert: remove the stderr warning written for each unreadable session.
	a, cwd, dataDir := newGrepCommandApp(t)
	addBrokenGrepSession(t, a, "grep-broken-all")
	addBrokenGrepSession(t, a, "grep-broken-all-second")
	good, err := a.Sessions.CreateWithID(context.Background(), "grep-readable-all", "readable grep session")
	require.NoError(t, err)
	_, err = a.Messages.Create(context.Background(), good.ID, message.CreateMessageParams{
		Role: message.User, Parts: []message.ContentPart{message.TextContent{Text: "MARK76 visible result"}},
	})
	require.NoError(t, err)
	a.Shutdown()

	stdout, stderr, runErr := runGrepCommand(t, cwd, dataDir, "MARK76", func(cmd *cobra.Command) {
		require.NoError(t, cmd.Flags().Set("json", "true"))
	})
	require.NoError(t, runErr)
	require.Equal(t, 1, len(strings.Split(strings.TrimSpace(stdout), "\n")), stdout)
	var row grepMatch
	require.NoError(t, json.Unmarshal([]byte(strings.TrimSpace(stdout)), &row), stdout)
	require.Equal(t, "grep-readable-all", row.SessionID)
	require.Contains(t, strings.Join(strings.Fields(stderr), " "), "warning: session grep-broken-all is unreadable; grep results are incomplete:")
	require.Contains(t, strings.Join(strings.Fields(stderr), " "), "warning: session grep-broken-all-second is unreadable; grep results are incomplete:")
	require.Equal(t, 2, strings.Count(stderr, "warning: session "))
	require.Contains(t, strings.Join(strings.Fields(stderr), " "), "cannot unmarshal number")
}
