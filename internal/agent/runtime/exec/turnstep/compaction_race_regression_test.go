package turnstep

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"charm.land/fantasy"
	"charm.land/fantasy/providers/openaicompat"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/contract/agentcall"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/exec/sessionprompt"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/provauth"
	coresession "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/session/service/routed"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/PHPCraftdream/rush/internal/store/treestore"
	"github.com/stretchr/testify/require"
)

type compactionRaceFixture struct {
	conn     *sql.DB
	tree     *treestore.Store
	sessions coresession.Service
	messages message.Service
	session  coresession.Session
}

func newCompactionRaceFixture(t *testing.T, residency string) compactionRaceFixture {
	t.Helper()
	ctx := context.Background()
	dataDir := t.TempDir()
	conn, err := db.Connect(ctx, dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.ReleaseConn(conn)) })
	tree := treestore.OpenForLayout(ctx, dataDir, "per_tree")
	require.NotNil(t, tree)
	t.Cleanup(func() { require.NoError(t, tree.Close()) })

	base := coresession.NewServiceWithWorkspace(db.New(conn), conn, nil, nil, "", "", true, coresession.WithTreeStore(tree))
	sessions := routed.Wrap(base, tree)
	messages := message.Routed(message.NewService(db.New(conn)), tree, conn, conn)
	create := base
	if residency == "tree" {
		create = sessions
	}
	sess, err := create.Create(ctx, "compaction race")
	require.NoError(t, err)
	resident, err := tree.TreeResident(ctx, sess.ID)
	require.NoError(t, err)
	require.Equal(t, residency == "tree", resident)
	return compactionRaceFixture{conn: conn, tree: tree, sessions: sessions, messages: messages, session: sess}
}

func setCompactionMessageCreatedAt(t *testing.T, f compactionRaceFixture, id string, createdAt int64) {
	t.Helper()
	conns, release, err := f.tree.Route(context.Background(), f.session.ID, treestore.Conns{Write: f.conn, Read: f.conn})
	require.NoError(t, err)
	defer release()
	result, err := conns.Write.ExecContext(context.Background(), `UPDATE messages SET created_at = ? WHERE session_id = ? AND id = ?`, createdAt, f.session.ID, id)
	require.NoError(t, err)
	changed, err := result.RowsAffected()
	require.NoError(t, err)
	require.EqualValues(t, 1, changed)
}

func compactionBarrierServer(t *testing.T) (*httptest.Server, <-chan string, func()) {
	t.Helper()
	entered := make(chan string, 1)
	resume := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(resume) }) }
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		entered <- string(body)
		<-resume
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"id\":\"summary\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"probe\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"compact summary\"},\"finish_reason\":null}]}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"id\":\"summary\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"probe\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":3,\"total_tokens\":15}}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(server.Close)
	t.Cleanup(unblock)
	return server, entered, unblock
}

func compactionRaceModel(t *testing.T, server *httptest.Server) agentcall.Model {
	t.Helper()
	provider, err := openaicompat.New(openaicompat.WithBaseURL(server.URL), openaicompat.WithAPIKey("fixture"))
	require.NoError(t, err)
	model, err := provider.LanguageModel(context.Background(), "probe")
	require.NoError(t, err)
	return agentcall.Model{Model: model}
}

func requireCompactionStream(t *testing.T, entered <-chan string, done <-chan error) string {
	t.Helper()
	select {
	case request := <-entered:
		return request
	case err := <-done:
		if err != nil {
			t.Fatalf("compaction returned before entering provider stream: %v", err)
		}
		t.Fatal("compaction completed before entering provider stream")
	}
	return ""
}

