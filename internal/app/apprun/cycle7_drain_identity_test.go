// C7: the drain-identity and live-event unit probes moved from the root
// app package into the RunLoop's own package (design §5, C7 test moves);
// bodies verbatim apart from the package-required spellings.

package apprun

import (
	"bytes"
	"io"
	"testing"

	"github.com/PHPCraftdream/rush/internal/agent"
	"github.com/PHPCraftdream/rush/internal/kit/sync/pubsub"
	runq "github.com/PHPCraftdream/rush/internal/session/run/sessionrun"
	coresession "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/stretchr/testify/require"
	"sync"
)

func TestDrainIdentityRequiresExecutedOwnedAttempt(t *testing.T) {
	loop := &RunLoop{}
	original := agent.NewCallResultRecorder()
	originalID := "original"
	original.Capture()(originalID)
	loop.callResultRec = original
	loop.eventOwner = original

	noWork := agent.NewCallResultRecorder()
	noWork.Capture()("unconfirmed")
	require.False(t, loop.adoptDrainIdentity(DrainCompletion{
		Result: runq.DrainNoWork, Recorder: noWork, OriginalOwner: original,
		AssistantIDs:        map[string]struct{}{"unconfirmed": {}},
		TerminalAssistantID: "unconfirmed",
	}))
	require.Same(t, original, loop.callResultRec)
	require.Same(t, original, loop.eventOwner)
	emptyComplete := agent.NewCallResultRecorder()
	require.False(t, loop.adoptDrainIdentity(DrainCompletion{
		Result: runq.DrainComplete, Recorder: emptyComplete, OriginalOwner: original,
		AssistantIDs:        map[string]struct{}{"missing": {}},
		TerminalAssistantID: "missing",
	}))
	require.Same(t, original, loop.callResultRec)
	require.False(t, loop.adoptDrainIdentity(DrainCompletion{
		Result: runq.DrainPartial, Recorder: noWork, OriginalOwner: original,
	}))
	require.Same(t, original, loop.callResultRec)

	queued := agent.NewCallResultRecorder()
	queued.Capture()("earlier-queued-call")
	lateCallback := queued.Capture()
	queued.BeginCall()
	lateCallback("late-earlier-queued-call")
	queued.RecordConfirmed("assistant-tool-step")
	queued.RecordConfirmed("completed-continuation")
	require.True(t, loop.adoptDrainIdentity(DrainCompletion{
		Result: runq.DrainComplete, Recorder: queued, OriginalOwner: original,
		AssistantIDs:        map[string]struct{}{"assistant-tool-step": {}, "completed-continuation": {}},
		TerminalAssistantID: "completed-continuation",
	}))
	require.Equal(t, "completed-continuation", loop.callResultRec.Resolve())
	require.True(t, loop.eventOwner.Owns("assistant-tool-step"))
	require.True(t, loop.eventOwner.Owns("completed-continuation"))
	require.False(t, loop.callResultRec.Owns("earlier-queued-call"))
	loop.callResultRec.Seal()
	queued.Capture()("late-after-completion")
	require.False(t, loop.callResultRec.Owns("late-after-completion"))
}

func TestDrainIdentityRejectsForeignAndMismatchedConfirmedRows(t *testing.T) {
	original := agent.NewCallResultRecorder()
	original.Capture()("original")
	loop := &RunLoop{callResultRec: original, eventOwner: original}
	drained := agent.NewCallResultRecorder()
	drained.RecordConfirmed("actual")
	drained.RecordConfirmed("resolved-elsewhere")

	require.False(t, loop.adoptDrainIdentity(DrainCompletion{
		Result: runq.DrainComplete, Recorder: drained, OriginalOwner: original,
		AssistantIDs:        map[string]struct{}{"foreign": {}, "resolved-elsewhere": {}},
		TerminalAssistantID: "resolved-elsewhere",
	}))
	require.Same(t, original, loop.callResultRec)
	require.False(t, loop.adoptDrainIdentity(DrainCompletion{
		Result: runq.DrainComplete, Recorder: drained, OriginalOwner: original,
		AssistantIDs:        map[string]struct{}{"actual": {}},
		TerminalAssistantID: "actual",
	}))
	require.Same(t, original, loop.callResultRec)
	require.Same(t, original, loop.eventOwner)

	mismatched := agent.NewCallResultRecorder()
	mismatched.RecordConfirmed("actual")
	mismatched.RecordConfirmed("late-or-foreign")
	require.False(t, loop.adoptDrainIdentity(DrainCompletion{
		Result: runq.DrainComplete, Recorder: mismatched, OriginalOwner: original,
		AssistantIDs:        map[string]struct{}{"actual": {}},
		TerminalAssistantID: "actual",
	}))
	require.Same(t, original, loop.eventOwner)
}

