package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	appPkg "github.com/PHPCraftdream/rush/internal/app"
	"github.com/PHPCraftdream/rush/internal/serve/client/apiclient"
	"github.com/PHPCraftdream/rush/internal/serve/server/apiauth"
	session "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/stretchr/testify/require"
)

func TestAPIRunRegistryRecordsStartAndFinishTimes(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	registry := NewAPIRunRegistry(func() time.Time { return now })
	run, err := registry.Create("session", "token")
	require.NoError(t, err)
	require.Nil(t, run.StartedAt)
	require.Nil(t, run.FinishedAt)

	now = now.Add(time.Second)
	run, err = registry.Transition(run.ID, APIRunRunning, "", "", "")
	require.NoError(t, err)
	require.NotNil(t, run.StartedAt)
	require.Equal(t, now, *run.StartedAt)
	require.Nil(t, run.FinishedAt)

	now = now.Add(time.Second)
	run, err = registry.Transition(run.ID, APIRunSucceeded, "", "", "msg-1")
	require.NoError(t, err)
	require.Equal(t, now.Add(-time.Second), *run.StartedAt, "the start time is kept")
	require.NotNil(t, run.FinishedAt)
	require.Equal(t, now, *run.FinishedAt)
	require.Equal(t, "msg-1", run.MessageID)
}

// Breaking change: CreatedAt-based expiry deletes a newly paused long-running run.
func TestAPIRunRegistryBoundsAwaitingAnswerFromPause(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	registry := NewAPIRunRegistry(func() time.Time { return now })
	run, err := registry.Create("session", "token")
	require.NoError(t, err)
	_, err = registry.Transition(run.ID, APIRunRunning, "", "", "")
	require.NoError(t, err)

	now = now.Add(2 * APIRunTTL)
	run, err = registry.Transition(run.ID, APIRunAwaitingAnswer, "awaiting_answer", "paused", "")
	require.NoError(t, err)
	require.Nil(t, run.FinishedAt)

	now = now.Add(APIRunTTL - time.Nanosecond)
	run, err = registry.Transition(run.ID, APIRunRunning, "", "", "")
	require.NoError(t, err)
	require.Nil(t, run.FinishedAt)
	now = now.Add(time.Nanosecond)
	run, err = registry.Transition(run.ID, APIRunAwaitingAnswer, "awaiting_answer", "paused again", "")
	require.NoError(t, err)
	require.Nil(t, run.FinishedAt)

	now = now.Add(APIRunTTL - time.Nanosecond)
	_, ok := registry.Get(run.ID)
	require.True(t, ok, "Get keeps the second pause before its TTL")
	now = now.Add(time.Nanosecond)
	_, ok = registry.Get(run.ID)
	require.False(t, ok, "Get expires the second pause at its TTL")
}

// Breaking change: evicting an active entry at capacity loses cancellable work.
func TestAPIRunRegistryCapacityProtectsActiveRuns(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	registry := NewAPIRunRegistry(func() time.Time { return now })
	active, err := registry.Create("active-session", "token")
	require.NoError(t, err)
	_, err = registry.Transition(active.ID, APIRunRunning, "", "", "")
	require.NoError(t, err)

	pausedIDs := make([]string, 0, APIRunMaxRetained-1)
	for range APIRunMaxRetained - 1 {
		now = now.Add(time.Nanosecond)
		paused, createErr := registry.Create("paused-session", "token")
		require.NoError(t, createErr)
		_, createErr = registry.Transition(paused.ID, APIRunRunning, "", "", "")
		require.NoError(t, createErr)
		_, createErr = registry.Transition(paused.ID, APIRunAwaitingAnswer, "awaiting_answer", "paused", "")
		require.NoError(t, createErr)
		pausedIDs = append(pausedIDs, paused.ID)
	}
	now = now.Add(time.Nanosecond)
	added, err := registry.Create("next-session", "token")
	require.NoError(t, err)
	require.Len(t, registry.Runs, APIRunMaxRetained)
	_, ok := registry.Get(active.ID)
	require.True(t, ok, "active entry must be protected from eviction")
	require.True(t, registry.IsSessionActive("active-session"))
	_, ok = registry.Get(pausedIDs[0])
	require.False(t, ok, "oldest awaiting entry is evicted first")
	_, ok = registry.Get(added.ID)
	require.True(t, ok, "new entry remains registered")
}