func compactionRaceDeps(f compactionRaceFixture) SummarizeBodyDeps {
	prompt := sessionprompt.PromptComponent{Messages: f.messages}
	return SummarizeBodyDeps{
		Sessions:       func() coresession.Service { return f.sessions },
		Messages:       func() message.Service { return f.messages },
		NotifyActivity: func(context.Context) {},
		NotifyWatchdog: func(context.Context) {},
		PreparePrompt:  prompt.PreparePrompt,
		GetSessionMessages: func(ctx context.Context, sess coresession.Session) ([]message.Message, error) {
			return prompt.GetSessionMessages(ctx, sess)
		},
		SummaryPrompt:      func() string { return "Summarize this conversation." },
		CommitMaxDuration:  provauth.SummaryCommitMaxDuration,
		BuildSummaryPrompt: func([]coresession.Todo) string { return "Summarize this conversation." },
		CompletionTokens:   provauth.SummaryCompletionTokens,
		SessionHeaders:     func(string) map[string]string { return nil },
		NormalizeUsage:     provauth.NormalizeProviderUsage,
		OpenrouterCost:     func(fantasy.ProviderMetadata) *float64 { return nil },
		UpdateSessionUsage: func(_ agentcall.Model, sess *coresession.Session, usage fantasy.Usage, _ *float64) float64 {
			provauth.UpdateSessionTokenCounters(sess, usage)
			return 0
		},
		RecordMessageUsage: func(context.Context, string, string, agentcall.Model, fantasy.Usage, float64, bool) {},
	}
}

func compactionRaceHistory(t *testing.T, f compactionRaceFixture, texts ...string) []message.Message {
	t.Helper()
	ctx := context.Background()
	rows := make([]message.Message, 0, len(texts))
	for i, text := range texts {
		role := message.User
		if i%2 == 1 {
			role = message.Assistant
		}
		row, err := f.messages.Create(ctx, f.session.ID, message.CreateMessageParams{
			Role:  role,
			Parts: []message.ContentPart{message.TextContent{Text: text}},
		})
		require.NoError(t, err)
		if role == message.Assistant {
			row.AddFinish(message.FinishReasonEndTurn, "", "")
			require.NoError(t, f.messages.Update(ctx, row))
		}
		rows = append(rows, row)
	}
	return rows
}

func compactionDraftID(t *testing.T, f compactionRaceFixture) string {
	t.Helper()
	rows, err := f.messages.List(context.Background(), f.session.ID)
	require.NoError(t, err)
	for _, row := range rows {
		if row.IsSummaryMessage {
			return row.ID
		}
	}
	t.Fatal("summary draft was not created before generation")
	return ""
}

type compactionRaceRecoveryHost struct {
	fixture compactionRaceFixture
	prompt  sessionprompt.PromptComponent
}

func (h compactionRaceRecoveryHost) CompactionSessions() coresession.Service {
	return h.fixture.sessions
}

func (h compactionRaceRecoveryHost) CompactionMessages() message.Service {
	return h.fixture.messages
}

func (h compactionRaceRecoveryHost) PreparePrompt(msgs []message.Message, todos []coresession.Todo, family string, attachments ...message.Attachment) ([]fantasy.Message, []fantasy.FilePart) {
	return h.prompt.PreparePrompt(msgs, todos, family, attachments...)
}

func (h compactionRaceRecoveryHost) GetSessionMessages(ctx context.Context, sess coresession.Session) ([]message.Message, error) {
	return h.prompt.GetSessionMessages(ctx, sess)
}

func (compactionRaceRecoveryHost) AccountRecoverySummary(context.Context, string, string, agentcall.Model, fantasy.Usage, float64, coresession.Session) error {
	return nil
}

func (compactionRaceRecoveryHost) CheckRecoverySummaryInput(context.Context, string, message.Message, []message.Message, []message.Message, []coresession.Todo, *agentcall.CodexRecoveryState) error {
	return nil
}

func (compactionRaceRecoveryHost) CheckRecoverySummaryCost(context.Context, string, float64, float64) error {
	return nil
}

func (compactionRaceRecoveryHost) OpenrouterCost(fantasy.ProviderMetadata) *float64 { return nil }

func (compactionRaceRecoveryHost) UpdateSessionUsage(_ agentcall.Model, sess *coresession.Session, usage fantasy.Usage, _ *float64) float64 {
	provauth.UpdateSessionTokenCounters(sess, usage)
	return 0
}

func (compactionRaceRecoveryHost) RecordMessageUsage(context.Context, string, string, agentcall.Model, fantasy.Usage, float64, bool) {
}

