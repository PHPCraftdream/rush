// C7: the handleMessageEvent stderr-line probe moved into the RunLoop's
// own package; body verbatim apart from the package-required spellings.

package apprun

import (
	"bytes"
	"testing"

	"github.com/PHPCraftdream/rush/internal/agent"
	"github.com/PHPCraftdream/rush/internal/kit/sync/pubsub"
	coresession "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/stretchr/testify/require"
)

func TestHandleMessageEvent_GuardStopPrintsOneStderrLine(t *testing.T) {
	msg := func(id, finishMessage string) pubsub.Event[message.Message] {
		return pubsub.Event[message.Message]{Payload: message.Message{
			ID: id, SessionID: "session", Role: message.Assistant,
			Parts: []message.ContentPart{
				message.TextContent{Text: "stopped"},
				message.Finish{Reason: message.FinishReasonEndTurn, Message: finishMessage, Details: "d"},
			},
		}}
	}
	newLoop := func(id string) (*RunLoop, *bytes.Buffer) {
		stderr := &bytes.Buffer{}
		loop := &RunLoop{
			sess: coresession.Session{ID: "session"}, mode: RunModeTerse, stopSpinner: func() {},
			stdout: &bytes.Buffer{}, stderr: stderr,
			seenToolCalls: map[string]bool{}, toolCallCounts: map[string]int{}, messageReadBytes: map[string]int{},
		}
		recorder := agent.NewCallResultRecorder()
		recorder.Capture()(id)
		loop.eventOwner = recorder
		return loop, stderr
	}

	guardLoop, guardStderr := newLoop("guard-msg")
	require.NoError(t, guardLoop.handleMessageEvent(msg("guard-msg", agent.InTurnGuardStopTitle)))
	require.Equal(t, 1, bytes.Count(guardStderr.Bytes(), []byte("in-turn progress guard")),
		"one stderr line for the turn the guard stopped")
	require.Contains(t, guardStderr.String(), agent.InTurnGuardStopTitle)
	require.Equal(t, agent.InTurnGuardStopTitle, guardLoop.finalErrTitle,
		"the finish title still reaches the envelope")

	plainLoop, plainStderr := newLoop("plain-msg")
	require.NoError(t, plainLoop.handleMessageEvent(msg("plain-msg", "done")))
	require.Empty(t, plainStderr.String(), "an ordinary finish prints nothing")
}
