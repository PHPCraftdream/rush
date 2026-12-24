package treee2etest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/serve/cmd/sessions/sesskit"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/sessions/sessobs"
	coresession "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/db/migrater"
	"github.com/PHPCraftdream/rush/internal/store/treestore"
	"github.com/stretchr/testify/require"
)

// output runs rush and returns both streams.
func (f *fixture) output(t *testing.T, args ...string) (string, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd, stdout, stderr := f.command(t, ctx, args...)
	require.NoError(t, cmd.Run(), "stdout: %s\nstderr: %s", stdout, stderr)
	return stdout.String(), stderr.String()
}

// breakTree overwrites the tree database of a root session with garbage.
func (f *fixture) breakTree(t *testing.T, session string) {
	t.Helper()
	ctx := context.Background()
	store, err := treestore.New(ctx, f.data, 1)
	require.NoError(t, err)
	treeID, err := store.Resolve(ctx, session)
	require.NoError(t, err)
	require.NoError(t, store.Close())
	sum := sha256.Sum256([]byte(treeID))
	path := filepath.Join(f.data, "trees", hex.EncodeToString(sum[:16]), "tree.db")
	_, err = os.Stat(path)
	require.NoError(t, err)
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.Remove(path + suffix); err != nil {
			require.ErrorIs(t, err, os.ErrNotExist)
		}
	}
	require.NoError(t, os.WriteFile(path, []byte(strings.Repeat("not a database ", 512)), 0o600))
}

// markTree records a writer that died without summarizing the tree, so readers
// have to open it.
func (f *fixture) markTree(t *testing.T, session string) {
	t.Helper()
	ctx := context.Background()
	store, err := treestore.New(ctx, f.data, 1)
	require.NoError(t, err)
	treeID, err := store.Resolve(ctx, session)
	require.NoError(t, err)
	require.NoError(t, store.Close())
	registry, err := migrater.OpenWriter(ctx, filepath.Join(f.data, "trees", "tree_registry.db"))
	require.NoError(t, err)
	_, err = registry.ExecContext(ctx, `INSERT INTO tree_dirty(tree_id, writer_id) VALUES(?, 'killed')`, treeID)
	require.NoError(t, errors.Join(err, registry.Close()))
}

// Calm trees are listed from the registry. Fails if: routed.List opens every
// tree again (the broken one is dropped with a warning); GetLast takes the
// root's updated_at instead of the summary's active_at, or a failed open leaves
// its mark (--continue picks or reads the broken tree).
func TestListAndContinueReadSummaries(t *testing.T) {
	f := newFixture(t)
	path := filepath.Join(f.cwd, "rush.json")
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	priced := strings.ReplaceAll(string(raw), `"default_max_tokens":1000`, `"default_max_tokens":1000,"cost_per_1m_in":1000000`)
	require.NoError(t, os.WriteFile(path, []byte(priced), 0o600))
	f.model.scripts["deleg"] = []step{func([]string) toolCall {
		return toolCall{"agent", map[string]any{"prompt": "CALL-kid"}}
	}}
	// updated_at has one second resolution.
	f.run(t, "busy-child", "CALL-deleg")
	time.Sleep(1100 * time.Millisecond)
	f.run(t, "busy-root", "CALL-deleg")
	time.Sleep(1100 * time.Millisecond)

	type node struct {
		ID       string  `json:"id"`
		Title    string  `json:"title"`
		Cost     float64 `json:"cost"`
		Children []struct {
			ID   string  `json:"id"`
			Cost float64 `json:"cost"`
		} `json:"children"`
	}
	trees := map[string]node{}
	for _, id := range []string{"busy-child", "busy-root"} {
		root := decode[node](t, f.rush(t, "sessions", "tree", id, "--json"))
		require.Len(t, root.Children, 1)
		require.Positive(t, root.Children[0].Cost)
		trees[id] = root
	}
	// Touches only the child's row: its root becomes the most recently active.
	f.rush(t, "sessions", "reset", trees["busy-child"].Children[0].ID)
	f.breakTree(t, "busy-root")

	type item struct {
		ID        string  `json:"id"`
		Title     string  `json:"title"`
		UpdatedAt int64   `json:"updated_at"`
		Cost      float64 `json:"cost_usd"`
	}
	stdout, stderr := f.output(t, "sessions", "list", "--json")
	require.NotContains(t, stderr, "the list is incomplete")
	var listed []item
	for _, line := range strings.Split(strings.TrimSpace(stdout), "\n") {
		listed = append(listed, decode[item](t, line))
	}
	require.Len(t, listed, 2)
	require.Equal(t, "busy-child", listed[0].ID)
	require.Greater(t, listed[1].UpdatedAt, listed[0].UpdatedAt, "only the child is newer")
	for _, got := range listed {
		want := trees[got.ID]
		require.Equal(t, want.Title, got.Title)
		require.InDelta(t, want.Cost+want.Children[0].Cost, got.Cost, 1e-9)
	}

	f.rush(t, "run", "--role", "smart", "--json", "--continue", "--timeout", "45s", "CALL-plain CONTINUED")
	f.inTree(t, "busy-child", func(count func(string) int) {
		require.Positive(t, count(`SELECT COUNT(*) FROM messages WHERE session_id = 'busy-child' AND parts LIKE '%CONTINUED%'`))
	})
}

