package runopts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/agent/runtime/exec/watchdog"
	"github.com/PHPCraftdream/rush/internal/agent/timeoutsummary"
	"github.com/PHPCraftdream/rush/internal/app"
	"github.com/PHPCraftdream/rush/internal/app/apprun/review"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdtest"
	coresession "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/stretchr/testify/require"
)

// TestMain isolates the test binary's global Rush state: the reviewer
// config resolution in Read resolves the global config candidates and
// would otherwise read the operator's real files or panic in the guard.
func TestMain(m *testing.M) {
	cmdtest.Main(m)
}

// wireAttempt mirrors one entry of the envelope's attempts list.
type wireAttempt struct {
	Attempt       int     `json:"attempt"`
	ExitReason    string  `json:"exit_reason"`
	ReviewVerdict string  `json:"review_verdict"`
	DurationMS    int64   `json:"duration_ms"`
	CostUSD       float64 `json:"cost_usd"`
}

// wireEnv mirrors the whole single-line JSON envelope of the run.
type wireEnv struct {
	SessionID     string        `json:"session_id"`
	ExitReason    string        `json:"exit_reason"`
	Error         string        `json:"error"`
	FinalText     string        `json:"final_text"`
	ReviewVerdict string        `json:"review_verdict"`
	Attempts      []wireAttempt `json:"attempts"`
}

// parseEnv asserts the output is exactly one JSON object and decodes it.
func parseEnv(t *testing.T, out string) wireEnv {
	t.Helper()
	trimmed := strings.TrimSpace(out)
	require.True(t, json.Valid([]byte(trimmed)), "stdout must be one JSON object: %q", out)
	require.NotContains(t, trimmed, "\n", "stdout must be a single line envelope: %q", out)
	var env wireEnv
	require.NoError(t, json.Unmarshal([]byte(trimmed), &env))
	return env
}

// fakeResult builds a RunResult with the given shape.
func fakeResult(sessionID, exitReason, verdict, review string, warnings []string, cost float64) *app.RunResult {
	return &app.RunResult{
		SessionID:     sessionID,
		ExitReason:    exitReason,
		ReviewVerdict: verdict,
		Review:        review,
		Warnings:      warnings,
		Usage:         app.UsageInfo{DeltaCostUSD: cost, DeltaTokens: 10},
		ToolCalls:     []app.ToolCallStat{},
	}
}

// runCall records one recorded fake Run invocation.
type runCall struct {
	prompt    string
	sessionID string
	useLast   bool
	mode      app.RunMode
}

// Breaking edit: remove the one-shot claim from StepNotice.
func TestRunUntilPassClaimsTimeoutSummaryOnlyOnceAcrossAttempts(t *testing.T) {
	t.Parallel()

	at := time.Date(2026, time.December, 30, 12, 0, 0, 0, time.UTC)
	ctx := timeoutsummary.WithTrigger(context.Background(), at)
	ctx = timeoutsummary.WithClock(ctx, func() time.Time { return at })
	var notices []bool
	res, err := RunUntilPass(ctx, PassConfig{
		Output:      &bytes.Buffer{},
		Mode:        app.RunModeJSON,
		Prompt:      "p",
		MaxAttempts: 2,
		Run: func(ctx context.Context, _ io.Writer, _, _ string, _ bool, _ app.RunMode) (*app.RunResult, error) {
			ctx = timeoutsummary.WithRoot(ctx, "s-1", timeoutsummary.Source{}) // as every attempt does
			_, due := timeoutsummary.StepNotice(ctx, "s-1")
			notices = append(notices, due)
			verdict := "pass"
			if len(notices) == 1 {
				verdict = "fail"
			}
			return fakeResult("s-1", "end_turn", verdict, "finding", nil, 0), nil
		},
	})

	require.NoError(t, err)
	require.NotNil(t, res)
	require.Len(t, res.Attempts, 2)
	require.Equal(t, []bool{true, false}, notices)
}

