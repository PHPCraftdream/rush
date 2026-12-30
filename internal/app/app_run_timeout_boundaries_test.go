package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent"
	"github.com/PHPCraftdream/rush/internal/agent/timeoutsummary"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/stretchr/testify/require"
)

type timeoutBoundaryCoordinator struct {
	agent.Coordinator
	agent.ReactionDebtSource
	run turnRunFunc
}

var _ agent.ReactionDebtSource = (*timeoutBoundaryCoordinator)(nil)

func (c *timeoutBoundaryCoordinator) Run(ctx context.Context, sessionID, prompt string, _ ...message.Attachment) (*fantasy.AgentResult, error) {
	return c.run(ctx, sessionID, prompt)
}

func (c *timeoutBoundaryCoordinator) RunWithOverrides(ctx context.Context, sessionID, prompt string, _, _ *agent.ModelOverride, _ ...message.Attachment) (*fantasy.AgentResult, error) {
	return c.run(ctx, sessionID, prompt)
}

// Revert-check: removing finish's live-context guard changes the empty reviewer outcome from error to canceled.
func TestExecuteRunReviewerDeadlineClassification(t *testing.T) {
	for _, owned := range []bool{false, true} {
		name := "inner-live-context"
		if owned {
			name = "owned-timeout"
		}
		t.Run(name, func(t *testing.T) {
			h := newReviewerPassApp(t, true)
			sess := createModelOverrideSession(t, h.app, "reviewer-deadline")
			ctx := t.Context()
			cause := &agent.RunTimeoutCause{Duration: 3 * time.Second, Source: "--timeout"}
			if owned {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeoutCause(ctx, cause.Duration, cause)
				defer cancel()
			}
			observed := make(chan error, 1)
			h.app.AgentCoordinator = &timeoutBoundaryCoordinator{
				Coordinator:        h.app.AgentCoordinator,
				ReactionDebtSource: h.app.AgentCoordinator.(agent.ReactionDebtSource),
				run: func(turnCtx context.Context, _, _ string) (*fantasy.AgentResult, error) {
					if owned {
						<-turnCtx.Done()
					}
					observed <- turnCtx.Err()
					return nil, context.DeadlineExceeded
				},
			}
			boundaryReq := RunRequest{
				Prompt: "review", ContinueSessionID: sess.ID, Mode: RunModeJSON,
				Overrides: RunOverrides{ModelRole: config.SelectedModelTypeReviewer},
				Stdout:    io.Discard, Stderr: io.Discard, HideSpinner: true,
			}
			boundaryReq.SetLoopControls(RunLoopControls{ReviewerTurn: true})
			res, err := h.app.ExecuteRun(ctx, boundaryReq)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.NotNil(t, res)
			var timeoutErr *RunTimeoutError
			if owned {
				require.ErrorIs(t, <-observed, context.DeadlineExceeded)
				require.ErrorAs(t, err, &timeoutErr)
				require.Same(t, cause, timeoutErr.Cause)
				require.Equal(t, "timeout", res.ExitReason)
				require.Equal(t, "rush run --role reviewer --session "+sess.ID, res.ResumeCommand)
				require.Equal(t, res.ResumeCommand, timeoutErr.ResumeCommand)
			} else {
				require.NoError(t, <-observed)
				require.NoError(t, ctx.Err())
				require.False(t, errors.As(err, &timeoutErr))
				require.Equal(t, "error", res.ExitReason)
				require.Empty(t, res.ResumeCommand)
			}
			msgs, listErr := h.app.Messages.List(t.Context(), sess.ID)
			require.NoError(t, listErr)
			for _, msg := range msgs {
				require.NotEqual(t, message.Assistant, msg.Role, "no persisted finish may mask isCanceled")
			}
		})
	}
}

