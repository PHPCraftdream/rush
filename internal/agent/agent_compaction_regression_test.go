package agent

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy"
	"charm.land/fantasy/providers/openaicompat"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/contract/agentcall"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/exec/turnstep"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/promptcache"
	"github.com/PHPCraftdream/rush/internal/config"
	coresession "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/session/service/routed"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/PHPCraftdream/rush/internal/store/treestore"
	"github.com/stretchr/testify/require"
)

func compactionRetryServer(t *testing.T) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			conn, _, err := w.(http.Hijacker).Hijack()
			require.NoError(t, err)
			payload := `data: {"id":"cut","object":"chat.completion.chunk","created":1,"model":"probe","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"abandoned reasoning","content":"abandoned text"},"finish_reason":null}]}` + "\n\n"
			_, err = fmt.Fprint(conn, "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nTransfer-Encoding: chunked\r\n\r\n")
			require.NoError(t, err)
			_, err = fmt.Fprintf(conn, "%x\r\n%s\r\n", len(payload), payload)
			require.NoError(t, err)
			require.NoError(t, conn.Close())
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"id\":\"ok\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"probe\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"reasoning_content\":\"final reasoning\",\"content\":\"final summary\"},\"finish_reason\":null}]}\n\n")
		fmt.Fprint(w, "data: {\"id\":\"ok\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"probe\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2,\"total_tokens\":12}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func compactionFixture(t *testing.T, srv *httptest.Server) (*sessionAgent, string, Model, *sql.DB) {
	t.Helper()
	env := testEnv(t)
	lm := languageModelFromServer(t, srv)
	model := Model{Model: lm, CatwalkCfg: catwalk.Model{ContextWindow: 200000, DefaultMaxTokens: 1000}}
	a := NewSessionAgent(SessionAgentOptions{SmartModel: model, FastModel: model, SystemPrompt: "probe", IsYolo: true, Sessions: env.sessions, Messages: env.messages, Tools: []fantasy.AgentTool{}, DisableAutoSummarize: true}).(*sessionAgent)
	sess, err := env.sessions.Create(t.Context(), "compaction regression")
	require.NoError(t, err)
	return a, sess.ID, a.smartModel.Get(), env.conn
}

func TestSilentCompactionKeepsRecentTailVerbatim(t *testing.T) {
	// Keep recent exchanges verbatim; older history should be summarized.
	srv := summarizeSSEServer(10, 2, nil)
	t.Cleanup(srv.Close)
	a, sid, model, _ := compactionFixture(t, srv)
	var seeded []message.Message
	for i := 0; i < 16; i++ {
		role := message.User
		if i%2 == 1 {
			role = message.Assistant
		}
		m, err := a.messages.Create(t.Context(), sid, message.CreateMessageParams{Role: role, Parts: []message.ContentPart{message.TextContent{Text: fmt.Sprintf("history-%d", i)}}})
		require.NoError(t, err)
		if role == message.Assistant {
			m.AddFinish(message.FinishReasonEndTurn, "", "")
			require.NoError(t, a.messages.Update(t.Context(), m.Clone()))
		}
		seeded = append(seeded, m)
	}
	require.NoError(t, a.runSummarizeSilent(t.Context(), sid, fantasy.ProviderOptions{}, model, ""))
	sess, err := a.sessions.Get(t.Context(), sid)
	require.NoError(t, err)
	require.NotEmpty(t, sess.SummaryMessageID)
	modelHistory, err := a.getSessionMessages(t.Context(), sess)
	require.NoError(t, err)
	wantIDs := append([]string{sess.SummaryMessageID}, messageIDs(seeded[8:])...)
	require.Equal(t, wantIDs, messageIDs(modelHistory))
	require.Equal(t, message.User, modelHistory[0].Role)
	for i, got := range modelHistory[1:] {
		require.Equal(t, seeded[i+8].Role, got.Role)
		require.Equal(t, fmt.Sprintf("history-%d", i+8), got.Content().Text)
	}
	for i, m := range seeded {
		_, err = a.messages.Get(t.Context(), m.SessionID, m.ID)
		if i >= 8 {
			require.NoError(t, err)
		} else {
			require.Error(t, err)
		}
	}
}

func messageIDs(msgs []message.Message) []string {
	ids := make([]string, len(msgs))
	for i, msg := range msgs {
		ids[i] = msg.ID
	}
	return ids
}