func TestRunUntilPassRetriesFailWithFindingsUntilPass(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	var calls []runCall
	cfg := PassConfig{
		Output:      &out,
		Mode:        app.RunModeJSON,
		Prompt:      "do the work",
		UseLast:     true,
		MaxAttempts: 3,
		Run: func(_ context.Context, _ io.Writer, prompt, sessionID string, useLast bool, mode app.RunMode) (*app.RunResult, error) {
			calls = append(calls, runCall{prompt, sessionID, useLast, mode})
			if len(calls) == 1 {
				require.Equal(t, "do the work", prompt)
				require.Equal(t, "", sessionID)
				require.True(t, useLast)
				require.Equal(t, app.RunModeTerse, mode)
				return fakeResult("s-1", "end_turn", "fail", "finding: missing test",
					[]string{"reviewer verdict: FAIL - see review"}, 0.5), nil
			}
			require.Equal(t, "s-1", sessionID)
			require.False(t, useLast)
			require.Equal(t, app.RunModeTerse, mode)
			require.Equal(t,
				"do the work\n\n## Findings from previous review\n\nverdict: fail\n\nfinding: missing test\n\nwarnings:\n- reviewer verdict: FAIL - see review\n",
				prompt)
			return fakeResult("s-1", "end_turn", "pass", "ok", nil, 0.75), nil
		},
	}

	res, err := RunUntilPass(context.Background(), cfg)
	require.NoError(t, err)
	require.Len(t, calls, 2)
	require.Equal(t, "s-1", res.SessionID)
	require.Equal(t, "pass", res.ReviewVerdict)
	require.Len(t, res.Attempts, 2)
	require.Equal(t, 1, res.Attempts[0].Attempt)
	require.Equal(t, "end_turn", res.Attempts[0].ExitReason)
	require.Equal(t, "fail", res.Attempts[0].ReviewVerdict)
	require.Equal(t, 0.5, res.Attempts[0].CostUSD)
	require.GreaterOrEqual(t, res.Attempts[0].DurationMS, int64(0))
	require.Equal(t, 2, res.Attempts[1].Attempt)
	require.Equal(t, "end_turn", res.Attempts[1].ExitReason)
	require.Equal(t, "pass", res.Attempts[1].ReviewVerdict)
	require.Equal(t, 0.75, res.Attempts[1].CostUSD)
	require.GreaterOrEqual(t, res.Attempts[1].DurationMS, int64(0))

	env := parseEnv(t, out.String())
	require.Equal(t, "s-1", env.SessionID)
	require.Equal(t, "end_turn", env.ExitReason)
	require.Equal(t, "pass", env.ReviewVerdict)
	require.Len(t, env.Attempts, 2)
	require.Equal(t, 1, env.Attempts[0].Attempt)
	require.Equal(t, "fail", env.Attempts[0].ReviewVerdict)
	require.Equal(t, 2, env.Attempts[1].Attempt)
	require.Equal(t, "pass", env.Attempts[1].ReviewVerdict)

	var m map[string]any
	require.NoError(t, json.Unmarshal([]byte(strings.TrimSpace(out.String())), &m))
	rawAttempts, ok := m["attempts"].([]any)
	require.True(t, ok)
	require.Len(t, rawAttempts, 2)
	for _, raw := range rawAttempts {
		att, ok := raw.(map[string]any)
		require.True(t, ok)
		for _, key := range []string{"attempt", "exit_reason", "review_verdict", "duration_ms", "cost_usd"} {
			require.Contains(t, att, key)
		}
	}
}

func TestRunUntilPassErrorVerdictDoesNotRetry(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	calls := 0
	cfg := PassConfig{
		Output:      &out,
		Mode:        app.RunModeJSON,
		Prompt:      "p",
		MaxAttempts: 3,
		Run: func(_ context.Context, _ io.Writer, _, _ string, _ bool, _ app.RunMode) (*app.RunResult, error) {
			calls++
			return fakeResult("s", "end_turn", "error", "", nil, 0), nil
		},
	}
	res, err := RunUntilPass(context.Background(), cfg)
	require.NoError(t, err)
	require.Equal(t, 1, calls)
	require.Len(t, res.Attempts, 1)
	require.Equal(t, "error", res.Attempts[0].ReviewVerdict)
	env := parseEnv(t, out.String())
	require.Len(t, env.Attempts, 1)
}

