// Held-вопрос отклоняет resume до bind; ответ через inject освобождает исходный Run.
// Bind-spy превращает удаление guard в assertion failure, а не panic stub-agent.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/provider/cliprovider"
	"github.com/PHPCraftdream/rush/internal/agent/provider/cliprovider/cliptool"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchexec/childagent/state"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchlife"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/modelkit"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/toolwrap"
	"github.com/PHPCraftdream/rush/internal/agent/tools"
	"github.com/PHPCraftdream/rush/internal/session"
	"github.com/PHPCraftdream/rush/internal/session/batch/resume"
	"github.com/PHPCraftdream/rush/internal/session/jobbatch"
	"github.com/PHPCraftdream/rush/internal/session/state/sessionnotice"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/stretchr/testify/require"
)

func TestResumeOfHeldQuestionChildRefusedBeforeBind(t *testing.T) {
	tl := newQuestionTestTimeline(t)
	ctx := context.Background()
	env := newQuestionInstall(t)
	root := env.submitAgentRoot()
	tl.addf("agent root submitted")

	// 1. Wait for the pending child_question notice; parse it; re-parent the
	// child exactly like TestBatchInjectBridge_HappyPathReleasesHeldQuestion.
	var text string
	require.Eventually(t, func() bool {
		return env.conn.QueryRowContext(ctx,
			`SELECT text FROM session_notices WHERE owner = ?1 AND kind = ?2 AND delivery = 'pending'`,
			env.sessionID, session.NoticeKindChildQuestion).Scan(&text) == nil
	}, 5*time.Second, 5*time.Millisecond, "the held question is published")
	node, token, ok := parseBatchQuestionMarker(text)
	require.True(t, ok, "the notice carries the production marker: %q", text)
	tl.addf("question published: node=%s token=%d", node, token)
	var childID string
	require.NoError(t, env.conn.QueryRowContext(ctx,
		`SELECT id FROM sessions WHERE title = 'q8 child' LIMIT 1`).Scan(&childID))
	require.Equal(t, batchQuestionMarkerChild(text), childID)
	_, err := env.conn.ExecContext(ctx,
		`UPDATE sessions SET parent_session_id = ?1 WHERE id = ?2`, env.sessionID, childID)
	require.NoError(t, err)

	// 2. Coordinator with the live held-question route reader bound.
	coord, _ := newControlCoordinator(t)
	coord.sessions = env.sessions
	coord.messages = env.messages
	bindBatchNodeFacts(t, coord, env.conn, t.TempDir())

	// 3. FULL exact id: the guard refuses BEFORE any state mutation, with an
	// actionable message naming the exact inject_agent route. The resume
	// refusal path touches NOTHING from params.Agent (the refusal returns
	// before any model/driver use), so the zero-value stub only needs to
	// satisfy the SessionAgent interface.
	bindCalls := 0
	resumeCtx := context.WithValue(ctx, state.LifecycleContextKey{}, state.Lifecycle{
		BindChildSession: func(context.Context, string) error {
			bindCalls++
			return errors.New("unexpected bind behind held-question guard")
		},
	})
	resp, err := coord.runSubAgent(resumeCtx, subAgentParams{
		SessionID: env.sessionID, Agent: &controlStubAgent{},
		ResumeSessionID: childID,
	})
	require.NoError(t, err, "a held-question refusal is a tool error, not a Go error")
	require.True(t, resp.IsError, "the resume is refused with a tool error")
	tl.addf("full-id resume refused with the inject_agent hint")
	require.Contains(t, resp.Content, "inject_agent", "the refusal names the answer tool")
	require.Contains(t, resp.Content, childID, "the refusal names the exact child id")
	require.Contains(t, strings.ToLower(resp.Content), "held")
	require.Contains(t, resp.Content, node, "the refusal names the held batch node")

	// 3b. The CLI-turn surface of the SAME guard is covered by
	// TestCLIBridgeDetachedDelegationHeldQuestion below, which serves the
	// bridge over the production batch ingress-wrapped agent leaf instead
	// of a raw coord.agentTool bypass.

	// 4. Nothing happened behind the refusal: no driver registered, no new
	// run queued, the node is still live and the question still actionable.
	_, registered := coord.subAgentDrivers.Get(childID)
	require.False(t, registered, "no driver was registered behind the refusal")
	require.Equal(t, 1, env.leaf.runCount(), "no new generation was launched")
	var state string
	require.NoError(t, env.conn.QueryRowContext(ctx,
		`SELECT state FROM batch_nodes WHERE node_id = ?1 AND owner_session_id = ?2`,
		node, env.sessionID).Scan(&state))
	require.NotEqual(t, "completed", state, "the held node is still live")
	src, srcOK := coordinatorBatchCutoverFacts(coord).(batchlife.BatchHeldQuestionSource)
	require.True(t, srcOK)
	routes, rerr := src.ActionableHeldQuestions(ctx, env.sessionID)
	require.NoError(t, rerr)
	require.NotEmpty(t, routes, "the held question is STILL actionable")
	require.Equal(t, token, routes[0].Token, "the same incarnation is still held")
	tl.addf("routes still actionable, same token")

	// The mx-app incident shape: without the guard the resume would bind a
	// NEW delegation to the SAME child id and complete it with a false
	// empty outcome while the original hold stayed parked. Pin the
	// structural absence: exactly ONE root for the owner and exactly ONE
	// batch node naming the child (the original incarnation's).
	var rootCount int
	require.NoError(t, env.conn.QueryRowContext(ctx,
		`SELECT count(*) FROM batch_nodes WHERE owner_session_id = ?1 AND kind = 'batch' AND parent_id IS NULL`,
		env.sessionID).Scan(&rootCount))
	require.Equal(t, 1, rootCount, "the refused resume created NO new delegation root")
	var boundNodes int
	require.NoError(t, env.conn.QueryRowContext(ctx,
		`SELECT count(*) FROM batch_nodes WHERE owner_session_id = ?1 AND child_session_id = ?2`,
		env.sessionID, childID).Scan(&boundNodes))
	require.Equal(t, 1, boundNodes, "no second batch node was bound to the SAME child id")
	tl.addf("one root, one child-bound node: no new delegation behind the refusal")

	// The guard does not degrade after the first refusal: the SAME full-id
	// resume is refused again, with the same actionable route.
	resp2, err2 := coord.runSubAgent(resumeCtx, subAgentParams{
		SessionID: env.sessionID, Agent: &controlStubAgent{},
		ResumeSessionID: childID,
	})
	require.NoError(t, err2, "the second refusal is still a tool error, not a Go error")
	require.True(t, resp2.IsError, "the SECOND resume with the same full id is refused again")
	require.Zero(t, bindCalls, "held-question refusal must precede child binding")
	require.Contains(t, resp2.Content, "inject_agent", "the second refusal still names the answer tool")
	tl.addf("second full-id resume refused identically (guard idempotent)")

	// 5. Foreign-child safety: a resume of an UNINVOLVED session is not
	// refused by someone else's question.
	require.Equal(t, "", coord.batchHeldQuestionResumeRefusal(ctx, env.sessionID, "sess-not-involved"),
		"an uninvolved session id is never refused by another child's question")

	// 6. Capability-absent legacy: a coordinator without bound facts never
	// refuses — legacy resumes keep working.
	legacy, _ := newControlCoordinator(t)
	require.Equal(t, "", legacy.batchHeldQuestionResumeRefusal(ctx, "any-owner", "any-child"),
		"without the held-question capability the guard is inert")

	// 7. Correct answer through the sink releases the hold; afterwards the
	// guard no longer refuses a resume of the same child (legacy resume
	// behaviour after the question is gone is preserved).
	sink, serr := NewBatchHeldAnswerSink(env.conn, env.install.Runner)
	require.NoError(t, serr)
	SetCoordinatorBatchHeldAnswerSink(coord, sink)
	t.Cleanup(func() { SetCoordinatorBatchHeldAnswerSink(coord, nil) })
	out, ierr := coord.InjectAgent(ctx, env.sessionID, childID, "yes, proceed", false)
	require.NoError(t, ierr, "the bridge delivers the answer")
	require.Contains(t, out, "SAME batch execution")
	tl.addf("sink inject accepted; hold resolved")
	var doneToken int64
	require.Eventually(t, func() bool {
		return env.conn.QueryRowContext(ctx,
			`SELECT state, token FROM batch_nodes WHERE node_id = ?1 AND owner_session_id = ?2`,
			node, env.sessionID).Scan(&state, &doneToken) == nil && state == "completed"
	}, 5*time.Second, 5*time.Millisecond, "the answered incarnation settles completed")
	require.Equal(t, token, doneToken, "the incarnation token is unchanged")
	require.Equal(t, 1, env.leaf.runCount(), "the answer ran the EXISTING incarnation, not a new one")
	require.Equal(t, "", coord.batchHeldQuestionResumeRefusal(ctx, env.sessionID, childID),
		"the answered question no longer refuses a resume")

	// Still exactly one root and one child-bound node: the answer released
	// the ORIGINAL incarnation — no replacement delegation appeared at any
	// point (the mx-app false-success shape is structurally absent).
	require.NoError(t, env.conn.QueryRowContext(ctx,
		`SELECT count(*) FROM batch_nodes WHERE owner_session_id = ?1 AND kind = 'batch' AND parent_id IS NULL`,
		env.sessionID).Scan(&rootCount))
	require.Equal(t, 1, rootCount, "still exactly ONE delegation root after the release")
	require.NoError(t, env.conn.QueryRowContext(ctx,
		`SELECT count(*) FROM batch_nodes WHERE owner_session_id = ?1 AND child_session_id = ?2`,
		env.sessionID, childID).Scan(&boundNodes))
	require.Equal(t, 1, boundNodes, "still exactly ONE batch node bound to the child")
	tl.addf("post-release: root and bound-node counts unchanged")

	// The real-answer oracle: the ORIGINAL hold received the answer text
	// (not a false completed outcome of a new delegation).
	_, _, _, _, _, rawAnswer := env.leaf.snapshot()
	require.Equal(t, "yes, proceed", string(rawAnswer),
		"the ORIGINAL hold was answered through the correct inject, not a false completed outcome of a new delegation")
	tl.addf("leaf snapshot carries the real answer text")

	// Release hygiene mirrors TestBatchInjectBridge_HappyPathReleasesHeldQuestion.
	require.NoError(t, env.install.Runner.Release(ctx, root))
	env.releaseConstruction()
	require.Eventually(t, func() bool { return env.install.DiskBindings.ownerCount() == 0 },
		5*time.Second, time.Millisecond, "no provider owner remains")
}