func TestSilentCompactionToolBoundaryAndPinnedOlderMessage(t *testing.T) {
	var requestMu sync.Mutex
	var requestBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		requestMu.Lock()
		requestBody = string(body)
		requestMu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"probe\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"ok\"},\"finish_reason\":null}]}\n\n")
		fmt.Fprint(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"probe\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2,\"total_tokens\":12}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	a, sid, model, conn := compactionFixture(t, srv)
	var seeded []message.Message
	for i := 0; i < 12; i++ {
		role := message.User
		parts := []message.ContentPart{message.TextContent{Text: fmt.Sprintf("history-%d", i)}}
		switch i {
		case 1, 5:
			role = message.Assistant
			parts = []message.ContentPart{message.ToolCall{ID: fmt.Sprintf("call-%d", i), Name: "probe", Input: `{}`}}
		case 6:
			role = message.Tool
			parts = []message.ContentPart{message.ToolResult{ToolCallID: "call-5", Name: "probe", Content: "tool-result-6"}}
		}
		m, err := a.messages.Create(t.Context(), sid, message.CreateMessageParams{Role: role, Parts: parts})
		require.NoError(t, err)
		if role == message.Assistant {
			m.AddFinish(message.FinishReasonEndTurn, "", "")
			require.NoError(t, a.messages.Update(t.Context(), m.Clone()))
		}
		seeded = append(seeded, m)
	}
	require.NoError(t, a.messages.SetPinned(t.Context(), seeded[1].SessionID, seeded[1].ID, true))
	// Set the pinned row well before the new summary and future kept messages,
	// avoiding same-second rowid ordering from making it appear after summary.
	ids := make([]any, 0, 6)
	for i := 0; i < 6; i++ {
		ids = append(ids, seeded[i].ID)
	}
	_, err := conn.ExecContext(t.Context(), `UPDATE messages SET created_at = created_at - 100 WHERE id IN (?, ?, ?, ?, ?, ?)`, ids...)
	require.NoError(t, err)
	require.NoError(t, a.runSummarizeSilent(t.Context(), sid, fantasy.ProviderOptions{}, model, ""))
	sess, err := a.sessions.Get(t.Context(), sid)
	require.NoError(t, err)
	got, err := a.getSessionMessages(t.Context(), sess)
	require.NoError(t, err)
	require.Equal(t, []string{seeded[1].ID, sess.SummaryMessageID, seeded[7].ID, seeded[8].ID, seeded[9].ID, seeded[10].ID, seeded[11].ID}, messageIDs(got))
	require.Equal(t, message.User, got[1].Role)
	for _, id := range []string{seeded[5].ID, seeded[6].ID} {
		_, getErr := a.messages.Get(t.Context(), sid, id)
		require.Error(t, getErr)
	}
	requestMu.Lock()
	body := requestBody
	requestMu.Unlock()
	require.Contains(t, body, "call-5")
	require.Contains(t, body, "tool-result-6")
	require.Equal(t, message.User, got[2].Role)
	require.Equal(t, "history-7", got[2].Content().Text)
}