func TestRunUntilPassOtherVerdictsStop(t *testing.T) {
	t.Parallel()

	for _, verdict := range []string{"pass", "pass_with_notes", "unverified", "unparsed", ""} {
		t.Run("verdict "+verdict, func(t *testing.T) {
			t.Parallel()
			var out bytes.Buffer
			calls := 0
			cfg := PassConfig{
				Output:      &out,
				Mode:        app.RunModeJSON,
				Prompt:      "p",
				MaxAttempts: 3,
				Run: func(_ context.Context, _ io.Writer, _, _ string, _ bool, _ app.RunMode) (*app.RunResult, error) {
					calls++
					return fakeResult("s", "end_turn", verdict, "", nil, 0), nil
				},
			}
			res, err := RunUntilPass(context.Background(), cfg)
			require.NoError(t, err)
			require.Equal(t, 1, calls)
			require.Len(t, res.Attempts, 1)
		})
	}
}

func TestRunUntilPassStopOnRunError(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	calls := 0
	sentinelErr := errors.New("verify command failed after 1 round(s): exit 3")
	cfg := PassConfig{
		Output:      &out,
		Mode:        app.RunModeJSON,
		Prompt:      "p",
		MaxAttempts: 3,
		Run: func(_ context.Context, _ io.Writer, _, _ string, _ bool, _ app.RunMode) (*app.RunResult, error) {
			calls++
			return fakeResult("s", "verify_failed", "", "", nil, 0), sentinelErr
		},
	}
	res, err := RunUntilPass(context.Background(), cfg)
	require.ErrorIs(t, err, sentinelErr)
	require.Equal(t, 1, calls)
	require.Len(t, res.Attempts, 1)
	require.Equal(t, "verify_failed", res.Attempts[0].ExitReason)
	env := parseEnv(t, out.String())
	require.Len(t, env.Attempts, 1)
	require.Equal(t, "verify_failed", env.ExitReason)
}

func TestRunUntilPassMaxAttemptsExhausted(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	var prompts []string
	cfg := PassConfig{
		Output:      &out,
		Mode:        app.RunModeJSON,
		Prompt:      "p",
		MaxAttempts: 3,
		Run: func(_ context.Context, _ io.Writer, prompt, _ string, _ bool, _ app.RunMode) (*app.RunResult, error) {
			prompts = append(prompts, prompt)
			return fakeResult("s", "end_turn", "fail", "review-"+strconv.Itoa(len(prompts)), nil, 0), nil
		},
	}
	res, err := RunUntilPass(context.Background(), cfg)
	require.NoError(t, err)
	require.Len(t, prompts, 3)
	require.Len(t, res.Attempts, 3)
	for i, att := range res.Attempts {
		require.Equal(t, i+1, att.Attempt)
	}
	require.Contains(t, prompts[1], "review-1")
	require.Contains(t, prompts[2], "review-2")
	env := parseEnv(t, out.String())
	require.Equal(t, "fail", env.ReviewVerdict)
	require.Len(t, env.Attempts, 3)
}

func TestRunUntilPassClampsMaxAttempts(t *testing.T) {
	t.Parallel()

	t.Run("zero defaults to three", func(t *testing.T) {
		t.Parallel()
		calls := 0
		cfg := PassConfig{
			Output: io.Discard,
			Mode:   app.RunModeJSON,
			Prompt: "p",
			Run: func(_ context.Context, _ io.Writer, _, _ string, _ bool, _ app.RunMode) (*app.RunResult, error) {
				calls++
				return fakeResult("s", "end_turn", "fail", "r", nil, 0), nil
			},
		}
		_, err := RunUntilPass(context.Background(), cfg)
		require.NoError(t, err)
		require.Equal(t, DefaultMaxAttempts, calls)
	})

	t.Run("fifty caps at ten", func(t *testing.T) {
		t.Parallel()
		calls := 0
		cfg := PassConfig{
			Output:      io.Discard,
			Mode:        app.RunModeJSON,
			Prompt:      "p",
			MaxAttempts: 50,
			Run: func(_ context.Context, _ io.Writer, _, _ string, _ bool, _ app.RunMode) (*app.RunResult, error) {
				calls++
				return fakeResult("s", "end_turn", "fail", "r", nil, 0), nil
			},
		}
		_, err := RunUntilPass(context.Background(), cfg)
		require.NoError(t, err)
		require.Equal(t, MaxAttemptsCap, calls)
	})
}

