package sessstate

// Revert-check documentation, one behavior per test:
//   - TestWhyStall_FreshPulseUnchanged: a fresh heartbeat on a running
//     session must NOT produce a STALLED line.
//   - TestWhyStall_StalePulseOpenTool: a >10min-stale heartbeat with a live
//     holder and an unanswered assistant tool call must print a STALLED
//     first line naming the tool and its age.
//   - TestWhyStall_StalePulseNoOpenTools: a >10min-stale heartbeat with a
//     live holder and no open tool calls must print "no open tool calls".
//   - TestWhyStall_BashArgsHidden: an open bash tool call's arguments must
//     never appear anywhere in the output ("(args hidden)" instead).
//   - TestWhyStall_ExecutingToolIsNamed: a call with complete arguments and
//     no result is open.
//   - TestWhyStall_AnsweredCallIsNotOpen: a call with a result is not.
//   - TestWhyStall_EarlierStepCallIgnored: an unanswered call of an earlier
//     assistant message is not open.

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/PHPCraftdream/rush/internal/app"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdtest"
	session "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// executingCall is a call as onToolCall persists it before the tool runs.
func executingCall(id, name, input string) message.ToolCall {
	return message.ToolCall{ID: id, Name: name, Input: input, Finished: true}
}

// seedWhyStallFixture builds a running session (live holder PID, held lock at
// mtimeAge old) with the given assistant tool-call parts and no results.
func seedWhyStallFixture(t *testing.T, mtimeAge time.Duration, calls ...message.ToolCall) (*app.App, string, string) {
	t.Helper()
	conn, q := cmdtest.NewSessionFactsTestDB(t)
	dataDir := t.TempDir()
	s := session.NewService(q, conn)
	m := message.NewService(q)

	sess, err := s.Create(context.Background(), "stalled turn")
	require.NoError(t, err)

	addWhyStallStep(t, m, sess.ID, calls...)

	lockPath := cmdtest.WriteLockFileAt(t, dataDir, sess.ID, os.Getpid())
	cmdtest.AgeLock(t, lockPath, mtimeAge)

	a := &app.App{Messages: m, Sessions: s, DB: func() *sql.DB { return conn }}
	a.SetDataDirForTest(dataDir)
	return a, dataDir, sess.ID
}

// addWhyStallStep writes one step the way a turn does: an empty assistant
// message, then an update per call.
func addWhyStallStep(t *testing.T, m message.Service, sessionID string, calls ...message.ToolCall) {
	t.Helper()
	msg, err := m.Create(context.Background(), sessionID, message.CreateMessageParams{
		Role:  message.Assistant,
		Parts: []message.ContentPart{},
	})
	require.NoError(t, err)
	for _, c := range calls {
		msg.AddToolCall(c)
		require.NoError(t, m.Update(context.Background(), msg.Clone()))
	}
}

// whyStallHeader returns the first line of `sessions why`.
func whyStallHeader(t *testing.T, a *app.App, dataDir, id string) string {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, explainSessionStatus(context.Background(), a, dataDir, id, &buf))
	line := strings.SplitN(buf.String(), "\n", 2)[0]
	require.True(t, strings.HasPrefix(line, "STALLED "), "got: %q", line)
	return line
}

func TestWhyStall_ExecutingToolIsNamed(t *testing.T) {
	a, dataDir, id := seedWhyStallFixture(t, 11*time.Minute,
		executingCall("call_b1", "bash", `{"command":"sleep 900"}`))
	line := whyStallHeader(t, a, dataDir, id)
	require.Contains(t, line, "<bash> <call_b1> open")
	require.NotContains(t, line, "no open tool calls")
}

func TestWhyStall_AnsweredCallIsNotOpen(t *testing.T) {
	a, dataDir, id := seedWhyStallFixture(t, 11*time.Minute,
		executingCall("call_done", "view", `{"path":"x"}`),
		executingCall("call_run", "bash", `{}`))
	_, err := a.Messages.Create(context.Background(), id, message.CreateMessageParams{
		Role:  message.Tool,
		Parts: []message.ContentPart{message.ToolResult{ToolCallID: "call_done", Name: "view", Content: "ok"}},
	})
	require.NoError(t, err)
	line := whyStallHeader(t, a, dataDir, id)
	require.Contains(t, line, "call_run")
	require.NotContains(t, line, "call_done")
}

func TestWhyStall_EarlierStepCallIgnored(t *testing.T) {
	a, dataDir, id := seedWhyStallFixture(t, 11*time.Minute,
		executingCall("call_orphan", "bash", `{}`))
	addWhyStallStep(t, a.Messages, id, executingCall("call_run", "bash", `{}`))
	line := whyStallHeader(t, a, dataDir, id)
	require.Contains(t, line, "call_run")
	require.NotContains(t, line, "call_orphan")
}

func TestWhyStall_FreshPulseUnchanged(t *testing.T) {
	a, dataDir, id := seedWhyStallFixture(t, 0,
		executingCall("call_v1", "view", `{"path":"x"}`))
	var buf bytes.Buffer
	require.NoError(t, explainSessionStatus(context.Background(), a, dataDir, id, &buf))
	require.Contains(t, buf.String(), "status: running")
	require.NotContains(t, buf.String(), "STALLED")
}

func TestWhyStall_StalePulseOpenTool(t *testing.T) {
	a, dataDir, id := seedWhyStallFixture(t, 11*time.Minute,
		executingCall("call_v1", "view", `{"path":"x"}`))
	var buf bytes.Buffer
	require.NoError(t, explainSessionStatus(context.Background(), a, dataDir, id, &buf))
	lines := strings.SplitN(buf.String(), "\n", 2)
	require.True(t, strings.HasPrefix(lines[0], "STALLED "), "first line must be the STALLED header, got: %q", lines[0])
	require.Contains(t, lines[0], "<view>")
	require.Contains(t, lines[0], "call_v1")
}

func TestWhyStall_StalePulseNoOpenTools(t *testing.T) {
	a, dataDir, id := seedWhyStallFixture(t, 11*time.Minute)
	var buf bytes.Buffer
	require.NoError(t, explainSessionStatus(context.Background(), a, dataDir, id, &buf))
	firstLine := strings.SplitN(buf.String(), "\n", 2)[0]
	require.True(t, strings.HasPrefix(firstLine, "STALLED "), "got: %q", firstLine)
	require.Contains(t, firstLine, "no open tool calls")
}

func TestWhyStall_BashArgsHidden(t *testing.T) {
	a, dataDir, id := seedWhyStallFixture(t, 11*time.Minute,
		executingCall("call_b1", "bash", `{"command":"rm -rf /tmp/SECRET_STUFF"}`))
	var buf bytes.Buffer
	require.NoError(t, explainSessionStatus(context.Background(), a, dataDir, id, &buf))
	out := buf.String()
	require.NotContains(t, out, "SECRET_STUFF")
	require.NotContains(t, out, "rm -rf")
	require.Contains(t, out, "<bash> <call_b1> open")
	require.Contains(t, out, "(args hidden)")
}

func TestTruncateStallSummaryCut(t *testing.T) {
	input := "a" + strings.Repeat("ё", 130)
	got := formatOpenToolCall(openToolCall{Name: "view", CallID: "call", Input: input})
	const prefix = "<view> <call> open 0s "
	summary, ok := strings.CutPrefix(got, prefix)
	require.True(t, ok)
	assert.Equal(t, "a"+strings.Repeat("ё", 78)+"…", summary)
	assert.NotContains(t, got, "�")
	assert.True(t, utf8.ValidString(got))
	assert.LessOrEqual(t, ansi.StringWidth(summary), 80)
}