// TestDurableHeldQuestionGuardsModelControlSurfaces is the production-guard
// test for the model control surfaces wired in this increment: inject_agent
// (interrupt and non-interrupt), resume_session_id refusal, await refusal and
// inspect_agent. The real store carries only the durable resume ledger row
// (no notice), so the assertions fail if any surface falls back to notice-only
// or mailbox behavior at W/A/unreadable; consumed C restores the legacy path.
// Revert: remove `RefuseDurableQuestionAction` from InjectAgent -> the W inject assertion fails.
// Revert: pass `DurableQuestionScopeChild` to HeldQuestionAwaitRefusal -> the owner-scope await assertion fails.
// Revert: remove the durable guard block in InspectAgent -> the W inspect awaiting_answer assertion fails.
func TestDurableHeldQuestionGuardsModelControlSurfaces(t *testing.T) {
	ctx := context.Background()
	coord, env := newControlCoordinator(t)
	owner, child := controlChild(t, env, "durable-held")
	otherChild, err := env.sessions.CreateTaskSession(ctx, owner+"$$c-durable-other", owner, "durable other")
	require.NoError(t, err)
	require.NotEqual(t, owner, child)

	const callID = "call-durable-held"
	const token int64 = 7
	rootID, nodeID := seedDelegation(t, env.conn, owner, callID, child, token)
	messages := message.NewService(db.New(env.conn))
	askMsg, err := messages.Create(ctx, child, message.CreateMessageParams{
		Role:  message.Assistant,
		Parts: []message.ContentPart{message.ToolCall{ID: "call-q", Name: "ask_question", Input: "{}", Finished: true}},
	})
	require.NoError(t, err)
	published, err := resume.Publish(ctx, env.conn, resume.Ask{
		RootID: rootID, NodeID: nodeID, OwnerSessionID: owner, Token: token, AttemptOrdinal: 1,
		ChildSessionID: child, AssistantMessageID: askMsg.ID, ToolCallID: "call-q",
		CallPosition: 0, QuestionText: "Which port?", RouteRevision: 1,
		RoutePrincipalKind: "human", RoutePrincipalID: "answerer", RouteReason: "initial",
		CreatedAt: time.Now().Unix(),
	})
	require.NoError(t, err)
	ref := published.Ref

	assertBlocked := func(stage string) {
		t.Helper()
		_, injectErr := coord.InjectAgent(ctx, owner, child, "generic inject", false)
		require.ErrorIs(t, injectErr, batchlife.ErrDurableQuestionOutstanding, stage+": non-interrupt inject refused")
		_, interruptErr := coord.InjectAgent(ctx, owner, child, "interrupt inject", true)
		require.ErrorIs(t, interruptErr, batchlife.ErrDurableQuestionOutstanding, stage+": interrupt inject refused")
		refusal := coord.batchHeldQuestionResumeRefusal(ctx, owner, child)
		require.NotEmpty(t, refusal, stage+": resume of the durable-held child refused")
		require.Contains(t, refusal, child, stage+": refusal names the exact child")
		require.Empty(t, coord.batchHeldQuestionResumeRefusal(ctx, owner, otherChild.ID),
			stage+": exact child scoping leaves another child resumable")
		awaitErr := coord.heldQuestionAwaitRefusal(ctx, owner)
		require.ErrorIs(t, awaitErr, batchlife.ErrBatchAwaitHeldQuestion, stage+": owner await refused")
		require.ErrorIs(t, awaitErr, batchlife.ErrDurableQuestionOutstanding, stage+": await names the durable ledger")
		require.NoError(t, coord.heldQuestionAwaitRefusal(ctx, "unrelated-owner"), stage+": another owner's await is unaffected")
		insp, inspectErr := coord.InspectAgent(ctx, owner, child)
		require.NoError(t, inspectErr, stage+": inspect remains read-only")
		require.Equal(t, "awaiting_answer", insp.Status, stage+": durable hold promotes inspect status")
		otherInsp, otherErr := coord.InspectAgent(ctx, owner, otherChild.ID)
		require.NoError(t, otherErr)
		require.NotEqual(t, "awaiting_answer", otherInsp.Status, stage+": durable hold stays child-scoped")
	}

	assertBlocked("W waiting_for_answer")

	_, err = resume.Accept(ctx, env.conn, resume.AnswerInput{
		Ref: ref, Text: "8080", ActorSessionID: "answerer", ActorKind: "human",
		RouteRevision: 1, AcceptedRevision: 1, AcceptedAt: time.Now().Unix(),
	})
	require.NoError(t, err)
	assertBlocked("A answered-unconsumed")

	toolMsg, err := messages.Create(ctx, child, message.CreateMessageParams{
		Role:  message.Tool,
		Parts: []message.ContentPart{message.ToolResult{ToolCallID: "call-q", Name: "ask_question", Content: "8080"}},
	})
	require.NoError(t, err)
	_, err = resume.Consume(ctx, env.conn, ref, toolMsg.ID, 5)
	require.NoError(t, err)

	out, injectErr := coord.InjectAgent(ctx, owner, child, "after consumed", false)
	require.NoError(t, injectErr, "C consumed restores the legacy generic inject path")
	require.NotEmpty(t, out)
	require.Empty(t, coord.batchHeldQuestionResumeRefusal(ctx, owner, child), "C consumed allows resume")
	require.NoError(t, coord.heldQuestionAwaitRefusal(ctx, owner), "C consumed allows await gate")
	insp, inspectErr := coord.InspectAgent(ctx, owner, child)
	require.NoError(t, inspectErr)
	require.NotEqual(t, "awaiting_answer", insp.Status, "C consumed clears the durable hold status")

	// Unreadable ledger state fails closed (nil writer in the production node
	// facts), never treated as absence.
	BindCoordinatorBatchCutoverFacts(coord, NewBatchCutoverNodeFacts(nil, nil, nil))
	_, injectErr = coord.InjectAgent(ctx, owner, child, "unreadable", false)
	require.ErrorIs(t, injectErr, batchlife.ErrDurableQuestionStateUnavailable)
	require.NotEmpty(t, coord.batchHeldQuestionResumeRefusal(ctx, owner, child))
	awaitErr := coord.heldQuestionAwaitRefusal(ctx, owner)
	require.ErrorIs(t, awaitErr, batchlife.ErrBatchAwaitHeldQuestion)
	require.ErrorIs(t, awaitErr, batchlife.ErrDurableQuestionStateUnavailable)
	_, inspectErr = coord.InspectAgent(ctx, owner, child)
	require.ErrorIs(t, inspectErr, batchlife.ErrDurableQuestionStateUnavailable)
}