// Revert-check: forcing runResumeRole's nonempty branch false loses fast/reviewer in both timeout exit envelopes and errors.
func TestRunTimeoutResumeRoleExitBoundaries(t *testing.T) {
	for _, boundary := range []string{"execute", "cli-loop"} {
		for _, role := range []config.SelectedModelType{"", config.SelectedModelTypeSmart, config.SelectedModelTypeFast, config.SelectedModelTypeReviewer} {
			t.Run(boundary+"/"+string(role), func(t *testing.T) {
				h := newReviewerPassApp(t, true)
				sess := createModelOverrideSession(t, h.app, "timeout-resume-role")
				entered := make(chan struct{}, 1)
				h.app.AgentCoordinator = &timeoutBoundaryCoordinator{
					Coordinator:        h.app.AgentCoordinator,
					ReactionDebtSource: h.app.AgentCoordinator.(agent.ReactionDebtSource),
					run: func(ctx context.Context, _, _ string) (*fantasy.AgentResult, error) {
						entered <- struct{}{}
						<-ctx.Done()
						return nil, ctx.Err()
					},
				}
				cause := &agent.RunTimeoutCause{Duration: 500 * time.Millisecond, Source: "--timeout"}
				ctx, cancel := context.WithTimeoutCause(t.Context(), cause.Duration, cause)
				defer cancel()
				var out bytes.Buffer
				var res *RunResult
				var err error
				if boundary == "execute" {
					res, err = h.app.ExecuteRun(ctx, RunRequest{
						Prompt: "do it", ContinueSessionID: sess.ID, Mode: RunModeJSON,
						Overrides: RunOverrides{ModelRole: role}, Stdout: &out, Stderr: io.Discard, HideSpinner: true,
					})
				} else {
					res, err = h.app.RunNonInteractiveWithResult(ctx, &out, "do it", RunOverrides{ModelRole: role, Origin: message.OriginCLI}, true, RunModeJSON, sess.ID, false)
				}
				require.Len(t, entered, 1, "timeout must reach the turn, not fail during setup")
				wantRole := string(role)
				if role == "" {
					wantRole = "smart"
				}
				wantResume := "rush run --role " + wantRole + " --session " + sess.ID
				var timeoutErr *RunTimeoutError
				require.ErrorAs(t, err, &timeoutErr)
				require.Same(t, cause, timeoutErr.Cause)
				require.NotNil(t, res)
				require.Equal(t, "timeout", res.ExitReason)
				require.Equal(t, wantResume, res.ResumeCommand)
				require.Equal(t, wantResume, timeoutErr.ResumeCommand)
				if boundary == "cli-loop" {
					var wire RunResult
					require.NoError(t, json.Unmarshal(out.Bytes(), &wire))
					require.Equal(t, "timeout", wire.ExitReason)
					require.Equal(t, wantResume, wire.ResumeCommand)
				}
			})
		}
	}
}

// Revert-check: replacing the context clock with wall time prevents this waiting run from sending its timeout-summary request.
func TestTimeoutSummaryWaitingRunUsesLiveChildSnapshot(t *testing.T) {
	secondBody := make(chan []byte, 1)
	allowSecond := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(allowSecond) }) }
	defer release()
	h := newLoopHarness(t, func(_ *loopHarness, w http.ResponseWriter, body []byte, _ bool, n int) {
		if n == 1 {
			loopText(w, "timeout-summary-first", "first answer", 11, 3)
			return
		}
		secondBody <- append([]byte(nil), body...)
		<-allowSecond
		loopText(w, "timeout-summary-second", "summary acknowledged", 5, 2)
	})
	owner := h.sessionID
	base := time.Now()
	due := base.Add(time.Hour)
	var clock atomic.Int64
	clock.Store(base.UnixNano())
	ctx := timeoutsummary.WithClock(timeoutsummary.WithTrigger(t.Context(), due), func() time.Time {
		return time.Unix(0, clock.Load())
	})

	var root, node string
	h.afterFirstTurn(func() {
		child, err := h.app.Sessions.CreateTaskSession(context.Background(), "timeout-summary-child", owner, "timeout summary child")
		require.NoError(t, err)
		_, err = h.app.Messages.Create(context.Background(), child.ID, message.CreateMessageParams{
			Role:  message.Assistant,
			Parts: []message.ContentPart{message.TextContent{Text: "fresh child progress"}},
		})
		require.NoError(t, err)
		root, node = f6ReserveDelegation(t, h.app, owner, "timeout-summary-call", child.ID, "agent", "running")
		clock.Store(due.UnixNano())
	})

	type runResult struct {
		result *RunResult
		err    error
	}
	runDone := make(chan runResult, 1)
	go func() {
		result, err := h.app.RunNonInteractiveWithResult(ctx, &bytes.Buffer{}, "do it", RunOverrides{Origin: message.OriginCLI}, true, RunModeJSON, owner, false)
		runDone <- runResult{result: result, err: err}
	}()

	var body []byte
	select {
	case body = <-secondBody:
	case got := <-runDone:
		t.Fatalf("the run ended without the request: %+v, %v", got.result, got.err)
	case <-t.Context().Done():
		t.Fatal("the waiting root was not asked")
	}
	require.Equal(t, 1, strings.Count(string(body), "TIMEOUT SUMMARY REQUEST:"))
	require.Contains(t, string(body), "fresh child progress")
	f6CompleteDelegationTerminal(t, h.app, owner, root, node, "completed", "done", false)
	release()

	got := <-runDone
	require.NoError(t, got.err)
	require.NotNil(t, got.result)
	require.Equal(t, "end_turn", got.result.ExitReason)
	require.NoError(t, ctx.Err(), "the run ends with its work, not at the deadline")
}

