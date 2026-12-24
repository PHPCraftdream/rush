package queuecmd

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/PHPCraftdream/rush/internal/serve/cmd/queue"
	coresession "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/PHPCraftdream/rush/internal/store/db/storepath"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/stretchr/testify/require"
)

// lockedBuffer is a bytes.Buffer safe to read while a command writes to it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// A reclaimed task whose session already holds the prompt must continue it.
func TestQueueRunCmdRun_ReclaimedTaskResumesWithoutPrompt(t *testing.T) {
	root := NewQueueCmd()
	queueRunCmd := queueChild(t, root, "run")
	tmp := isolateConfigEnvForTests(t)

	origCwd, err := os.Getwd()
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.Chdir(origCwd) })

	projectDir := filepath.Join(tmp, "project")
	require.NoError(t, os.MkdirAll(projectDir, 0o755))
	dataDir := filepath.Clean(filepath.Join(tmp, "datadir"))
	require.NoError(t, os.MkdirAll(dataDir, 0o755))

	ensureRootFlagStandIns(queueRunCmd, dataDir)
	if queueRunCmd.Flags().Lookup("cwd") == nil {
		queueRunCmd.Flags().StringP("cwd", "c", "", "")
	}
	require.NoError(t, queueRunCmd.Flags().Set("cwd", projectDir))
	queueRunCmd.SetContext(context.Background())

	var prompts []string
	queueTaskExecOverride = func(_ []string, _, prompt string) ([]byte, error) {
		prompts = append(prompts, prompt)
		return []byte(`{"exit_reason":"stop"}`), nil
	}
	t.Cleanup(func() { queueTaskExecOverride = nil })

	// An empty run creates and migrates the store.
	require.NoError(t, queueRunCmd.RunE(queueRunCmd, nil))

	ctx := context.Background()
	conn, err := sql.Open("sqlite", storepath.StoreV1Path(dataDir))
	require.NoError(t, err)
	q := queue.NewService(conn)
	_, err = q.Add(ctx, "resume-session", "do the thing once", "", 0, 0, 0)
	require.NoError(t, err)
	claimed, err := q.ClaimPending(ctx, 1)
	require.NoError(t, err)
	require.Len(t, claimed, 1)

	// What the killed run left behind.
	_, err = coresession.NewService(db.New(conn), conn).CreateWithID(ctx, "resume-session", "resume")
	require.NoError(t, err)
	_, err = message.NewService(db.New(conn)).Create(ctx, "resume-session", message.CreateMessageParams{
		Role:  message.User,
		Parts: []message.ContentPart{message.TextContent{Text: "do the thing once\n\nhint"}},
	})
	require.NoError(t, err)
	require.NoError(t, conn.Close())

	require.NoError(t, queueRunCmd.RunE(queueRunCmd, nil))
	require.Equal(t, []string{""}, prompts)

	waitForSQLiteHandleRelease(t, dataDir)
}