// Breaking line: the Revision check in DeleteForCompaction.
func TestRunSummarizeSilentKeepsTailInNextPrompt(t *testing.T) {
	for _, residency := range []string{"shared", "tree"} {
		t.Run(residency, func(t *testing.T) {
			f := newCompactionRaceFixture(t, residency)
			rows := compactionRaceHistory(t, f,
				"silent-old-user-0", "silent-old-assistant-1",
				"silent-old-user-2", "silent-old-assistant-3",
				"silent-tail-user-4", "silent-tail-assistant-5",
				"silent-tail-user-6", "silent-tail-assistant-7",
			)
			setCompactionMessageCreatedAt(t, f, rows[2].ID, rows[4].CreatedAt-100)
			server, entered, resume := compactionBarrierServer(t)
			model := compactionRaceModel(t, server)
			host := compactionRaceRecoveryHost{fixture: f, prompt: sessionprompt.PromptComponent{Messages: f.messages}}
			done := make(chan error, 1)
			go func() {
				done <- NewRecovery(host).RunSummarizeSilent(context.Background(), f.session.ID, nil, model, "")
			}()
			request := requireCompactionStream(t, entered, done)
			require.Contains(t, request, "silent-old-user-2")
			changed := rows[2].Clone()
			changed.Parts = []message.ContentPart{message.TextContent{Text: "SILENT-EDIT-SOURCE-V2"}}
			require.NoError(t, f.messages.Update(context.Background(), changed))
			resume()
			require.NoError(t, <-done)

			sess, err := f.sessions.Get(context.Background(), f.session.ID)
			require.NoError(t, err)
			require.NotEmpty(t, sess.SummaryMessageID)
			got, err := host.GetSessionMessages(context.Background(), sess)
			require.NoError(t, err)
			require.Equal(t, []string{rows[2].ID, sess.SummaryMessageID, rows[4].ID, rows[5].ID, rows[6].ID, rows[7].ID}, messageIDsForCompaction(got))
			require.Len(t, got[2:], 4, "all four kept-tail rows remain verbatim")
			require.Equal(t, "SILENT-EDIT-SOURCE-V2", got[0].Content().Text)
			require.True(t, got[0].Pinned)
			require.Equal(t, message.User, got[1].Role, "the prompt reader exposes the summary as the context prefix")
			for i, row := range rows[4:] {
				require.Equal(t, row.Content().Text, got[i+2].Content().Text)
			}
			for _, row := range []message.Message{rows[0], rows[1], rows[3]} {
				_, getErr := f.messages.Get(context.Background(), f.session.ID, row.ID)
				require.Error(t, getErr, "unchanged summarized history %q must be removed", row.Content().Text)
			}
			_, err = f.messages.Get(context.Background(), f.session.ID, rows[2].ID)
			require.NoError(t, err, "edited source remains pinned before the summary")

			history, _ := host.prompt.PreparePrompt(got, nil, model.Model.Provider())
			require.Len(t, history, 6)
			require.Equal(t, fantasy.MessageRoleUser, history[0].Role)
			require.Contains(t, promptText(history[0]), "SILENT-EDIT-SOURCE-V2")
			require.Equal(t, fantasy.MessageRoleUser, history[1].Role)
			require.Contains(t, promptText(history[1]), "compact summary")
			for i, row := range rows[4:] {
				require.Contains(t, promptText(history[i+2]), row.Content().Text)
			}
		})
	}
}

func promptText(msg fantasy.Message) string {
	var text strings.Builder
	for _, part := range msg.Content {
		if p, ok := fantasy.AsMessagePart[fantasy.TextPart](part); ok {
			text.WriteString(p.Text)
		}
	}
	return text.String()
}

func messageIDsForCompaction(msgs []message.Message) []string {
	ids := make([]string, len(msgs))
	for i, msg := range msgs {
		ids[i] = msg.ID
	}
	return ids
}

var _ RecoveryHost = compactionRaceRecoveryHost{}

