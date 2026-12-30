package sesslive

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/PHPCraftdream/rush/internal/app"
	"github.com/PHPCraftdream/rush/internal/config"
	rushlog "github.com/PHPCraftdream/rush/internal/kit/diag/log"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdtest"
	modelatoms "github.com/PHPCraftdream/rush/internal/serve/cmd/modelctl/models/atoms"
	session "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/spf13/cobra"
)

func TestSessionsForkWritesNewIDToStdout(t *testing.T) {
	cmd := NewSessionsForkCmd(nil)
	var out bytes.Buffer
	cmd.SetOut(&out)
	writeForkResult(cmd, "source-id", "new-id", 2, 2)
	require.Equal(t, "new-id\n", out.String())
}

func TestMain(m *testing.M) {
	cmdkit.UseCommandLoadOptions(modelatoms.CommandLoadOptions)
	rushlog.Setup("", false)
	cmdtest.Main(m)
}

func countAllSessionsCLI(t *testing.T, ctx context.Context, sqlDB *sql.DB) int64 {
	t.Helper()
	var n int64
	require.NoError(t, sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions`).Scan(&n))
	return n
}

func countMsgsForSessionCLI(t *testing.T, ctx context.Context, sqlDB *sql.DB, sessionID string) int64 {
	t.Helper()
	var n int64
	require.NoError(t, sqlDB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM messages WHERE session_id = ?`, sessionID).Scan(&n))
	return n
}