// Break: change the compaction cleanup calls from DeleteForCompaction back to Delete.
func TestLatePinSurvivesManualAndSilentCompactionReopen(t *testing.T) {
	for _, silent := range []bool{false, true} {
		for _, residency := range []string{"shared", "tree"} {
			name := map[bool]string{false: "manual", true: "silent"}[silent] + "/" + residency
			t.Run(name, func(t *testing.T) {
				var requestMu sync.Mutex
				var requests []string
				streamEntered := make(chan struct{})
				resumeStream := make(chan struct{})
				var resumeOnce sync.Once
				resume := func() { resumeOnce.Do(func() { close(resumeStream) }) }
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					body, err := io.ReadAll(r.Body)
					if err != nil {
						http.Error(w, err.Error(), http.StatusBadRequest)
						return
					}
					requestMu.Lock()
					requests = append(requests, string(body))
					first := len(requests) == 1
					requestMu.Unlock()
					if first {
						close(streamEntered)
						<-resumeStream
					}
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = fmt.Fprint(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"probe\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"summary result\"},\"finish_reason\":null}]}\n\n")
					_, _ = fmt.Fprint(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"probe\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2,\"total_tokens\":12}}\n\n")
					_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
				}))
				t.Cleanup(resume)
				t.Cleanup(srv.Close)

				env := testEnv(t)
				tree := treestore.OpenForLayout(t.Context(), env.dbDir, "per_tree")
				require.NotNil(t, tree)
				var treeMu sync.Mutex
				t.Cleanup(func() {
					treeMu.Lock()
					defer treeMu.Unlock()
					if tree != nil {
						require.NoError(t, tree.Close())
					}
				})
				baseSessions := coresession.NewServiceWithWorkspace(db.New(env.conn), env.conn, nil, nil, "", "", true, coresession.WithTreeStore(tree))
				sessions := routed.Wrap(baseSessions, tree)
				messages := message.Routed(message.NewService(db.New(env.conn)), tree, env.conn, env.conn)
				lm := languageModelFromServer(t, srv)
				model := Model{Model: lm, CatwalkCfg: catwalk.Model{ContextWindow: 200000, DefaultMaxTokens: 1000}}
				a := NewSessionAgent(SessionAgentOptions{SmartModel: model, FastModel: model, SystemPrompt: "probe", DataDirectory: env.workingDir, Sessions: sessions, Messages: messages, Tools: []fantasy.AgentTool{}, DisableAutoSummarize: true}).(*sessionAgent)
				t.Cleanup(a.runWg.Wait)
				var sess coresession.Session
				var err error
				if residency == "tree" {
					sess, err = sessions.CreateWithID(t.Context(), "late-pin-compaction", "late pin")
				} else {
					sess, err = baseSessions.CreateWithID(t.Context(), "late-pin-compaction", "late pin")
				}
				require.NoError(t, err)
				if residency == "tree" {
					resident, residentErr := tree.TreeResident(t.Context(), sess.ID)
					require.NoError(t, residentErr)
					require.True(t, resident)
				} else {
					resident, residentErr := tree.TreeResident(t.Context(), sess.ID)
					require.NoError(t, residentErr)
					require.False(t, resident)
				}
				var rows []message.Message
				for i := 0; i < 16; i++ {
					role := message.User
					if i%2 == 1 {
						role = message.Assistant
					}
					text := fmt.Sprintf("late-pin-history-%d", i)
					if i == 1 {
						text = "PINNED-UNIQUE-LATE-AUTHORITY"
					}
					row, createErr := messages.Create(t.Context(), sess.ID, message.CreateMessageParams{Role: role, Parts: []message.ContentPart{message.TextContent{Text: text}}})
					require.NoError(t, createErr)
					if role == message.Assistant {
						row.AddFinish(message.FinishReasonEndTurn, "", "")
						require.NoError(t, messages.Update(t.Context(), row.Clone()))
					}
					rows = append(rows, row)
				}
				compactDone := make(chan error, 1)
				compactionJoined := false
				go func() {
					if silent {
						compactDone <- a.runSummarizeSilent(t.Context(), sess.ID, fantasy.ProviderOptions{}, model, "")
						return
					}
					compactDone <- a.Summarize(t.Context(), sess.ID, a.testBuildSummarizeSnapshot())
				}()
				t.Cleanup(func() {
					resume()
					if !compactionJoined {
						<-compactDone
						compactionJoined = true
					}
				})
				select {
				case <-streamEntered:
				case compactErr := <-compactDone:
					compactionJoined = true
					require.NoError(t, compactErr, "compaction must reach the blocked model stream")
					t.Fatal("compaction completed before the stream barrier was reached")
				}
				require.NoError(t, messages.SetPinned(t.Context(), sess.ID, rows[1].ID, true))
				resume()
				compactErr := <-compactDone
				compactionJoined = true
				require.NoError(t, compactErr)

				if tree != nil {
					treeMu.Lock()
					oldTree := tree
					tree = nil
					treeMu.Unlock()
					require.NoError(t, oldTree.Close())
				}
				require.NoError(t, db.Release(env.dbDir))
				conn, reopenErr := db.Connect(t.Context(), env.dbDir)
				require.NoError(t, reopenErr)
				env.conn = conn
				treeMu.Lock()
				tree = treestore.OpenForLayout(t.Context(), env.dbDir, "per_tree")
				treeMu.Unlock()
				require.NotNil(t, tree)
				baseSessions = coresession.NewServiceWithWorkspace(db.New(conn), conn, nil, nil, "", "", true, coresession.WithTreeStore(tree))
				sessions = routed.Wrap(baseSessions, tree)
				messages = message.Routed(message.NewService(db.New(conn)), tree, conn, conn)
				a.sessions, a.messages = sessions, messages
				reopened, getErr := messages.Get(t.Context(), sess.ID, rows[1].ID)
				require.NoError(t, getErr)
				require.Equal(t, rows[1].ID, reopened.ID)
				require.True(t, reopened.Pinned)
				for _, id := range []string{rows[0].ID, rows[2].ID, rows[3].ID, rows[4].ID, rows[5].ID, rows[6].ID, rows[7].ID} {
					_, getErr = messages.Get(t.Context(), sess.ID, id)
					require.Error(t, getErr, "ordinary summarized candidate %s is deleted", id)
				}

				_, err = a.Run(t.Context(), SessionAgentCall{SessionID: sess.ID, Prompt: "continue after compaction", MaxOutputTokens: 100})
				require.NoError(t, err)
				requestMu.Lock()
				gotRequests := append([]string(nil), requests...)
				requestMu.Unlock()
				require.Len(t, gotRequests, 2, "one compaction and exactly one following real agent request")
				require.Contains(t, gotRequests[1], "PINNED-UNIQUE-LATE-AUTHORITY", "the next real model request includes the preserved pin")
				require.Equal(t, 1, strings.Count(gotRequests[1], "PINNED-UNIQUE-LATE-AUTHORITY"), "the preserved pin appears once in that request")

				require.NoError(t, messages.Delete(t.Context(), sess.ID, rows[1].ID))
				_, err = messages.Get(t.Context(), sess.ID, rows[1].ID)
				require.Error(t, err, "explicit user deletion still removes a pinned row")
			})
		}
	}
}