func TestRunUntilPassTimeoutBudgetBeforeNextAttempt(t *testing.T) {
	t.Parallel()

	cause := &watchdog.RunTimeoutCause{Duration: time.Second, Source: "--timeout"}
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)

	var out bytes.Buffer
	calls := 0
	cfg := PassConfig{
		Output:      &out,
		Mode:        app.RunModeJSON,
		Prompt:      "p",
		Role:        "smart",
		MaxAttempts: 3,
		Run: func(_ context.Context, _ io.Writer, _, _ string, _ bool, _ app.RunMode) (*app.RunResult, error) {
			calls++
			cancel(cause)
			return fakeResult("s-9", "end_turn", "fail", "r", nil, 0), nil
		},
	}
	res, err := RunUntilPass(ctx, cfg)
	require.Equal(t, 1, calls)
	var timeoutErr *app.RunTimeoutError
	require.ErrorAs(t, err, &timeoutErr)
	require.Equal(t, "rush run --role smart --session s-9", timeoutErr.ResumeCommand)
	require.NotNil(t, res)
	require.Len(t, res.Attempts, 1)
	env := parseEnv(t, out.String())
	require.Len(t, env.Attempts, 1)
}

func TestRunUntilPassDeadlineBeforeFirstAttempt(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()

	calls := 0
	cfg := PassConfig{
		Output:      io.Discard,
		Mode:        app.RunModeJSON,
		Prompt:      "p",
		MaxAttempts: 3,
		Run: func(_ context.Context, _ io.Writer, _, _ string, _ bool, _ app.RunMode) (*app.RunResult, error) {
			calls++
			return fakeResult("s", "end_turn", "pass", "", nil, 0), nil
		},
	}
	res, err := RunUntilPass(ctx, cfg)
	require.Nil(t, res)
	require.Equal(t, 0, calls)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Contains(t, err.Error(), "total --timeout expired")
}

func TestRunUntilPassCostBudgetExhaustedBetweenAttempts(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	runCalls := 0
	spentCalls := 0
	cfg := PassConfig{
		Output:      &out,
		Mode:        app.RunModeJSON,
		Prompt:      "p",
		SessionID:   "s",
		MaxAttempts: 3,
		MaxCost:     1.0,
		Spent: func(_ context.Context, _ string) (float64, bool) {
			spentCalls++
			if spentCalls == 1 {
				return 0.4, true
			}
			return 1.2, true
		},
		Run: func(_ context.Context, _ io.Writer, _, _ string, _ bool, _ app.RunMode) (*app.RunResult, error) {
			runCalls++
			return fakeResult("s", "end_turn", "fail", "r", nil, 0.4), nil
		},
	}
	res, err := RunUntilPass(context.Background(), cfg)
	require.Equal(t, 1, runCalls)
	require.Error(t, err)
	require.Contains(t, err.Error(), "--until-review-pass")
	require.Contains(t, err.Error(), "$1.2000")
	require.Contains(t, err.Error(), "$1.0000")
	require.Contains(t, err.Error(), "attempt 2")
	require.NotNil(t, res)
	require.Len(t, res.Attempts, 1)
	env := parseEnv(t, out.String())
	require.Len(t, env.Attempts, 1)
}

func TestRunUntilPassCostBudgetBeforeFirstAttempt(t *testing.T) {
	t.Parallel()

	cfg := PassConfig{
		Output:    io.Discard,
		Mode:      app.RunModeJSON,
		Prompt:    "p",
		SessionID: "s-0",
		MaxCost:   1.0,
		Spent: func(_ context.Context, _ string) (float64, bool) {
			return 2.0, true
		},
		Run: func(_ context.Context, _ io.Writer, _, _ string, _ bool, _ app.RunMode) (*app.RunResult, error) {
			t.Fatal("Run must not be called")
			return nil, nil
		},
	}
	res, err := RunUntilPass(context.Background(), cfg)
	require.Nil(t, res)
	require.Error(t, err)
	require.Contains(t, err.Error(), "$2.0000")
	require.Contains(t, err.Error(), "$1.0000")
	require.Contains(t, err.Error(), "attempt 1")
}