// Breaking edit: return false from ForkSource.partial.
func TestSessionsForkTodoSnapshotUsesForkedState(t *testing.T) {
	for _, layout := range []string{"single", "per_tree"} {
		for _, tc := range []struct {
			name string
			at   string
			full bool
		}{
			{name: "full", full: true},
			{name: "at two", at: "2", full: true},
			{name: "at one", at: "1"},
		} {
			t.Run(layout+"/"+tc.name, func(t *testing.T) {
				var (
					mu       sync.Mutex
					requests []string
				)
				provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					body, err := io.ReadAll(r.Body)
					if err != nil {
						t.Errorf("read provider request: %v", err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					mu.Lock()
					requests = append(requests, string(body))
					mu.Unlock()
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = fmt.Fprint(w, `data: {"id":"fork-todo","object":"chat.completion.chunk","created":1,"model":"chat","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"},"finish_reason":null}]}`+"\n\n")
					_, _ = fmt.Fprint(w, `data: {"id":"fork-todo","object":"chat.completion.chunk","created":1,"model":"chat","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\n")
					_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
				}))
				t.Cleanup(provider.Close)

				root := t.TempDir()
				workDir := filepath.Join(root, "workspace")
				dataDir := filepath.Join(workDir, ".rush")
				require.NoError(t, os.MkdirAll(dataDir, 0o700))
				global := filepath.Join(root, "global")
				for key, value := range map[string]string{
					"RUSH_GLOBAL_DIR": "", "RUSH_GLOBAL_DATA": filepath.Join(global, "data"),
					"RUSH_GLOBAL_CONFIG": filepath.Join(global, "config"), "XDG_DATA_HOME": filepath.Join(global, "data"),
					"XDG_CONFIG_HOME": filepath.Join(global, "config"), "HOME": filepath.Join(root, "home"),
					"USERPROFILE": filepath.Join(root, "home"), "RUSH_PROVIDER_CACHE_ONLY": "1",
					"RUSH_HEARTBEAT_DIR": "", "RUSH_SKILLS_DIR": filepath.Join(root, "skills"),
				} {
					t.Setenv(key, value)
				}
				configJSON := fmt.Sprintf(`{"options":{"disable_default_providers":true,"store":{"layout":%q}},"providers":{"local":{"id":"local","name":"Local","type":"openai-compat","base_url":%q,"api_key":"test-only","discover_models":false,"models":[{"id":"chat","name":"chat","context_window":200000,"default_max_tokens":1000}]}},"models":{"smart":{"provider":"local","model":"chat"},"fast":{"provider":"local","model":"chat"}}}`, layout, provider.URL)
				require.NoError(t, os.WriteFile(filepath.Join(workDir, "rush.json"), []byte(configJSON), 0o600))

				newApp := func() *app.App {
					t.Helper()
					store, err := config.Init(workDir, dataDir, false)
					require.NoError(t, err)
					store.SetupAgents()
					conn, err := db.Connect(t.Context(), dataDir)
					require.NoError(t, err)
					application, err := app.New(t.Context(), conn, store, app.SkipRunQueue())
					if err != nil {
						_ = db.ReleaseConn(conn)
					}
					require.NoError(t, err)
					t.Cleanup(application.Shutdown)
					return application
				}
				application := newApp()
				ctx := t.Context()
				source, err := application.Sessions.Create(ctx, "fork todo source")
				require.NoError(t, err)
				_, err = application.Messages.Create(ctx, source.ID, message.CreateMessageParams{Role: message.User, Parts: []message.ContentPart{message.TextContent{Text: "first source message"}}})
				require.NoError(t, err)
				_, err = application.Messages.Create(ctx, source.ID, message.CreateMessageParams{Role: message.Assistant, Parts: []message.ContentPart{message.TextContent{Text: "second source message"}, message.Finish{Reason: "stop"}}})
				require.NoError(t, err)
				require.NoError(t, application.Sessions.SetTodos(ctx, source.ID, []session.Todo{{Content: "current todo marker", Status: session.TodoStatusPending}}, []string{"deleted todo marker"}))

				args := []string{source.ID}
				if tc.at != "" {
					args = []string{"--at", tc.at, source.ID}
				}
				var stdout, stderr bytes.Buffer
				cmd := NewSessionsForkCmd(func(*cobra.Command) (*app.App, error) { return application, nil })
				cmd.SetOut(&stdout)
				cmd.SetErr(&stderr)
				cmd.SetArgs(args)
				require.NoError(t, cmd.ExecuteContext(ctx))
				forkID := strings.TrimSpace(stdout.String())
				require.NotEmpty(t, forkID)

				trees, err := filepath.Glob(filepath.Join(dataDir, "trees", "*", "tree.db"))
				require.NoError(t, err)
				if layout == "per_tree" {
					require.Len(t, trees, 2, "source and fork must have databases of their own")
				} else {
					require.Empty(t, trees)
				}

				runApp := newApp()
				forked, err := runApp.Sessions.Get(ctx, forkID)
				require.NoError(t, err)
				messageCount, err := runApp.Messages.Count(ctx, forkID)
				require.NoError(t, err)
				_, err = runApp.ExecuteRun(ctx, app.RunRequest{Prompt: "inspect the inherited todo state", ContinueSessionID: forkID, Mode: app.RunModeJSON, Stdout: io.Discard, Stderr: io.Discard, HideSpinner: true})
				require.NoError(t, err)
				mu.Lock()
				gotRequests := append([]string(nil), requests...)
				mu.Unlock()
				require.NotEmpty(t, gotRequests, "the real app must issue a provider request")
				firstRequest := gotRequests[0]
				require.Contains(t, firstRequest, "inspect the inherited todo state")
				require.Contains(t, firstRequest, "first source message")
				if tc.full {
					require.Contains(t, firstRequest, "second source message")
					require.Contains(t, firstRequest, "current todo marker")
				} else {
					require.NotContains(t, firstRequest, "second source message")
					require.NotContains(t, firstRequest, "current todo marker")
				}
				require.NotContains(t, firstRequest, "deleted todo marker")

				if tc.full {
					require.EqualValues(t, 2, messageCount)
					require.Equal(t, []string{"deleted todo marker"}, forked.DeletedTodos)
					require.Equal(t, []session.Todo{{Content: "current todo marker", Status: session.TodoStatusPending}}, forked.Todos)
				} else {
					require.EqualValues(t, 1, messageCount)
					require.Empty(t, forked.DeletedTodos)
					require.Empty(t, forked.Todos)
				}
				cliStderr := strings.Join(strings.Fields(stderr.String()), " ")
				if tc.full {
					require.NotContains(t, cliStderr, "empty todo list")
				} else {
					require.Contains(t, cliStderr, "empty todo list")
				}
			})
		}
	}
}

// TestForkSessionCLI_HappyPath verifies the CLI fork path (forkSessionCLI,
// invoked by `rush sessions fork`) clones the source session's models,
// system prompt, reasoning effort, and todos, and every message into a new
// session, and honors the CLI-specific --session / --title / --child knobs
// on top of the shared session.Service.ForkSessionTx.
func TestForkSessionCLI_HappyPath(t *testing.T) {
	t.Parallel()
	conn, q := cmdtest.NewTestDB(t)
	s := session.NewService(q, conn)
	ctx := context.Background()

	src, err := s.Create(ctx, "source")
	require.NoError(t, err)
	require.NoError(t, s.UpdateModels(ctx, src.ID, &session.ModelSlotUpdate{Provider: "provL", Model: "modelL"}, &session.ModelSlotUpdate{Provider: "provS", Model: "modelS"}))
	require.NoError(t, s.UpdateReasoningEffort(ctx, src.ID, "high", "low"))
	require.NoError(t, s.UpdateSystemPrompt(ctx, src.ID, "be careful"))
	require.NoError(t, s.SetTodos(ctx, src.ID, []session.Todo{{Content: "do thing", Status: session.TodoStatusPending}}, nil))

	seedRoles := []string{"user", "assistant", "user"}
	for i, role := range seedRoles {
		_, err := conn.ExecContext(ctx,
			`INSERT INTO messages (id, session_id, role, parts, created_at, updated_at) VALUES (?, ?, ?, '[]', ?, ?)`,
			uuid.NewString(), src.ID, role, 100+i, 100+i)
		require.NoError(t, err)
	}

	fork, count, err := forkSessionCLI(ctx, s, src.ID, forkOptions{
		newID:   "custom-fork-id",
		title:   "My Fork",
		asChild: true,
	})
	require.NoError(t, err)
	require.Equal(t, "custom-fork-id", fork.ID)
	require.EqualValues(t, 3, count)

	got, err := s.Get(ctx, fork.ID)
	require.NoError(t, err)
	require.Equal(t, "My Fork", got.Title)
	require.Equal(t, src.ID, got.ParentSessionID)
	require.Equal(t, "provL", got.SmartModelProvider)
	require.Equal(t, "modelS", got.FastModelID)
	require.Equal(t, "high", got.SmartModelReasoningEffort)
	require.Equal(t, "low", got.FastModelReasoningEffort)
	require.Equal(t, "be careful", got.SystemPrompt)
	require.Len(t, got.Todos, 1)
	require.Equal(t, "do thing", got.Todos[0].Content)

	require.EqualValues(t, 3, countMsgsForSessionCLI(t, ctx, conn, fork.ID))
}

// TestForkSessionCLI_AtTruncation verifies --at N copies only the first N
// messages (1-indexed).
func TestForkSessionCLI_AtTruncation(t *testing.T) {
	t.Parallel()
	conn, q := cmdtest.NewTestDB(t)
	s := session.NewService(q, conn)
	ctx := context.Background()

	src, err := s.Create(ctx, "source")
	require.NoError(t, err)
	for i, role := range []string{"user", "assistant", "user", "assistant"} {
		_, err := conn.ExecContext(ctx,
			`INSERT INTO messages (id, session_id, role, parts, created_at, updated_at) VALUES (?, ?, ?, '[]', ?, ?)`,
			uuid.NewString(), src.ID, role, 100+i, 100+i)
		require.NoError(t, err)
	}

	fork, count, err := forkSessionCLI(ctx, s, src.ID, forkOptions{atN: 2})
	require.NoError(t, err)
	require.EqualValues(t, 2, count)
	require.EqualValues(t, 2, countMsgsForSessionCLI(t, ctx, conn, fork.ID))
}

// TestForkSessionCLI_AtOutOfRange verifies an out-of-range --at value is
// rejected before any DB row is written.
func TestForkSessionCLI_AtOutOfRange(t *testing.T) {
	t.Parallel()
	conn, q := cmdtest.NewTestDB(t)
	s := session.NewService(q, conn)
	ctx := context.Background()

	src, err := s.Create(ctx, "source")
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx,
		`INSERT INTO messages (id, session_id, role, parts, created_at, updated_at) VALUES (?, ?, 'user', '[]', 100, 100)`,
		uuid.NewString(), src.ID)
	require.NoError(t, err)

	before := countAllSessionsCLI(t, ctx, conn)

	_, _, err = forkSessionCLI(ctx, s, src.ID, forkOptions{atN: 5})
	require.Error(t, err)
	require.Contains(t, err.Error(), "out of range")

	require.Equal(t, before, countAllSessionsCLI(t, ctx, conn), "no session row should be created on validation failure")
}

// TestForkSessionCLI_EmptySourceNoAt verifies forking a source session with
// zero messages succeeds when --at is left unset (0): the range check must
// be skipped rather than resolving atN to 0 and rejecting it as "out of
// range (1..0)" — a legitimate empty-source fork should not fail with an
// error implying the user passed an invalid --at flag they never set.
func TestForkSessionCLI_EmptySourceNoAt(t *testing.T) {
	t.Parallel()
	conn, q := cmdtest.NewTestDB(t)
	s := session.NewService(q, conn)
	ctx := context.Background()

	src, err := s.Create(ctx, "source")
	require.NoError(t, err)
	require.Zero(t, countMsgsForSessionCLI(t, ctx, conn, src.ID))

	fork, count, err := forkSessionCLI(ctx, s, src.ID, forkOptions{})
	require.NoError(t, err)
	require.Zero(t, count)

	got, err := s.Get(ctx, fork.ID)
	require.NoError(t, err)
	require.Equal(t, "source fork", got.Title)
}

// TestForkSessionCLI_MidwayFailureRollsBack arms a SQLite trigger that aborts
// the copy of a sentinel-role message placed AFTER two normal messages, then
// asserts the ENTIRE fork (new session row + every copied message) is rolled
// back and the caller receives the error — no partial fork survives. This is
// the CLI-path counterpart to session.TestForkSession_MidwayFailureRollsBack,
// confirming forkSessionCLI's shared ForkSessionTx transaction wrapping is
// equally atomic.
func TestForkSessionCLI_MidwayFailureRollsBack(t *testing.T) {
	t.Parallel()
	conn, q := cmdtest.NewTestDB(t)
	s := session.NewService(q, conn)
	ctx := context.Background()

	src, err := s.Create(ctx, "source")
	require.NoError(t, err)

	// Two normal messages (copied first), then a sentinel message whose role
	// trips the trigger. created_at orders ListMessagesBySession so the
	// sentinel is reached only after the normal copies succeed.
	for i, role := range []string{"user", "assistant", "TRIPWIRE"} {
		_, err := conn.ExecContext(ctx,
			`INSERT INTO messages (id, session_id, role, parts, created_at, updated_at) VALUES (?, ?, ?, '[]', ?, ?)`,
			uuid.NewString(), src.ID, role, 100+i, 100+i)
		require.NoError(t, err)
	}

	// Arm the tripwire AFTER seeding the source so seeding is not aborted.
	// The BEFORE INSERT trigger fires (and aborts) only when forkSessionCLI
	// copies the TRIPWIRE message.
	_, err = conn.ExecContext(ctx, `
		CREATE TRIGGER cli_tripwire_before_insert
		BEFORE INSERT ON messages
		WHEN new.role = 'TRIPWIRE'
		BEGIN
			SELECT RAISE(ABORT, 'injected midway CLI copy failure');
		END`)
	require.NoError(t, err)

	beforeSessions := countAllSessionsCLI(t, ctx, conn)
	beforeSrcMsgs := countMsgsForSessionCLI(t, ctx, conn, src.ID)

	_, _, err = forkSessionCLI(ctx, s, src.ID, forkOptions{newID: "should-not-survive"})
	require.Error(t, err, "midway copy failure must surface as an error to the caller")

	// No new session row leaked from the aborted transaction.
	require.Equal(t, beforeSessions, countAllSessionsCLI(t, ctx, conn),
		"the forked session row must be rolled back along with its messages")

	// The explicit "should-not-survive" ID must not exist at all.
	_, getErr := s.Get(ctx, "should-not-survive")
	require.Error(t, getErr, "the partially-forked session must not be visible")

	// Source session untouched.
	require.Equal(t, beforeSrcMsgs, countMsgsForSessionCLI(t, ctx, conn, src.ID))
}
