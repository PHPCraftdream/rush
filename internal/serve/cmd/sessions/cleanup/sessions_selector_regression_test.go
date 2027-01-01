package sessclean

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/app"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdtest"
	sesslocks "github.com/PHPCraftdream/rush/internal/serve/cmd/sessions/live/locks"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/sessions/sessobs"
	"github.com/PHPCraftdream/rush/internal/session/proc/sessionlock"
	coresession "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/session/service/routed"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/PHPCraftdream/rush/internal/store/db/migrater"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

func newDeleteSelectorCLI(t *testing.T) (*cobra.Command, *app.App, string) {
	t.Helper()
	base := cmdtest.IsolateConfigEnvForTests(t)
	dataDir := filepath.Join(base, "sessions-selector-data")
	cmd := NewSessionsDeleteCmd(cmdkit.SetupApp)
	ensureRootFlagStandIns(cmd, dataDir)
	if cmd.Flags().Lookup("cwd") == nil {
		cmd.Flags().String("cwd", "", "")
	}
	cmd.SetContext(t.Context())
	a, err := cmdkit.SetupApp(cmd)
	require.NoError(t, err)
	require.Equal(t, dataDir, a.Config().Options.DataDirectory)
	require.Equal(t, "per_tree", a.Config().Options.Store.EffectiveLayout(), "selector fixture must use the real per-tree layout")
	commandDataDir, err := cmd.Flags().GetString("data-dir")
	require.NoError(t, err)
	require.Equal(t, dataDir, commandDataDir, "selector command must target the seeded fixture")
	t.Cleanup(func() {
		a.Shutdown()
		_ = db.Release(dataDir)
	})
	return cmd, a, dataDir
}

func seedSelectorMessage(t *testing.T, a *app.App, id, text string) {
	t.Helper()
	_, err := a.Messages.Create(t.Context(), id, message.CreateMessageParams{
		Role:  message.User,
		Parts: []message.ContentPart{message.TextContent{Text: text}},
	})
	require.NoError(t, err)
}

// Breaking one-line change: remove the whitespace-only selector guard in the shared resolver.
func TestSessionsDeleteRejectsWhitespaceSelector(t *testing.T) {
	for _, tc := range []struct {
		name     string
		selector string
	}{
		{name: "literal empty", selector: ""},
		{name: "whitespace", selector: " \t\n "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd, seed, dataDir := newDeleteSelectorCLI(t)
			sess, err := seed.Sessions.CreateWithID(t.Context(), "selector-empty-session", "kept session")
			require.NoError(t, err)
			seedSelectorMessage(t, seed, sess.ID, "keep this history")
			seed.Shutdown()
			require.NoError(t, db.Release(dataDir))

			cmd.SetArgs([]string{tc.selector})
			var runErr error
			_, stderr := cmdtest.CaptureStdoutAndStderr(t, func() { runErr = cmd.Execute() })
			require.ErrorContains(t, runErr, "session ID is empty")

			obs, err := sessobs.Open(context.Background(), dataDir)
			require.NoError(t, err)
			defer obs.Close()
			persisted, err := obs.App.Sessions.Get(context.Background(), sess.ID)
			require.NoError(t, err)
			require.Equal(t, sess.ID, persisted.ID, "invalid selector must not delete the session through the API")
			rows, err := obs.App.Messages.List(context.Background(), sess.ID)
			require.NoError(t, err)
			require.Len(t, rows, 1)
			require.Equal(t, "keep this history", rows[0].FullText())
			require.Contains(t, strings.Join(strings.Fields(stderr), " "), "session ID is empty")
		})
	}
}

// Breaking one-line change: allow prefix matching when a list is incomplete.
func TestSessionsDeleteRejectsPrefixFromIncompleteList(t *testing.T) {
	cmd, seed, dataDir := newDeleteSelectorCLI(t)
	first, err := seed.Sessions.CreateWithID(t.Context(), "selector-damaged-tree-root", "damaged root")
	require.NoError(t, err)
	firstHash := coresession.HashID(first.ID)
	secondID := ""
	for i := 0; ; i++ {
		candidate := fmt.Sprintf("selector-visible-root-%d", i)
		if coresession.HashID(candidate)[0] == firstHash[0] {
			secondID = candidate
			break
		}
	}
	second, err := seed.Sessions.CreateWithID(t.Context(), secondID, "visible root")
	require.NoError(t, err)
	seedSelectorMessage(t, seed, first.ID, "damaged tree history")
	seedSelectorMessage(t, seed, second.ID, "visible root history")
	treeID, err := seed.Sessions.(*routed.Service).Trees().Resolve(t.Context(), first.ID)
	require.NoError(t, err)
	require.Equal(t, "per_tree", seed.Config().Options.Store.EffectiveLayout(), "damaged-tree fixture must use a real per-tree layout")
	commandDataDir, err := cmd.Flags().GetString("data-dir")
	require.NoError(t, err)
	require.Equal(t, dataDir, commandDataDir, "selector command must target the seeded fixture")
	seed.Shutdown()
	require.NoError(t, db.Release(dataDir))

	registry, err := migrater.OpenWriter(t.Context(), filepath.Join(dataDir, "trees", "tree_registry.db"))
	require.NoError(t, err)
	_, err = registry.ExecContext(t.Context(), `INSERT INTO tree_dirty(tree_id, writer_id) VALUES(?, 'selector-regression-other-writer')`, treeID)
	require.NoError(t, err)
	require.NoError(t, registry.Close())

	treeHash := sha256.Sum256([]byte(treeID))
	treeDB := filepath.Join(dataDir, "trees", hex.EncodeToString(treeHash[:16]), "tree.db")
	require.NoError(t, os.WriteFile(treeDB, []byte("not a database, whatever opens it"), 0o600))

	cmd.SetArgs([]string{firstHash[:1]})
	var runErr error
	_, stderr := cmdtest.CaptureStdoutAndStderr(t, func() { runErr = cmd.Execute() })
	require.Error(t, runErr)
	require.Contains(t, runErr.Error(), "incomplete")
	require.Contains(t, strings.Join(strings.Fields(stderr), " "), "incomplete")

	obs, err := sessobs.Open(context.Background(), dataDir)
	require.NoError(t, err)
	defer obs.Close()
	persisted, err := obs.App.Sessions.Get(context.Background(), second.ID)
	require.NoError(t, err)
	require.Equal(t, second.ID, persisted.ID, "incomplete-list selector must not delete the visible session through the API")
	rows, err := obs.App.Messages.List(context.Background(), second.ID)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "visible root history", rows[0].FullText())

	// Breaking one-line change: resolve with ResolveSessionID for --prune too.
	lockFile := sessionlock.SessionLockPath(dataDir, second.ID)
	require.NoError(t, os.MkdirAll(filepath.Dir(lockFile), 0o700))
	require.NoError(t, os.WriteFile(lockFile, []byte("{}"), 0o600))
	old := time.Now().Add(-48 * time.Hour)
	require.NoError(t, os.Chtimes(lockFile, old, old))
	prune := sesslocks.NewSessionsLocksCmd(cmdkit.SetupApp)
	ensureRootFlagStandIns(prune, dataDir)
	if prune.Flags().Lookup("cwd") == nil {
		prune.Flags().String("cwd", "", "")
	}
	prune.SetContext(t.Context())
	prune.SetArgs([]string{firstHash[:1], "--prune"})
	cmdtest.CaptureStdoutAndStderr(t, func() { _ = prune.Execute() })
	require.FileExists(t, lockFile, "a prefix over an incomplete list must not choose a lock to remove")
}