// publishDurableQuestionRow seeds a live delegation of owner over child and a
// waiting durable question for it. No legacy notice exists, so notice-only
// readers see nothing.
func publishDurableQuestionRow(t *testing.T, env fakeEnv, owner, call, child string) resume.QuestionRef {
	t.Helper()
	ctx := context.Background()
	root, node := seedDelegation(t, env.conn, owner, call, child, 7)
	msg, err := message.NewService(db.New(env.conn)).Create(ctx, child, message.CreateMessageParams{Role: message.Assistant, Parts: []message.ContentPart{message.ToolCall{ID: "q", Name: "ask_question", Input: "{}", Finished: true}}})
	require.NoError(t, err)
	published, err := resume.Publish(ctx, env.conn, resume.Ask{RootID: root, NodeID: node, OwnerSessionID: owner, Token: 7, AttemptOrdinal: 1, ChildSessionID: child, AssistantMessageID: msg.ID, ToolCallID: "q", QuestionText: "which?", RouteRevision: 1, RoutePrincipalKind: "human", RoutePrincipalID: "a", RouteReason: "initial", CreatedAt: time.Now().Unix()})
	require.NoError(t, err)
	return published.Ref
}

// Real AwaitTasks for the owner and for a delegated worker: a durable
// question without any notice refuses at the first evaluation.
// Revert: drop the DurableQuestionCheck wiring in awaitTasksForBatchWorker ->
// the worker subtest blocks until the shrunk cap instead of refusing.
func TestAwaitTasksRefusesDurableQuestionWithoutNotice(t *testing.T) {
	ctx := context.Background()
	t.Run("owner", func(t *testing.T) {
		env, c := newAwaitWorkerEnv(t)
		bindBatchNodeFacts(t, c, env.conn, env.dbDir)
		awtBindControls(t, env, c)
		owner, child := controlChild(t, env, "await-owner")
		publishDurableQuestionRow(t, env, owner, "call-dq-owner", child)
		_, err := c.AwaitTasks(ctx, owner, "any", 0)
		require.ErrorIs(t, err, batchlife.ErrBatchAwaitHeldQuestion)
		require.ErrorIs(t, err, batchlife.ErrDurableQuestionOutstanding)
	})
	t.Run("worker", func(t *testing.T) {
		env, c := newAwaitWorkerEnv(t)
		bindBatchNodeFacts(t, c, env.conn, env.dbDir)
		awtBindControls(t, env, c)
		awtShrinkBlockCap(t, 300*time.Millisecond)
		worker := childSession(t, env, "call-dq-worker", "parent-dq-worker")
		grand, err := env.sessions.CreateTaskSession(ctx, "call-dq-grand", worker, "grand")
		require.NoError(t, err)
		publishDurableQuestionRow(t, env, worker, "call-dq-grand", grand.ID)
		res, err := c.AwaitTasks(ctx, worker, "any", 0)
		require.ErrorIs(t, err, batchlife.ErrBatchAwaitHeldQuestion)
		require.ErrorIs(t, err, batchlife.ErrDurableQuestionOutstanding)
		require.False(t, res.Blocked, "refused at the initial evaluation, not after the cap")
	})
}