func TestDrainIdentityKeepsAllAssistantRowsForLiveEvents(t *testing.T) {
	recorder := agent.NewCallResultRecorder()
	recorder.RecordConfirmed("assistant-tool-step")
	recorder.RecordConfirmed("assistant-final")
	loop := &RunLoop{sess: coresession.Session{ID: "session"}, mode: RunModeStream, stopSpinner: func() {}}
	loop.eventOwner = recorder
	loop.seenToolCalls = make(map[string]bool)
	loop.toolCallCounts = make(map[string]int)
	loop.messageReadBytes = make(map[string]int)
	var output bytes.Buffer
	loop.stdout = &output
	loop.stderr = io.Discard
	for _, item := range []struct {
		id   string
		text string
		call string
	}{
		{id: "assistant-tool-step", text: "step", call: "edit"},
		{id: "assistant-final", text: "final", call: "view"},
	} {
		loop.handleMessageEvent(pubsub.Event[message.Message]{Payload: message.Message{
			ID: item.id, SessionID: "session", Role: message.Assistant,
			Parts: []message.ContentPart{message.TextContent{Text: item.text}, message.ToolCall{ID: item.id + "-call", Name: item.call}},
		}})
	}
	require.Equal(t, "stepfinal", output.String())
	require.Equal(t, map[string]int{"edit": 1, "view": 1}, loop.toolCallCounts)
}

func TestDrainIdentityProcessesToolRowBeforeCompletion(t *testing.T) {
	original := agent.NewCallResultRecorder()
	original.Capture()("original")
	recorder := agent.NewCallResultRecorder()
	loop := &RunLoop{
		sess:             coresession.Session{ID: "session"},
		mode:             RunModeStream,
		stopSpinner:      func() {},
		stdout:           &bytes.Buffer{},
		stderr:           io.Discard,
		seenToolCalls:    make(map[string]bool),
		toolCallCounts:   make(map[string]int),
		messageReadBytes: make(map[string]int),
		callResultRec:    original,
		eventOwner:       recorder,
	}
	toolRow := "assistant-tool-step"
	recorder.RecordConfirmed(toolRow)
	require.NoError(t, loop.handleMessageEvent(pubsub.Event[message.Message]{Payload: message.Message{
		ID: toolRow, SessionID: "session", Role: message.Assistant,
		Parts: []message.ContentPart{message.TextContent{Text: "working"}, message.ToolCall{ID: "tool-call", Name: "edit"}},
	}}))
	require.Equal(t, "working", loop.stdout.(*bytes.Buffer).String())
	require.Equal(t, map[string]int{"edit": 1}, loop.toolCallCounts)

	finalID := "assistant-final"
	recorder.RecordConfirmed(finalID)
	require.True(t, loop.adoptDrainIdentity(DrainCompletion{
		Result: runq.DrainComplete, Recorder: recorder, OriginalOwner: original,
		AssistantIDs: map[string]struct{}{toolRow: {}, finalID: {}}, TerminalAssistantID: finalID,
	}))
	require.True(t, loop.eventOwner.Owns(toolRow))
	require.True(t, loop.eventOwner.Owns(finalID))
}

func TestDrainIdentityConfirmsTerminalIDAfterFullSet(t *testing.T) {
	for attempt := range 100 {
		recorder := agent.NewCallResultRecorder()
		confirmed := make(map[string]struct{})
		ids := map[string]struct{}{"assistant-tool-step": {}, "assistant-terminal": {}}
		terminal := RecordDrainAssistantIDs(&sync.Mutex{}, recorder, confirmed, nil, ids, "assistant-terminal")
		require.Equal(t, "assistant-terminal", terminal)
		require.Equal(t, "assistant-terminal", recorder.Resolve(), "attempt %d", attempt)
		require.True(t, recorder.Owns("assistant-tool-step"))
		require.True(t, recorder.Owns("assistant-terminal"))
		loop := &RunLoop{}
		require.True(t, loop.adoptDrainIdentity(DrainCompletion{
			Result: runq.DrainComplete, Recorder: recorder,
			AssistantIDs: ids, TerminalAssistantID: terminal,
		}))
	}

	missingTerminal := agent.NewCallResultRecorder()
	confirmed := make(map[string]struct{})
	terminal := RecordDrainAssistantIDs(&sync.Mutex{}, missingTerminal, confirmed, nil,
		map[string]struct{}{"assistant-tool-step": {}}, "assistant-terminal")
	require.Empty(t, terminal)
	require.False(t, (&RunLoop{}).adoptDrainIdentity(DrainCompletion{
		Result: runq.DrainComplete, Recorder: missingTerminal,
		AssistantIDs: map[string]struct{}{"assistant-tool-step": {}}, TerminalAssistantID: "assistant-terminal",
	}))
}

func TestLiveMessageEventsIgnoreForeignOwner(t *testing.T) {
	loop := &RunLoop{sess: coresession.Session{ID: "session"}, mode: RunModeStream, stopSpinner: func() {}}
	loop.eventOwner = agent.NewCallResultRecorder()
	loop.eventOwner.Capture()("owned")
	loop.seenToolCalls = make(map[string]bool)
	loop.toolCallCounts = make(map[string]int)
	loop.messageReadBytes = make(map[string]int)
	var output bytes.Buffer
	loop.stdout = &output
	loop.stderr = io.Discard
	loop.handleMessageEvent(pubsub.Event[message.Message]{Payload: message.Message{
		ID: "foreign", SessionID: "session", Role: message.Assistant,
		Parts: []message.ContentPart{message.TextContent{Text: "foreign"}, message.ToolCall{ID: "foreign-call", Name: "bash"}},
	}})
	loop.handleMessageEvent(pubsub.Event[message.Message]{Payload: message.Message{
		ID: "owned", SessionID: "session", Role: message.Assistant,
		Parts: []message.ContentPart{message.TextContent{Text: "owned"}, message.ToolCall{ID: "owned-call", Name: "view"}},
	}})
	require.Equal(t, "owned", output.String())
	require.Equal(t, map[string]int{"view": 1}, loop.toolCallCounts)
}