// stopError has the shape of run.StopError.
type stopError struct{}

func (stopError) Error() string { return "stop requested" }
func (stopError) ExitCode() int { return 75 }

func TestRunUntilPassStopCheckBeforeEveryAttempt(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	stopCalls := 0
	runCalls := 0
	cfg := PassConfig{
		Output:      &out,
		Mode:        app.RunModeJSON,
		Prompt:      "p",
		MaxAttempts: 3,
		StopCheck: func() error {
			stopCalls++
			if stopCalls == 1 {
				return nil
			}
			return stopError{}
		},
		Run: func(_ context.Context, _ io.Writer, _, _ string, _ bool, _ app.RunMode) (*app.RunResult, error) {
			runCalls++
			return fakeResult("s", "end_turn", "fail", "r", nil, 0), nil
		},
	}
	res, err := RunUntilPass(context.Background(), cfg)
	require.Equal(t, 1, runCalls)
	require.Equal(t, "stop requested", err.Error())
	require.NotNil(t, res)
	require.Len(t, res.Attempts, 1)
	require.Equal(t, 2, stopCalls)
	// Fails if the loop keeps the first attempt's exit reason.
	require.Equal(t, "stopped", res.ExitReason)
	require.Equal(t, "stop requested", res.Error)
}

// Fails if a stop before the first attempt leaves stdout empty.
func TestRunUntilPassStoppedBeforeTheFirstAttemptPrintsOneEnvelope(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	_, err := RunUntilPass(context.Background(), PassConfig{
		Output: &out, Mode: app.RunModeJSON, Prompt: "p", MaxAttempts: 2,
		StopCheck: func() error { return stopError{} },
		Run: func(context.Context, io.Writer, string, string, bool, app.RunMode) (*app.RunResult, error) {
			t.Fatal("Run must not be called")
			return nil, nil
		},
	})
	require.EqualError(t, err, "stop requested")
	dec := json.NewDecoder(&out)
	var env app.RunResult
	require.NoError(t, dec.Decode(&env))
	require.Equal(t, "stopped", env.ExitReason)
	require.ErrorIs(t, dec.Decode(&env), io.EOF)
}

func TestRunUntilPassTerseOutputLastAttemptOnly(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	calls := 0
	var seenModes []app.RunMode
	cfg := PassConfig{
		Output:      &out,
		Mode:        app.RunModeTerse,
		Prompt:      "p",
		MaxAttempts: 3,
		Run: func(_ context.Context, w io.Writer, _, _ string, _ bool, mode app.RunMode) (*app.RunResult, error) {
			seenModes = append(seenModes, mode)
			calls++
			if calls == 1 {
				_, _ = io.WriteString(w, "first-attempt\n")
				return fakeResult("s", "end_turn", "fail", "r", nil, 0), nil
			}
			_, _ = io.WriteString(w, "second-attempt\n")
			return fakeResult("s", "end_turn", "pass", "", nil, 0), nil
		},
	}
	res, err := RunUntilPass(context.Background(), cfg)
	require.NoError(t, err)
	require.Equal(t, "second-attempt\n", out.String())
	require.Equal(t, app.RunModeTerse, seenModes[0])
	require.Len(t, res.Attempts, 2)
}

func TestRunUntilPassStreamOutput(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	var seenModes []app.RunMode
	calls := 0
	cfg := PassConfig{
		Output:      &out,
		Mode:        app.RunModeStream,
		Prompt:      "p",
		MaxAttempts: 3,
		Run: func(_ context.Context, w io.Writer, _, _ string, _ bool, mode app.RunMode) (*app.RunResult, error) {
			seenModes = append(seenModes, mode)
			calls++
			if calls == 1 {
				_, _ = io.WriteString(w, "AAA")
				return fakeResult("s", "end_turn", "fail", "r", nil, 0), nil
			}
			_, _ = io.WriteString(w, "BBB")
			return fakeResult("s", "end_turn", "pass", "", nil, 0), nil
		},
	}
	res, err := RunUntilPass(context.Background(), cfg)
	require.NoError(t, err)
	require.Equal(t, "AAABBB", out.String())
	require.Equal(t, app.RunModeStream, seenModes[0])
	require.Len(t, res.Attempts, 2)
}