// The child-and-text answer entry reaches the durable guard before the legacy
// sink: typed refusal, the question row stays waiting.
// Revert: drop the guard in AnswerBatchHeldQuestion -> the legacy sink runs
// and the call returns ErrBatchHeldAnswerNone instead of the typed refusal.
func TestAnswerBatchHeldQuestionRefusesDurableQuestion(t *testing.T) {
	ctx := context.Background()
	coord, env := newControlCoordinator(t)
	owner, child := controlChild(t, env, "answer-durable")
	ref := publishDurableQuestionRow(t, env, owner, "call-answer-durable", child)
	_, err := coord.AnswerBatchHeldQuestion(ctx, owner, child, "go")
	require.ErrorIs(t, err, batchlife.ErrDurableQuestionOutstanding)
	var phase string
	require.NoError(t, env.conn.QueryRowContext(ctx, `SELECT phase FROM batch_questions WHERE node_id=? AND logical_token=? AND question_seq=?`, ref.NodeID, ref.Token, ref.Sequence).Scan(&phase))
	require.Equal(t, resume.PhaseWaiting, phase, "the refused answer leaves the question waiting")
}

// pulledNoticeText renders one pulled notice's history message text.
func pulledNoticeText(t *testing.T, pulled []sessionnotice.PulledNotice) []string {
	t.Helper()
	texts := make([]string, 0, len(pulled))
	for _, p := range pulled {
		var b strings.Builder
		for _, part := range p.Message.Parts {
			if tc, ok := part.(message.TextContent); ok {
				b.WriteString(tc.Text)
			}
		}
		texts = append(texts, b.String())
	}
	return texts
}