// mixedStore makes a shared session "s", a tree session "t" with a child, a tree
// session "w" with a written file, and a tree session "gone" that is then broken.
func mixedStore(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t)
	f.model.scripts["deleg"] = []step{func([]string) toolCall {
		return toolCall{"agent", map[string]any{"prompt": "CALL-kid"}}
	}}
	f.model.tools["write"] = toolCall{"write", map[string]any{"file_path": "note.txt", "content": "alpha\n"}}

	f.runShared(t, "s", "CALL-plain needle-shared")
	f.run(t, "t", "CALL-deleg needle-tree")
	// A smart run with a worker configured is not offered write.
	f.rush(t, "run", "--role", "worker", "--json", "--session", "w", "--timeout", "45s", "CALL-write")
	f.run(t, "gone", "CALL-plain needle-gone")
	f.breakTree(t, "gone")
	f.markTree(t, "gone")
	return f
}

// Shared and tree sessions are read together past a broken tree. Each step fails
// if: grep or tree drops sesskit.TolerateUnreadable; routed ListAll lists tree
// roots only; ResolveSessionID returns the unreadable error (diff, locks,
// watch); stemIDsForLocks ignores the partial list without a warning.
func TestSessionViewsReadSharedAndTreeSessions(t *testing.T) {
	f := mixedStore(t)
	hash := coresession.HashID("t")

	stdout, stderr := f.output(t, "sessions", "grep", "needle")
	require.Contains(t, stdout, "needle-shared")
	require.Contains(t, stdout, "needle-tree")
	require.Contains(t, stderr, "gone cannot be read")

	stdout, stderr = f.output(t, "sessions", "tree", "--json")
	require.Contains(t, stdout, `"id":"s"`)
	require.Contains(t, stdout, `"id":"t"`)
	require.Contains(t, stdout, `$$call-deleg-0"`)
	require.Contains(t, stderr, "gone cannot be read")

	stdout, stderr = f.output(t, "sessions", "diff", coresession.HashID("w"), "--json")
	require.Contains(t, stdout, "note.txt")
	require.Contains(t, stderr, "gone cannot be read")

	stdout, stderr = f.output(t, "sessions", "locks", "--all", "--json")
	require.Contains(t, stdout, `"session_id":"s"`)
	require.Contains(t, stdout, `"session_id":"t"`)
	require.Contains(t, stderr, "gone cannot be read")
	stdout, _ = f.output(t, "sessions", "locks", hash, "--json")
	require.Contains(t, stdout, `"session_id":"t"`)

	stdout, stderr = f.output(t, "sessions", "watch", hash, "--interval", "100ms")
	require.Contains(t, stdout, "needle-tree")
	require.Contains(t, stderr, "gone cannot be read")
}

// Fails if apiAppReadStore.ListSessions returns the unreadable error.
func TestServeReadsSharedAndTreeSessions(t *testing.T) {
	f := mixedStore(t)
	api := f.serve(t, strings.TrimSpace(f.rush(t, "tokens", "create", "--name", "e2e", "--scope", "read")))

	var page struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	api.call(t, http.MethodGet, "/sessions?limit=100", "", &page)
	var ids []string
	for _, item := range page.Items {
		ids = append(ids, item.ID)
	}
	require.ElementsMatch(t, []string{"s", "t", "w"}, ids)

	for id, needle := range map[string]string{"s": "needle-shared", "t": "needle-tree"} {
		var messages struct {
			Items []struct {
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"items"`
		}
		api.call(t, http.MethodGet, "/sessions/"+id+"/messages?limit=100", "", &messages)
		var all strings.Builder
		for _, message := range messages.Items {
			for _, part := range message.Parts {
				all.WriteString(part.Text)
			}
		}
		require.Contains(t, all.String(), needle)
	}
}

// The batch of a working tree session is visible to the observer. Fails if
// BatchRuntimeFacts reads the shared store only (list), or
// ReadDelegationEvidence begins its transaction on obs.DB (watch).
func TestObserverReadsLiveDelegationInTreeSession(t *testing.T) {
	f := newFixture(t)
	held, release := make(chan struct{}), make(chan struct{})
	signal := sync.OnceFunc(func() { close(held) })
	unblock := sync.OnceFunc(func() { close(release) })
	// Runs before the model server closes.
	t.Cleanup(unblock)
	f.model.scripts["deleg"] = []step{func([]string) toolCall {
		return toolCall{"agent", map[string]any{"prompt": "CALL-childrun"}}
	}}
	f.model.scripts["childrun"] = []step{func([]string) toolCall {
		signal()
		<-release
		return toolCall{"ls", map[string]any{}}
	}}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd, stdout, stderr := f.command(t, ctx, "run", "--role", "smart", "--json", "--session", "t", "--timeout", "45s", "CALL-deleg")
	require.NoError(t, cmd.Start())
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	select {
	case <-held:
	case err := <-exited:
		t.Fatalf("the run ended before the child asked the model: %v\nstdout: %s\nstderr: %s", err, stdout, stderr)
	}

	require.Contains(t, f.rush(t, "sessions", "list"), "(batch live)")

	obs, err := sessobs.Open(ctx, f.data)
	require.NoError(t, err)
	evidence := sesskit.ReadDelegationEvidence(ctx, obs, []string{"t"})["t"]
	require.NoError(t, obs.Close())
	require.Len(t, evidence.Roots, 1)
	require.Len(t, evidence.Roots[0].Workers, 1)

	unblock()
	require.NoError(t, <-exited, "stdout: %s\nstderr: %s", stdout, stderr)
}