func TestRunUntilPassJSONAttemptModeIsTerse(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	var seenModes []app.RunMode
	cfg := PassConfig{
		Output:      &out,
		Mode:        app.RunModeJSON,
		Prompt:      "p",
		MaxAttempts: 1,
		Run: func(_ context.Context, w io.Writer, _, _ string, _ bool, mode app.RunMode) (*app.RunResult, error) {
			seenModes = append(seenModes, mode)
			_, _ = io.WriteString(w, "ignored")
			return fakeResult("s", "end_turn", "pass", "", nil, 0), nil
		},
	}
	_, err := RunUntilPass(context.Background(), cfg)
	require.NoError(t, err)
	require.Equal(t, app.RunModeTerse, seenModes[0])
	require.NotContains(t, out.String(), "ignored")
	env := parseEnv(t, out.String())
	require.Len(t, env.Attempts, 1)
}

func TestRunUntilPassNilResultStops(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	calls := 0
	cfg := PassConfig{
		Output:      &out,
		Mode:        app.RunModeJSON,
		Prompt:      "p",
		MaxAttempts: 3,
		Run: func(_ context.Context, _ io.Writer, _, _ string, _ bool, _ app.RunMode) (*app.RunResult, error) {
			calls++
			return nil, nil
		},
	}
	res, err := RunUntilPass(context.Background(), cfg)
	require.Equal(t, 1, calls)
	require.Nil(t, res)
	require.NoError(t, err)
	require.Equal(t, "", out.String())
}

// fakeCancelStore is a one-shot cancel flag.
type fakeCancelStore struct{ pending bool }

func (s *fakeCancelStore) IsCancelRequested(context.Context, string) (bool, error) {
	return s.pending, nil
}

func (s *fakeCancelStore) ClearCancelRequest(context.Context, string) error {
	s.pending = false
	return nil
}

// A cancel that lands after the reviewer's last check must stop the loop: the
// next attempt's admission would clear it as stale.
func TestRunUntilPassCancelBetweenAttemptsStops(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	store := &fakeCancelStore{pending: true} // stale before attempt 1: admission's business
	calls := 0
	res, err := RunUntilPass(context.Background(), PassConfig{
		Output: &out, Mode: app.RunModeJSON, Prompt: "p", SessionID: "s-1", MaxAttempts: 3,
		Canceled: TakeCancel(store),
		Run: func(context.Context, io.Writer, string, string, bool, app.RunMode) (*app.RunResult, error) {
			calls++
			store.pending = true
			return fakeResult("s-1", "end_turn", "fail", "f", nil, 0), nil
		},
	})
	var incomplete *app.RunIncompleteError
	require.ErrorAs(t, err, &incomplete)
	require.Equal(t, "canceled", incomplete.Reason)
	require.Equal(t, 1, calls)
	require.False(t, store.pending, "an honoured cancel is one-shot")
	require.Contains(t, res.Error, "cancelled by user before attempt 2")
	require.Contains(t, out.String(), "cancelled by user before attempt 2")
}

// Breaking edit: leave AutomaticRetry or MaxTokens of cfg.Overrides alone between the attempts.
func TestRunUntilPassRepeatedAttemptGetsTheRestOfTheLimit(t *testing.T) {
	t.Parallel()

	overrides := app.RunOverrides{MaxTokens: 25}
	type seen struct {
		retry  bool
		tokens int64
	}
	var attempts []seen
	_, err := RunUntilPass(context.Background(), PassConfig{
		Output: io.Discard, Mode: app.RunModeJSON, Prompt: "p", SessionID: "s-1", MaxAttempts: 5,
		MaxTokens: overrides.MaxTokens, Overrides: &overrides,
		Run: func(context.Context, io.Writer, string, string, bool, app.RunMode) (*app.RunResult, error) {
			attempts = append(attempts, seen{overrides.AutomaticRetry, overrides.MaxTokens})
			return fakeResult("s-1", "end_turn", "fail", "f", nil, 0), nil // 10 tokens each
		},
	})
	require.ErrorContains(t, err, "token budget exhausted before attempt 4")
	require.Equal(t, []seen{{false, 25}, {true, 15}, {true, 5}}, attempts)
}