// waitDetachedRootTerminal waits until one detached delegation root settles
// terminal and returns its terminal state. The structural NotifyAll root
// carries an EMPTY outcome_summary; the sole task node under it owns the
// refusal summary (batch_pull.go), so callers read that row separately.
func waitDetachedRootTerminal(t *testing.T, env *questionInstall, rootID string) string {
	t.Helper()
	var state string
	require.Eventually(t, func() bool {
		return env.conn.QueryRowContext(context.Background(),
			`SELECT state FROM batch_nodes WHERE node_id = ?1 AND owner_session_id = ?2`,
			rootID, env.sessionID).Scan(&state) == nil &&
			(state == "completed" || state == "failed")
	}, 10*time.Second, 5*time.Millisecond, "the detached delegation root settles terminal")
	return state
}

// detachedRootTaskSummary reads the sole task node's outcome summary under
// one settled detached root: the row the selected notice is projected from.
func detachedRootTaskSummary(t *testing.T, env *questionInstall, rootID string) string {
	t.Helper()
	var summary string
	require.NoError(t, env.conn.QueryRowContext(context.Background(),
		`SELECT coalesce(outcome_summary,'') FROM batch_nodes
		  WHERE root_id = ?1 AND owner_session_id = ?2 AND node_id != ?1`,
		rootID, env.sessionID).Scan(&summary))
	return summary
}