func TestSilentCompactionPinnedOlderMessageAtKeptTimestamp(t *testing.T) {
	srv := summarizeSSEServer(10, 2, nil)
	t.Cleanup(srv.Close)
	a, sid, model, conn := compactionFixture(t, srv)
	var seeded []message.Message
	for i := 0; i < 8; i++ {
		role := message.User
		if i%2 == 1 {
			role = message.Assistant
		}
		m, err := a.messages.Create(t.Context(), sid, message.CreateMessageParams{Role: role, Parts: []message.ContentPart{message.TextContent{Text: fmt.Sprintf("history-%d", i)}}})
		require.NoError(t, err)
		if role == message.Assistant {
			m.AddFinish(message.FinishReasonEndTurn, "", "")
			require.NoError(t, a.messages.Update(t.Context(), m.Clone()))
		}
		seeded = append(seeded, m)
	}
	_, err := conn.ExecContext(t.Context(), `UPDATE messages SET created_at = 100 WHERE session_id = ?`, sid)
	require.NoError(t, err)
	require.NoError(t, a.messages.SetPinned(t.Context(), seeded[1].SessionID, seeded[1].ID, true))
	require.NoError(t, a.runSummarizeSilent(t.Context(), sid, fantasy.ProviderOptions{}, model, ""))
	sess, err := a.sessions.Get(t.Context(), sid)
	require.NoError(t, err)
	got, err := a.getSessionMessages(t.Context(), sess)
	require.NoError(t, err)
	require.Equal(t, []string{sess.SummaryMessageID, seeded[1].ID, seeded[4].ID, seeded[5].ID, seeded[6].ID, seeded[7].ID}, messageIDs(got))
}

func pinnedToolResultCompactionServer(t *testing.T) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var requests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		requests = append(requests, string(body))
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"id\":\"pin\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"probe\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"ok\"},\"finish_reason\":null}]}\n\n")
		_, _ = fmt.Fprint(w, "data: {\"id\":\"pin\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"probe\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2,\"total_tokens\":12}}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), requests...)
	}
}