// Revert-check: store asked before the notice is inserted.
func TestTimeoutSummaryIsTriedAgainWhenItCannotBeStored(t *testing.T) {
	h := newLoopHarness(t, func(_ *loopHarness, w http.ResponseWriter, _ []byte, _ bool, _ int) {
		loopText(w, "unused", "unused", 1, 1)
	})
	now := time.Now()
	ctx := timeoutsummary.WithClock(timeoutsummary.WithTrigger(t.Context(), now.Add(-time.Second)), func() time.Time { return now })
	ctx = timeoutsummary.WithRoot(ctx, h.sessionID, timeoutsummary.Source{})
	store := h.app.BatchNoticeStore()
	failing, cancel := context.WithCancel(ctx)
	cancel()

	require.Equal(t, now.Add(5*time.Second), timeoutsummary.BeforeWait(failing, h.sessionID, store, time.Time{}), "the next try")
	require.False(t, timeoutsummary.Asked(ctx))
	timeoutsummary.BeforeWait(ctx, h.sessionID, store, time.Time{})
	require.True(t, timeoutsummary.Asked(ctx))
	timeoutsummary.BeforeWait(ctx, h.sessionID, store, time.Time{})
	_, again := timeoutsummary.StepNotice(ctx, h.sessionID)
	require.False(t, again, "one request per run")
	notices, err := store.ListSessionNotices(t.Context(), h.sessionID)
	require.NoError(t, err)
	require.Len(t, notices, 1)
	require.Contains(t, notices[0].Text, "TIMEOUT SUMMARY REQUEST:")
}

// Revert-check: drop the BatchReadTerminal condition of Snapshot, or return the
// earlier answer alone from AtTimeout.
func TestTimeoutSummaryDescribesOnlyUnfinishedWork(t *testing.T) {
	h := newLoopHarness(t, func(_ *loopHarness, w http.ResponseWriter, _ []byte, _ bool, _ int) {
		loopText(w, "unused", "unused", 1, 1)
	})
	owner := h.sessionID
	reserve := func(id, text string) (string, string) {
		child, err := h.app.Sessions.CreateTaskSession(t.Context(), id, owner, id)
		require.NoError(t, err)
		_, err = h.app.Messages.Create(t.Context(), child.ID, message.CreateMessageParams{
			Role: message.Assistant, Parts: []message.ContentPart{message.TextContent{Text: text}},
		})
		require.NoError(t, err)
		return f6ReserveDelegation(t, h.app, owner, "call-"+id, child.ID, "agent", "running")
	}
	for i := range 6 {
		id := fmt.Sprintf("done-%d", i)
		root, node := reserve(id, "finished progress")
		f6CompleteDelegationTerminal(t, h.app, owner, root, node, "completed", "done", false)
	}
	root, node := reserve("open", strings.Repeat("я", 500))

	ctx := timeoutsummary.WithTrigger(t.Context(), time.Now().Add(-time.Second))
	ctx = timeoutsummary.WithRoot(ctx, owner, timeoutSummarySource(h.app.runEnv()))
	text, asked := timeoutsummary.StepNotice(ctx, owner)
	require.True(t, asked)
	require.NotContains(t, text, "finished progress")
	require.Contains(t, text, strings.Repeat("я", 400)+"…")
	require.NotContains(t, text, strings.Repeat("я", 401))

	// The answer before the request is no summary; the state now follows it.
	timedOut := timeoutsummary.AtTimeout(ctx, owner, "waiting for the child")
	require.True(t, strings.HasPrefix(timedOut, "waiting for the child\n\n"), timedOut)
	require.Contains(t, timedOut, "there is no final summary")
	require.Contains(t, timedOut, "яяя")

	f6CompleteDelegationTerminal(t, h.app, owner, root, node, "completed", "done", false)
	require.NotContains(t, timeoutsummary.AtTimeout(ctx, owner, ""), "яяя", "read again at the timeout")
	timeoutsummary.TurnDone(ctx, owner, true)
	require.Equal(t, "the summary", timeoutsummary.AtTimeout(ctx, owner, "the summary"))
}