type apiRunTimestampBackend struct{ done <-chan RunOutcome }

func (b apiRunTimestampBackend) Start(context.Context, string, string, string, string, string) (<-chan RunOutcome, error) {
	return b.done, nil
}

func (apiRunTimestampBackend) Cancel(string, string) bool         { return false }
func (apiRunTimestampBackend) Inject(string, string, string) bool { return false }
func (apiRunTimestampBackend) Busy(string) bool                   { return false }

type apiRunTimestampWriter struct {
	http.ResponseWriter
	statuses chan<- int
}

func (w apiRunTimestampWriter) WriteHeader(status int) {
	w.statuses <- status
	w.ResponseWriter.WriteHeader(status)
}

// Breaking change: finished-only eviction rejects POST when all 1000 retained runs are paused.
func TestAPIRunRegistryFullPausesPostAndClientWait(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	registry := NewAPIRunRegistry(func() time.Time { return now })
	firstPausedID := ""
	for range APIRunMaxRetained {
		paused, err := registry.Create("old-session", "token")
		require.NoError(t, err)
		if firstPausedID == "" {
			firstPausedID = paused.ID
		}
		_, err = registry.Transition(paused.ID, APIRunRunning, "", "", "")
		require.NoError(t, err)
		_, err = registry.Transition(paused.ID, APIRunAwaitingAnswer, "awaiting_answer", "paused", "")
		require.NoError(t, err)
		now = now.Add(time.Nanosecond)
	}

	dataDir := t.TempDir()
	conn, err := db.Connect(t.Context(), dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Release(dataDir)) })
	q := db.New(conn)
	sessions := session.NewService(q, conn)
	sess, err := sessions.Create(t.Context(), "API run retention")
	require.NoError(t, err)
	app := &appPkg.App{Sessions: sessions}
	require.True(t, (APIAppWriteStore{App: app}).OwnsSession(sess))

	done := make(chan RunOutcome, 1)
	defer close(done)
	statuses := make(chan int, 8)
	awaited := make(chan APIRun, 1)
	registry.SetObserver(func(run APIRun) {
		if run.State == APIRunAwaitingAnswer {
			awaited <- run
		}
	})
	routes := apiRunWriteRoutesWithRegistry(APIAppWriteStore{App: app}, apiRunTimestampBackend{done: done}, registry)
	handler := NewAPIHandler(routes)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		principal := apiauth.Principal{TokenID: "token", Scopes: []string{"read", "run"}}
		request := r.WithContext(apiauth.WithPrincipal(r.Context(), principal))
		handler.ServeHTTP(apiRunTimestampWriter{ResponseWriter: w, statuses: statuses}, request)
	}))
	defer server.Close()
	client, _, err := apiclient.New(apiclient.Options{BaseURL: server.URL, Token: "token"})
	require.NoError(t, err)

	accepted, err := client.CreateRun(t.Context(), sess.ID, apiclient.RunRequest{Prompt: "continue"}, "")
	require.NoError(t, err)
	require.Equal(t, http.StatusAccepted, <-statuses)
	require.Equal(t, "running", accepted.State)
	require.NotEmpty(t, accepted.RunID)
	_, ok := registry.Get(firstPausedID)
	require.False(t, ok, "oldest pause is evicted to admit the POST")

	got, err := client.GetRun(t.Context(), accepted.RunID, 0)
	require.NoError(t, err)
	require.Equal(t, accepted.RunID, got.ID)
	require.Equal(t, "running", got.State)
	require.Equal(t, http.StatusOK, <-statuses)
	done <- RunOutcome{State: APIRunAwaitingAnswer, ErrorCode: "awaiting_answer", ErrorSummary: "paused"}
	paused := <-awaited
	require.Equal(t, accepted.RunID, paused.ID)
	got, err = client.GetRun(t.Context(), accepted.RunID, 0)
	require.NoError(t, err)
	require.Equal(t, "awaiting_answer", got.State)
	require.Equal(t, http.StatusOK, <-statuses)
	got, err = client.WaitRun(t.Context(), accepted.RunID, time.Minute)
	require.ErrorIs(t, err, apiclient.ErrRunPaused)
	require.NotNil(t, got)
	require.Equal(t, "awaiting_answer", got.State)
	require.Equal(t, http.StatusOK, <-statuses)
}