func seedPinnedToolResultCompaction(t *testing.T, a *sessionAgent, sid string, conn *sql.DB) string {
	t.Helper()
	var rows []message.Message
	for i := 0; i < 8; i++ {
		role := message.User
		parts := []message.ContentPart{message.TextContent{Text: fmt.Sprintf("pin-history-%d", i)}}
		switch i {
		case 1:
			role = message.Assistant
			parts = []message.ContentPart{message.ToolCall{ID: "unpinned-call-id", Name: "probe_tool", Input: `{}`}}
		case 2:
			role = message.Tool
			parts = []message.ContentPart{message.ToolResult{ToolCallID: "unpinned-call-id", Name: "probe_tool", Content: "PINNED-RESULT-UNIQUE"}}
		}
		row, err := a.messages.Create(t.Context(), sid, message.CreateMessageParams{Role: role, Parts: parts})
		require.NoError(t, err)
		if role == message.Assistant {
			row.AddFinish(message.FinishReasonEndTurn, "", "")
			require.NoError(t, a.messages.Update(t.Context(), row.Clone()))
		}
		rows = append(rows, row)
	}
	require.NoError(t, a.messages.SetPinned(t.Context(), sid, rows[2].ID, true))
	ids := make([]any, 4)
	for i := range 4 {
		ids[i] = rows[i].ID
	}
	_, err := conn.ExecContext(t.Context(), `UPDATE messages SET created_at = created_at - 100 WHERE id IN (?, ?, ?, ?)`, ids...)
	require.NoError(t, err)
	return rows[1].ID
}