// TestCLIBridgeDetachedDelegationHeldQuestion is the production-detached
// delegation regression. The CLI turn's delegation bridge must serve the
// REAL batch ingress-wrapped agent leaf (newBatchWorkToolBuild's
// BatchIngressTool with the agent family's DETACHED delivery), never a raw
// agentTool bypass: a resume of a held-question child answers the model
// with the immediate started text only, and the refusal arrives later as a
// durable selected notice pulled into the SAME owner's messages. The
// refusal's CLI wording is resolved DURABLY at the detached leaf boundary
// (batch_cli_audience.go coordinatorCLIAudience) from the caller assistant
// row the bridge persists via inv.Policy.MessageID: the notice carries the
// relay/end-turn instruction, never inject_agent, while the durable
// child-question notice relays the ACTUAL question text. No inject happens:
// the parked child never re-runs and never receives an answer, and the same
// incarnation stays held.
// Revert: flip batch_cli_audience.go's `m.Provider == catalog.LocalCLIProviderID`
// to `!=` — the detached refusal renders the NATIVE wording naming
// inject_agent and the notice assertions fail.
func TestCLIBridgeDetachedDelegationHeldQuestion(t *testing.T) {
	ctx := context.Background()
	tl := newQuestionTestTimeline(t)
	env := newQuestionInstall(t)
	root := env.submitAgentRoot()
	tl.addf("agent root submitted")

	// The parked production child question, re-parented exactly like the
	// native regression above.
	var text string
	require.Eventually(t, func() bool {
		return env.conn.QueryRowContext(ctx,
			`SELECT text FROM session_notices WHERE owner = ?1 AND kind = ?2 AND delivery = 'pending'`,
			env.sessionID, session.NoticeKindChildQuestion).Scan(&text) == nil
	}, 5*time.Second, 5*time.Millisecond, "the held question is published")
	node, token, ok := parseBatchQuestionMarker(text)
	require.True(t, ok, "the notice carries the production marker: %q", text)
	var childID string
	require.NoError(t, env.conn.QueryRowContext(ctx,
		`SELECT id FROM sessions WHERE title = 'q8 child' LIMIT 1`).Scan(&childID))
	require.Equal(t, batchQuestionMarkerChild(text), childID)
	_, err := env.conn.ExecContext(ctx,
		`UPDATE sessions SET parent_session_id = ?1 WHERE id = ?2`, env.sessionID, childID)
	require.NoError(t, err)
	tl.addf("question published: node=%s token=%d", node, token)

	coord, controlEnv := newControlCoordinator(t)
	// What the agent tool needs to build: the task agent and its tool services.
	coord.cfg.SetupAgents()
	coord.permissions = controlEnv.permissions
	coord.history = controlEnv.history
	coord.filetracker = *controlEnv.filetracker
	coord.sessions = env.sessions
	coord.messages = env.messages
	bindBatchNodeFacts(t, coord, env.conn, t.TempDir())
	src, srcOK := coordinatorBatchCutoverFacts(coord).(batchlife.BatchHeldQuestionSource)
	require.True(t, srcOK)
	routes, qerr := src.ActionableHeldQuestions(ctx, env.sessionID)
	require.NoError(t, qerr)
	require.NotEmpty(t, routes)
	question := routes[0].Question
	require.NotEmpty(t, question, "the held route carries the child's actual question")
	require.Contains(t, text, question,
		"the durable child-question notice relays the ACTUAL question text to the owner model")

	// The durable CLI caller message: the REAL asking-assistant row whose
	// Provider names the local CLI provider, created through the same
	// message service the CLI turn writes. Its id is the bridge call's
	// MessageID, so the invocation persists it via inv.Policy.MessageID and
	// the detached leaf's refusal render resolves the CLI audience from it
	// (batch_cli_audience.go) — no context marker survives the boundary.
	callerMsg, cerr := env.messages.Create(ctx, env.sessionID, message.CreateMessageParams{
		Role:     message.Assistant,
		Provider: cliprovider.ProviderID,
		Parts:    []message.ContentPart{message.TextContent{Text: "delegate the follow-up"}},
	})
	require.NoError(t, cerr, "the durable CLI caller assistant row is created")

	// The production agent leaf, armed through the batch ingress the way
	// FinishBatchBoundAssembly arms the turn's own delegation tool.
	ingress, ierr := NewBatchWorkIngress(env.install.Runtime, env.registries)
	require.NoError(t, ierr)
	bindBatchCoordinatorControls(t, coord, env.conn, t.TempDir(), ingress)
	bind := coordinatorBatchBindingFor(coord)
	require.NotNil(t, bind, "the coordinator carries the batch binding the CLI turn arms through")
	rawAgent, aerr := coord.agentTool(ctx)
	require.NoError(t, aerr, "the real agent tool builds from the live coordinator")
	require.NoError(t, coord.readyWg.Wait())
	scope := newBuildResourceScope()
	built, berr := newBatchWorkToolBuild(bind, []fantasy.AgentTool{rawAgent}, scope, true)
	require.NoError(t, berr, "the shared toolset build arms through the ingress")
	scope.Close()
	var armed fantasy.AgentTool
	for _, tool := range built.Tools {
		if tool.Info().Name == modelkit.AgentToolName {
			armed = tool
			break
		}
	}
	require.NotNil(t, armed, "the shared build arms the delegation tool")
	_, ingressArmed := armed.(*toolwrap.BatchIngressTool)
	require.True(t, ingressArmed, "the turn's delegation tool is the batch ingress-wrapped leaf, never a raw agentTool bypass")

	// The resume crosses the ingress detached: the model gets the immediate
	// started text only — never an inline refusal.
	bridgeCtx := context.WithValue(ctx, tools.SessionIDContextKey, env.sessionID)
	bridgeCtx = context.WithValue(bridgeCtx, tools.MessageIDContextKey, callerMsg.ID)
	bridge := cliptool.TurnDelegation(cliptool.WithTurnTools(bridgeCtx, []fantasy.AgentTool{armed}))
	require.NotNil(t, bridge, "the turn offers the delegation tool")
	resumeInput, merr := json.Marshal(map[string]string{
		"prompt":            "resume the paused child",
		"resume_session_id": childID,
	})
	require.NoError(t, merr)
	resumeResp, rerr := bridge.Call(bridgeCtx, fantasy.ToolCall{
		ID: "held-cli-detached-resume", Name: cliptool.DelegationToolName, Input: string(resumeInput),
	})
	require.NoError(t, rerr, "the detached submit itself is not an error")
	require.False(t, resumeResp.IsError, "the detached submit answers started, not refused")
	const startedPrefix = "batch root "
	startedEnd := strings.Index(resumeResp.Content, " started;")
	require.True(t, strings.HasPrefix(resumeResp.Content, startedPrefix) && startedEnd > len(startedPrefix),
		"a detached delegation answers with the started text, got: %q", resumeResp.Content)
	refusalRoot := resumeResp.Content[len(startedPrefix):startedEnd]
	require.NotContains(t, resumeResp.Content, "Call await_tasks",
		"the CLI bridge serves no await_tasks: the started reply must not ask for it")
	require.NotContains(t, resumeResp.Content, "SUB-AGENT QUESTION",
		"the held question is NOT inlined into the started reply: delivery is detached")
	tl.addf("held resume submitted detached: root=%s", refusalRoot)

	// The queued refusal run settles terminal WITHOUT any inject: the hold
	// is untouched — same token, still actionable, the parked child never
	// re-ran and never received an answer.
	refusalState := waitDetachedRootTerminal(t, env, refusalRoot)
	require.NotEqual(t, "running", refusalState)
	require.Contains(t, detachedRootTaskSummary(t, env, refusalRoot), childID,
		"the refusal task node's outcome names the exact held child")
	require.Equal(t, 1, env.leaf.runCount(), "no injection re-ran the parked child")
	_, _, _, _, _, rawAnswer := env.leaf.snapshot()
	require.Empty(t, rawAnswer, "no answer ever reached the parked ask")
	routes, qerr = src.ActionableHeldQuestions(ctx, env.sessionID)
	require.NoError(t, qerr)
	require.NotEmpty(t, routes, "the held question is STILL actionable behind the refused detached resume")
	require.Equal(t, token, routes[0].Token, "the same incarnation is still held")
	tl.addf("refused detached resume settled; hold untouched, no inject")

	// The MODEL-VISIBLE refusal: pulled from the selected notices into the
	// SAME owner's messages, it carries the durable CLI relay/end-turn
	// wording and never points a CLI model at inject_agent.
	var refusalNotice string
	require.Eventually(t, func() bool {
		pulled, perr := coordinatorBatchCutoverFacts(coord).PullBatchNotices(ctx, env.messages, env.sessionID)
		if perr != nil {
			return false
		}
		for _, notice := range pulledNoticeText(t, pulled) {
			if strings.Contains(notice, childID) {
				refusalNotice = notice
			}
		}
		return refusalNotice != ""
	}, 10*time.Second, 5*time.Millisecond, "the refused root's selected notice is pulled into the owner's messages")
	require.Contains(t, refusalNotice, "Tell the person what the sub-agent asked and end your turn.",
		"the pulled CLI refusal relays the fixed end-turn sentence")
	require.NotContains(t, refusalNotice, "inject_agent",
		"a CLI-audience refusal never names inject_agent")
	require.Contains(t, refusalNotice, question,
		"the pulled refusal relays the ACTUAL question text")
	tl.addf("pulled CLI refusal notice: relay + no inject")

	// Release hygiene mirrors the native regression, but the ORIGINAL root
	// is still held/live behind the untouched question, so it must be
	// stopped first: Release on a non-terminal root fails ErrNotTerminal.
	// An already-stopped/released root (ErrReleased) is the same outcome.
	require.NoError(t, env.install.Runner.Stop(ctx, root))
	require.Eventually(t, func() bool {
		view, verr := env.install.Runner.View(ctx, root)
		if verr != nil {
			t.Logf("view root: %v", verr)
			return true
		}
		return view.State.Terminal()
	}, 10*time.Second, time.Millisecond, "the stopped original root settles terminal")
	require.Eventually(t, func() bool {
		err := env.install.Runner.Release(ctx, root)
		if err == nil || errors.Is(err, jobbatch.ErrReleased) {
			return true
		}
		if !errors.Is(err, jobbatch.ErrNotTerminal) {
			t.Errorf("release root: %v", err)
			return true
		}
		return false
	}, 10*time.Second, time.Millisecond, "the settled original root must release")
	env.releaseConstruction()
	require.Eventually(t, func() bool { return env.install.DiskBindings.ownerCount() == 0 },
		10*time.Second, time.Millisecond, "no provider owner remains")
}