// Breaking edit: remove lastRes.ExitReason = preAttemptExitReason(err).
func TestRunUntilPassPreAttemptRefusalUpdatesReasonOnce(t *testing.T) {
	for _, reason := range []string{"canceled", "timeout", "max_cost"} {
		t.Run(reason, func(t *testing.T) {
			var out bytes.Buffer
			marker := filepath.Join(t.TempDir(), "hook.txt")
			hook := `printf '%s\n' "$RUSH_EXIT_REASON" >> ` + review.ShellQuoteRole(marker)
			if runtime.GOOS == "windows" {
				hook = `echo %RUSH_EXIT_REASON%>> "` + marker + `"`
			}
			var cancel context.CancelCauseFunc
			ctx := context.Background()
			if reason == "timeout" {
				ctx, cancel = context.WithCancelCause(ctx)
				defer cancel(nil)
			}
			spentCalls := 0
			runCalls := 0
			var sessions coresession.Service
			if reason == "canceled" {
				conn, q := cmdtest.NewSessionFactsTestDB(t)
				sessions = coresession.NewService(q, conn)
				_, createErr := sessions.CreateWithID(context.Background(), "s-1", "title")
				require.NoError(t, createErr)
			}
			var canceled func(context.Context, string) bool
			if sessions != nil {
				canceled = TakeCancel(sessions)
			}
			res, err := RunUntilPass(ctx, PassConfig{
				Output:      &out,
				Mode:        app.RunModeJSON,
				Prompt:      "p",
				SessionID:   "s-1",
				MaxAttempts: 3,
				MaxCost:     1,
				Hook:        hook,
				Canceled:    canceled,
				Spent: func(context.Context, string) (float64, bool) {
					spentCalls++
					if reason == "max_cost" && spentCalls > 1 {
						return 1.2, true
					}
					return 0.4, true
				},
				Run: func(_ context.Context, _ io.Writer, _, _ string, _ bool, _ app.RunMode) (*app.RunResult, error) {
					runCalls++
					if reason == "canceled" {
						require.NoError(t, sessions.RequestCancel(context.Background(), "s-1"))
					}
					if cancel != nil {
						cancel(&watchdog.RunTimeoutCause{Duration: time.Second, Source: "--timeout"})
					}
					return fakeResult("s-1", "end_turn", "fail", "r", nil, 0.4), nil
				},
			})

			require.Error(t, err)
			require.NotNil(t, res)
			require.Equal(t, reason, res.ExitReason)
			require.NotEmpty(t, res.Error)
			require.Equal(t, 1, runCalls)
			require.Len(t, res.Attempts, 1)
			require.Equal(t, "end_turn", res.Attempts[0].ExitReason)
			if reason == "canceled" {
				require.NotNil(t, sessions)
				pending, checkErr := sessions.IsCancelRequested(context.Background(), "s-1")
				require.NoError(t, checkErr)
				require.False(t, pending, "an honoured session cancel is one-shot")
			}
			if reason == "max_cost" {
				require.Equal(t, 2, spentCalls)
			}
			if reason == "timeout" {
				require.ErrorAs(t, err, new(*app.RunTimeoutError))
			}
			env := parseEnv(t, out.String())
			require.Equal(t, reason, env.ExitReason)
			require.NotEmpty(t, env.Error)
			require.Len(t, env.Attempts, 1)
			require.Equal(t, "end_turn", env.Attempts[0].ExitReason)
			called, readErr := os.ReadFile(marker)
			require.NoError(t, readErr)
			require.Equal(t, []string{reason}, strings.Fields(string(called)))
		})
	}
}