func assertPinnedToolResultIsUserText(t *testing.T, body string) {
	t.Helper()
	var request struct {
		Messages []struct {
			Role      string            `json:"role"`
			Content   json.RawMessage   `json:"content"`
			ToolCalls []json.RawMessage `json:"tool_calls"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &request))
	var projected []string
	for _, msg := range request.Messages {
		require.NotEqual(t, "tool", msg.Role, "the provider must not receive an orphan tool-result block")
		require.Empty(t, msg.ToolCalls, "the provider must not receive an orphan assistant tool call")
		if msg.Role != "user" {
			continue
		}
		var text string
		if err := json.Unmarshal(msg.Content, &text); err == nil {
			projected = append(projected, text)
			continue
		}
		var parts []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if err := json.Unmarshal(msg.Content, &parts); err == nil {
			for _, part := range parts {
				if part.Type == "text" {
					projected = append(projected, part.Text)
				}
			}
		}
	}
	var matching []string
	for _, text := range projected {
		if strings.Contains(text, `Pinned tool result from "probe_tool":`) {
			matching = append(matching, text)
		}
	}
	require.Len(t, matching, 1, "the pinned tool result is projected once as user text naming the tool")
	require.Equal(t, 1, strings.Count(matching[0], "PINNED-RESULT-UNIQUE"))
	require.Equal(t, 1, strings.Count(body, "PINNED-RESULT-UNIQUE"), "the result marker appears exactly once in the full provider request")
	require.NotContains(t, body, "unpinned-call-id", "the deleted call must not be sent")
}

// Breaking edit: remove the pinned results from PreparePrompt.
func TestManualCompactionProjectsPinnedToolResultAfterDeletingCall(t *testing.T) {
	srv, requests := pinnedToolResultCompactionServer(t)
	a, sid, _, conn := compactionFixture(t, srv)
	callID := seedPinnedToolResultCompaction(t, a, sid, conn)
	require.NoError(t, a.Summarize(t.Context(), sid, a.testBuildSummarizeSnapshot()))
	_, err := a.messages.Get(t.Context(), sid, callID)
	require.Error(t, err, "manual compaction deletes the unpinned call")
	got, err := a.messages.List(t.Context(), sid)
	require.NoError(t, err)
	var pinnedResultFound bool
	for _, row := range got {
		if row.Role != message.Tool || !row.Pinned {
			continue
		}
		for _, result := range row.ToolResults() {
			if strings.Contains(result.Content, "PINNED-RESULT-UNIQUE") {
				pinnedResultFound = true
			}
		}
	}
	require.True(t, pinnedResultFound)
	_, err = a.Run(t.Context(), SessionAgentCall{SessionID: sid, Prompt: "continue", MaxOutputTokens: 100})
	require.NoError(t, err)
	gotRequests := requests()
	require.Len(t, gotRequests, 2, "one compaction call and one real session-agent call")
	assertPinnedToolResultIsUserText(t, gotRequests[1])
}

// Breaking edit: remove the pinned results from PreparePrompt.
func TestSilentCompactionProjectsPinnedToolResultAfterDeletingCall(t *testing.T) {
	srv, requests := pinnedToolResultCompactionServer(t)
	a, sid, model, conn := compactionFixture(t, srv)
	callID := seedPinnedToolResultCompaction(t, a, sid, conn)
	require.NoError(t, a.runSummarizeSilent(t.Context(), sid, fantasy.ProviderOptions{}, model, ""))
	_, err := a.messages.Get(t.Context(), sid, callID)
	require.Error(t, err, "silent compaction deletes the unpinned call")
	got, err := a.messages.List(t.Context(), sid)
	require.NoError(t, err)
	var pinnedResultFound bool
	for _, row := range got {
		if row.Role != message.Tool || !row.Pinned {
			continue
		}
		for _, result := range row.ToolResults() {
			if strings.Contains(result.Content, "PINNED-RESULT-UNIQUE") {
				pinnedResultFound = true
			}
		}
	}
	require.True(t, pinnedResultFound)
	_, err = a.Run(t.Context(), SessionAgentCall{SessionID: sid, Prompt: "continue", MaxOutputTokens: 100})
	require.NoError(t, err)
	gotRequests := requests()
	require.Len(t, gotRequests, 2, "one compaction call and one real session-agent call")
	assertPinnedToolResultIsUserText(t, gotRequests[1])
}

func TestCompactionRetriesDiscardAbandonedSummaryText(t *testing.T) {
	for _, silent := range []bool{false, true} {
		name := "manual"
		if silent {
			name = "silent"
		}
		t.Run(name, func(t *testing.T) {
			srv, calls := compactionRetryServer(t)
			a, sid, model, _ := compactionFixture(t, srv)
			for i := 0; i < 8; i++ {
				role := message.User
				if i%2 == 1 {
					role = message.Assistant
				}
				_, err := a.messages.Create(t.Context(), sid, message.CreateMessageParams{Role: role, Parts: []message.ContentPart{message.TextContent{Text: fmt.Sprintf("old-%d", i)}}})
				require.NoError(t, err)
			}
			var err error
			if silent {
				err = a.runSummarizeSilent(t.Context(), sid, fantasy.ProviderOptions{}, model, "")
			} else {
				err = a.runSummarizeBody(t.Context(), sid, fantasy.ProviderOptions{}, model, "")
			}
			require.NoError(t, err)
			require.GreaterOrEqual(t, calls.Load(), int64(2))
			sess, err := a.sessions.Get(t.Context(), sid)
			require.NoError(t, err)
			summary, err := a.messages.Get(t.Context(), sess.ID, sess.SummaryMessageID)
			require.NoError(t, err)
			require.Equal(t, "final summary", summary.Content().Text)
			require.NotContains(t, summary.Content().Text, "abandoned")
			require.Equal(t, "final reasoning", summary.FullReasoningText())
			require.NotContains(t, summary.FullReasoningText(), "abandoned")
		})
	}
}

// Break: remove validateSummaryResult from compaction paths; for tool-call, remove StopWhen: oneSummaryStep.
func TestInvalidSummaryResultsDoNotReplacePersistedHistory(t *testing.T) {
	for _, mode := range []string{"standalone", "cached-prefix", "silent", "recovery"} {
		for _, outcome := range []string{"length", "filter", "blank", "unknown-finish", "tool-call"} {
			t.Run(mode+"/"+outcome, func(t *testing.T) {
				srv, calls, cachedPrefixCalls, cachedPrefixBody := invalidSummaryServer(t, outcome)
				prefix := ""
				var lm fantasy.LanguageModel
				if mode == "cached-prefix" {
					prefix = "CACHE_PREFIX_SENTINEL_UNIQUE"
					provider, providerErr := openaicompat.New(
						openaicompat.WithName("anthropic"),
						openaicompat.WithBaseURL(srv.URL),
						openaicompat.WithAPIKey("probe"),
					)
					require.NoError(t, providerErr)
					var modelErr error
					lm, modelErr = provider.LanguageModel(t.Context(), "probe")
					require.NoError(t, modelErr)
				} else {
					lm = languageModelFromServer(t, srv)
				}
				a, env, model, sessionID, original := invalidSummaryFixture(t, lm)
				before, err := env.sessions.Get(t.Context(), sessionID)
				require.NoError(t, err)

				compactErr := runInvalidSummaryCompaction(t, a, model, sessionID, original, mode)
				require.ErrorIs(t, compactErr, turnstep.IncompleteSummaryError())
				require.Contains(t, compactErr.Error(), model.Model.Model())
				paid := int64(1)
				if mode == "cached-prefix" && (outcome == "blank" || outcome == "tool-call") {
					paid = 2 // one standalone request replaces a reply without text
				}
				require.EqualValues(t, paid, calls.Load(), "the number of paid attempts is bounded")
				if mode == "cached-prefix" {
					require.EqualValues(t, 1, cachedPrefixCalls.Load(), "the cached prefix request runs once")
					require.Contains(t, cachedPrefixBody(), prefix, "the actual request contains the unique cached system prefix")
				}

				// Check failed commit and usage against a newly opened real store.
				require.NoError(t, db.Release(env.dbDir))
				conn, reopenErr := db.Connect(t.Context(), env.dbDir)
				require.NoError(t, reopenErr)
				env.conn = conn
				env.sessions = coresession.NewService(db.New(conn), conn)
				env.messages = message.NewService(db.New(conn))
				a.sessions, a.messages = env.sessions, env.messages

				after, getErr := env.sessions.Get(t.Context(), sessionID)
				require.NoError(t, getErr)
				require.Equal(t, original[0].ID, after.SummaryMessageID)
				got, listErr := env.messages.List(t.Context(), sessionID)
				require.NoError(t, listErr)
				require.Equal(t, messageIDs(original), messageIDs(got))
				for i := range original {
					require.Equal(t, original[i].Role, got[i].Role)
					require.Equal(t, original[i].Content().Text, got[i].Content().Text)
				}
				for _, row := range got {
					require.False(t, row.IsSummaryMessage && row.ID != original[0].ID, "no failed draft is persisted")
				}
				require.InDelta(t, before.OwnCost+0.00004*float64(paid), after.OwnCost, 1e-12, "every paid attempt is charged once")
			})
		}
	}
}

// Break: stop accepting raw eos as a successful summary finish.
func TestRawEOSSummaryIsAccepted(t *testing.T) {
	srv, calls, _, _ := invalidSummaryServer(t, "eos")
	a, env, model, sessionID, original := invalidSummaryFixture(t, languageModelFromServer(t, srv))
	require.NoError(t, runInvalidSummaryCompaction(t, a, model, sessionID, original, "standalone"))
	require.EqualValues(t, 1, calls.Load())
	after, err := env.sessions.Get(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotEmpty(t, after.SummaryMessageID)
	require.NotEqual(t, original[0].ID, after.SummaryMessageID)
	summary, err := env.messages.Get(t.Context(), sessionID, after.SummaryMessageID)
	require.NoError(t, err)
	require.Equal(t, "accepted summary", summary.Content().Text)
	require.InDelta(t, 0.25004, after.OwnCost, 1e-12)
}

// Break: delete the draft in RunSummarizeSilentForRecovery only when the context was canceled.
func TestFailedSilentSummaryLeavesNoDraft(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":{"message":"refused"}}`, http.StatusBadRequest)
	}))
	t.Cleanup(srv.Close)
	a, env, model, sessionID, original := invalidSummaryFixture(t, languageModelFromServer(t, srv))
	require.Error(t, runInvalidSummaryCompaction(t, a, model, sessionID, original, "silent"))
	got, err := env.messages.List(t.Context(), sessionID)
	require.NoError(t, err)
	require.Equal(t, messageIDs(original), messageIDs(got))
}