// Breaking line: the EXISTS condition in SetSummaryAndUsage.
func TestRunSummarizeBodyRejectsDraftDeletedDuringGeneration(t *testing.T) {
	for _, residency := range []string{"shared", "tree"} {
		t.Run(residency, func(t *testing.T) {
			f := newCompactionRaceFixture(t, residency)
			rows := compactionRaceHistory(t, f, "draft-delete-user", "draft-delete-assistant")
			server, entered, resume := compactionBarrierServer(t)
			model := compactionRaceModel(t, server)
			done := make(chan error, 1)
			go func() {
				done <- RunSummarizeBody(compactionRaceDeps(f), context.Background(), f.session.ID, nil, model, "")
			}()
			request := requireCompactionStream(t, entered, done)
			require.Contains(t, request, "draft-delete-user")
			draftID := compactionDraftID(t, f)
			require.NoError(t, f.messages.Delete(context.Background(), f.session.ID, draftID), "a client may delete the draft")
			resume()
			require.Error(t, <-done, "a deleted summary draft must fail compaction")

			sess, err := f.sessions.Get(context.Background(), f.session.ID)
			require.NoError(t, err)
			require.Empty(t, sess.SummaryMessageID)
			for _, row := range rows {
				got, getErr := f.messages.Get(context.Background(), f.session.ID, row.ID)
				require.NoError(t, getErr)
				require.Equal(t, row.Content().Text, got.Content().Text)
			}
		})
	}
}

// Breaking line: the Revision check in DeleteForCompaction.
func TestRunSummarizeBodyKeepsEditedSourceInNextPrompt(t *testing.T) {
	for _, residency := range []string{"shared", "tree"} {
		t.Run(residency, func(t *testing.T) {
			f := newCompactionRaceFixture(t, residency)
			rows := compactionRaceHistory(t, f,
				"unchanged-before-edit",
				"unchanged-assistant",
				"EDIT-SOURCE-V1",
				"unchanged-later-assistant",
				"unchanged-after-edit",
			)
			server, entered, resume := compactionBarrierServer(t)
			model := compactionRaceModel(t, server)
			done := make(chan error, 1)
			go func() {
				done <- RunSummarizeBody(compactionRaceDeps(f), context.Background(), f.session.ID, nil, model, "")
			}()
			request := requireCompactionStream(t, entered, done)
			require.Contains(t, request, "EDIT-SOURCE-V1")
			changed := rows[2].Clone()
			changed.Parts = []message.ContentPart{message.TextContent{Text: "EDIT-SOURCE-V2"}}
			require.NoError(t, f.messages.Update(context.Background(), changed))
			resume()
			require.NoError(t, <-done)

			sess, err := f.sessions.Get(context.Background(), f.session.ID)
			require.NoError(t, err)
			require.NotEmpty(t, sess.SummaryMessageID)
			edited, err := f.messages.Get(context.Background(), f.session.ID, rows[2].ID)
			require.NoError(t, err)
			require.Equal(t, "EDIT-SOURCE-V2", edited.Content().Text)
			require.True(t, edited.Pinned, "an edit during compaction is preserved as a pin")
			for _, row := range []message.Message{rows[0], rows[1], rows[3], rows[4]} {
				_, getErr := f.messages.Get(context.Background(), f.session.ID, row.ID)
				require.Error(t, getErr, "unchanged source %q must be compacted", row.Content().Text)
			}

			prompt := sessionprompt.PromptComponent{Messages: f.messages}
			current, err := prompt.GetSessionMessages(context.Background(), sess)
			require.NoError(t, err)
			require.Equal(t, []string{rows[2].ID, sess.SummaryMessageID}, messageIDsForCompaction(current))
			providerHistory, _ := prompt.PreparePrompt(current, nil, model.Model.Provider())
			require.Len(t, providerHistory, 2)
			require.Equal(t, fantasy.MessageRoleUser, providerHistory[0].Role)
			require.Equal(t, fantasy.MessageRoleUser, providerHistory[1].Role)
			require.Contains(t, promptText(providerHistory[0]), "EDIT-SOURCE-V2")
			require.NotContains(t, promptText(providerHistory[0]), "EDIT-SOURCE-V1")
			require.Contains(t, promptText(providerHistory[1]), "compact summary")
		})
	}
}