func invalidSummaryServer(t *testing.T, outcome string) (*httptest.Server, *atomic.Int64, *atomic.Int64, func() string) {
	t.Helper()
	var calls, cachedPrefixCalls atomic.Int64
	var cachedPrefixMu sync.Mutex
	var cachedPrefixBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "CACHE_PREFIX_SENTINEL_UNIQUE") {
			cachedPrefixCalls.Add(1)
			cachedPrefixMu.Lock()
			cachedPrefixBody = string(body)
			cachedPrefixMu.Unlock()
		}
		calls.Add(1)
		content, finish := "incomplete summary", `"stop"`
		switch outcome {
		case "length":
			finish = `"length"`
		case "filter":
			finish = `"content_filter"`
		case "blank":
			content = " \t\n"
		case "unknown-finish":
			finish = `"future_provider_reason"`
		case "eos":
			content, finish = "accepted summary", `"eos"`
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if outcome == "tool-call" {
			finish = `"tool_calls"`
			_, _ = fmt.Fprint(w, "data: {\"id\":\"summary\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"probe\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":\"call_0\",\"type\":\"function\",\"function\":{\"name\":\"bash\",\"arguments\":\"{}\"}}]},\"finish_reason\":null}]}\n\n")
		}
		_, _ = fmt.Fprintf(w, "data: {\"id\":\"summary\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"probe\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":%q},\"finish_reason\":null}]}\n\n", content)
		_, _ = fmt.Fprintf(w, "data: {\"id\":\"summary\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"probe\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":%s}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2,\"total_tokens\":12}}\n\n", finish)
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	return srv, &calls, &cachedPrefixCalls, func() string {
		cachedPrefixMu.Lock()
		defer cachedPrefixMu.Unlock()
		return cachedPrefixBody
	}
}

func invalidSummaryFixture(t *testing.T, lm fantasy.LanguageModel) (*sessionAgent, fakeEnv, Model, string, []message.Message) {
	t.Helper()
	env := testEnv(t)
	var err error
	model := Model{
		Model: lm,
		CatwalkCfg: catwalk.Model{
			ID: "probe", ContextWindow: 200000, DefaultMaxTokens: 1000,
			CostPer1MIn: 2, CostPer1MOut: 10,
		},
		ModelCfg: config.SelectedModel{Provider: lm.Provider(), Model: lm.Model()},
	}
	a := NewSessionAgent(SessionAgentOptions{
		SmartModel: model, FastModel: model, SystemPrompt: "probe", Tools: []fantasy.AgentTool{},
		Sessions: env.sessions, Messages: env.messages, DisableAutoSummarize: true,
	}).(*sessionAgent)
	sess, err := env.sessions.Create(t.Context(), "invalid summary regression")
	require.NoError(t, err)
	_, err = env.sessions.IncrementCost(t.Context(), sess.ID, 0.25)
	require.NoError(t, err)
	prior, err := env.messages.Create(t.Context(), sess.ID, message.CreateMessageParams{
		Role: message.User, Hidden: true, IsSummaryMessage: true,
		Parts: []message.ContentPart{message.TextContent{Text: "prior active summary"}},
	})
	require.NoError(t, err)
	require.NoError(t, env.sessions.SetSummaryAndUsage(t.Context(), sess.ID, prior.ID, 0, 0))
	original := []message.Message{prior}
	for i := 0; i < 8; i++ {
		role := message.User
		if i%2 == 1 {
			role = message.Assistant
		}
		row, createErr := env.messages.Create(t.Context(), sess.ID, message.CreateMessageParams{
			Role: role, Parts: []message.ContentPart{message.TextContent{Text: fmt.Sprintf("persisted history %d", i)}},
		})
		require.NoError(t, createErr)
		if role == message.Assistant {
			row.AddFinish(message.FinishReasonEndTurn, "", "")
			require.NoError(t, env.messages.Update(t.Context(), row.Clone()))
		}
		original = append(original, row)
	}
	return a, env, model, sess.ID, original
}

func runInvalidSummaryCompaction(t *testing.T, a *sessionAgent, model Model, sessionID string, original []message.Message, mode string) error {
	t.Helper()
	switch mode {
	case "standalone":
		return a.runSummarizeBody(t.Context(), sessionID, fantasy.ProviderOptions{}, model, "")
	case "cached-prefix":
		history, err := a.getSessionMessages(t.Context(), coresession.Session{ID: sessionID, SummaryMessageID: original[0].ID})
		if err != nil {
			return err
		}
		prepared, _ := a.preparePrompt(history, nil, model.Model.Provider())
		sent := append([]fantasy.Message{fantasy.NewSystemMessage("CACHE_PREFIX_SENTINEL_UNIQUE")}, prepared...)
		prefix := promptcache.CapturePrefix(model.ModelCfg.Provider, model.ModelCfg.Model, sent, nil, nil, nil)
		a.turnBudget.RememberPrefix(sessionID, prefix)
		return a.runSummarizeBody(t.Context(), sessionID, fantasy.ProviderOptions{}, model, "")
	case "silent":
		return a.runSummarizeSilent(t.Context(), sessionID, fantasy.ProviderOptions{}, model, "")
	case "recovery":
		userID := original[5].ID
		state := &agentcall.CodexRecoveryState{UserID: userID, MaxTokens: 100000, TargetModel: model, TargetMaxOutput: 1000}
		return a.runSummarizeSilentForRecovery(t.Context(), sessionID, fantasy.ProviderOptions{}, model, "", userID, 1000, state)
	default:
		return fmt.Errorf("unknown compaction mode %q", mode)
	}
}
