// The --until-review-pass retry loop: RunUntilPass drives up to
// MaxAttempts attempts of one `rush run` invocation against the same
// session, retrying only a "fail" review verdict with the reviewer's
// findings appended, and attaches the per-attempt records to the final
// envelope.

package runopts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/PHPCraftdream/rush/internal/agent/runtime/exec/watchdog"
	"github.com/PHPCraftdream/rush/internal/app"
	"github.com/PHPCraftdream/rush/internal/app/apprun"
	"github.com/PHPCraftdream/rush/internal/app/apprun/review"
	runfinish "github.com/PHPCraftdream/rush/internal/serve/cmd/run/finish"
)

// PassConfig configures one `rush run --until-review-pass` invocation.
type PassConfig struct {
	// Output receives the run's terminal output: one JSON envelope in
	// RunModeJSON, the last attempt's text in RunModeTerse, and every
	// attempt's streamed tokens in RunModeStream.
	Output io.Writer
	Mode   app.RunMode
	// Prompt is the original composed prompt; each retry sends it with the
	// previous attempt's findings appended by runfinish.ApplyFindings.
	Prompt    string
	SessionID string
	UseLast   bool
	// Role is the raw --role value for the timeout resume command.
	Role        string
	ResumePlace string // see apprun.RunOverrides
	MaxAttempts int
	// MaxCost is --max-cost (0 = no cap); Spent reads the session's
	// cumulative subtree budget for the pre-attempt refusal.
	MaxCost   float64
	MaxTokens int64
	Overrides *app.RunOverrides
	Spent     func(ctx context.Context, sessionID string) (spent float64, known bool)
	// Canceled reports, and consumes, a `sessions cancel` that landed after
	// the previous attempt's last check: the next attempt's admission would
	// clear it as stale.
	Canceled func(ctx context.Context, sessionID string) bool
	// Hook is --on-finish; it runs once at the end with the last
	// attempt's values (the caller clears it from the RunOverrides so the
	// per-attempt calls do not run it).
	Hook string
	// StopCheck runs before every attempt (the machine stop gate). It prints
	// nothing: the loop reports a stop in its own envelope.
	StopCheck func() error
	// Run executes one attempt. mode is the mode the app must run in
	// (RunModeJSON is mapped to RunModeTerse so the attempt prints no
	// envelope of its own).
	Run func(ctx context.Context, out io.Writer, prompt, sessionID string, useLast bool, mode app.RunMode) (*app.RunResult, error)
}

// RunUntilPass runs cfg.Run up to cfg.MaxAttempts times against the same
// session. Only a "fail" review verdict retries, with the previous
// attempt's findings appended to the original prompt; every other exit
// or error stops the loop. The returned envelope is the last attempt's,
// with cfg.Prompt's attempts list attached.
func RunUntilPass(ctx context.Context, cfg PassConfig) (*app.RunResult, error) {
	if cfg.MaxAttempts < 1 {
		cfg.MaxAttempts = DefaultMaxAttempts
	}
	if cfg.MaxAttempts > MaxAttemptsCap {
		cfg.MaxAttempts = MaxAttemptsCap
	}
	attemptMode := cfg.Mode
	if attemptMode == app.RunModeJSON {
		attemptMode = app.RunModeTerse
	}
	basePrompt := cfg.Prompt
	prompt := basePrompt
	sessionID := cfg.SessionID
	useLast := cfg.UseLast
	attempts := make([]review.RunAttempt, 0, cfg.MaxAttempts)
	var lastRes *app.RunResult
	var lastErr error
	var lastBuf *bytes.Buffer
	var spentTokens int64
	startAll := time.Now()

	for n := 1; n <= cfg.MaxAttempts; n++ {
		if err := checkBeforeAttempt(ctx, cfg, sessionID, n); err != nil {
			var stop stopRefusal
			if errors.As(err, &stop) {
				if lastRes == nil {
					lastRes = &app.RunResult{ToolCalls: []app.ToolCallStat{}}
				}
				lastRes.ExitReason, lastRes.Error, lastErr = stop.reason(), stop.Error(), stop.error
				break
			}
			if n == 1 {
				return nil, err
			}
			if lastRes != nil {
				lastRes.ExitReason = preAttemptExitReason(err)
				if lastRes.Error == "" {
					lastRes.Error = err.Error()
				}
			}
			lastErr = err
			break
		}
		if n > 1 && cfg.MaxTokens > 0 && spentTokens >= cfg.MaxTokens {
			err := tokenBudgetError(n, sessionID, spentTokens, cfg.MaxTokens)
			if lastRes != nil {
				lastRes.ExitReason, lastRes.Error = "error", err.Error()
			}
			lastErr = err
			break
		}
		if cfg.Overrides != nil {
			cfg.Overrides.AutomaticRetry = n > 1
			if cfg.MaxTokens > 0 {
				cfg.Overrides.MaxTokens = max(cfg.MaxTokens-spentTokens, 0)
			}
		}
		start := time.Now()
		buf := &bytes.Buffer{}
		out := io.Writer(buf)
		if attemptMode == app.RunModeStream {
			out = cfg.Output
		}
		res, err := cfg.Run(ctx, out, prompt, sessionID, useLast, attemptMode)
		att := review.RunAttempt{Attempt: n, DurationMS: time.Since(start).Milliseconds()}
		if res != nil {
			att.ExitReason = res.ExitReason
			att.ReviewVerdict = res.ReviewVerdict
			att.CostUSD = res.Usage.DeltaCostUSD
			if att.ExitReason == "" && err != nil {
				att.ExitReason = "error"
			}
		} else if err != nil {
			att.ExitReason = "error"
		}
		attempts = append(attempts, att)
		lastRes, lastErr = res, err
		if res != nil {
			spentTokens += max(res.Usage.DeltaTokens, 0)
		}
		if attemptMode != app.RunModeStream {
			lastBuf = buf
		}
		if err != nil {
			break
		}
		if res == nil {
			break
		}
		if res.SessionID != "" {
			sessionID = res.SessionID
		}
		useLast = false
		// Only "fail" retries: error, unparsed, unverified,
		// pass_with_notes and pass stop the loop.
		if res.ReviewVerdict != "fail" {
			break
		}
		if n == cfg.MaxAttempts {
			break
		}
		// Same mechanism as --findings-from.
		prompt = runfinish.ApplyFindings(basePrompt, res)
	}

	if lastRes != nil {
		lastRes.Attempts = attempts
	}

	switch {
	case attemptMode == app.RunModeStream:
		// Nothing to emit: the app streamed every attempt directly.
	case lastRes != nil && cfg.Mode == app.RunModeJSON:
		if err := json.NewEncoder(cfg.Output).Encode(lastRes); err != nil && lastErr == nil {
			lastErr = fmt.Errorf("failed to encode JSON result: %w", err)
		}
	case lastRes != nil && lastBuf != nil:
		if _, err := io.Copy(cfg.Output, lastBuf); err != nil && lastErr == nil {
			lastErr = fmt.Errorf("flush run output: %w", err)
		}
	}

	if cfg.Hook != "" && lastRes != nil {
		apprun.RunOnFinishHook(cfg.Hook, lastRes.SessionID, lastRes.ExitReason, lastRes.Usage.DeltaCostUSD, lastRes.Usage.DeltaTokens, time.Since(startAll))
	}
	return lastRes, lastErr
}

// cancelStore is the part of the session service TakeCancel needs.
type cancelStore interface {
	IsCancelRequested(ctx context.Context, sessionID string) (bool, error)
	ClearCancelRequest(ctx context.Context, sessionID string) error
}

// TakeCancel builds PassConfig.Canceled over the session store.
func TakeCancel(store cancelStore) func(ctx context.Context, sessionID string) bool {
	return func(ctx context.Context, sessionID string) bool {
		pending, err := store.IsCancelRequested(ctx, sessionID)
		if err != nil || !pending {
			return false
		}
		if err := store.ClearCancelRequest(ctx, sessionID); err != nil {
			slog.Warn("Failed to clear the honoured cancel request", "session_id", sessionID, "err", err)
		}
		return true
	}
}

// stopRefusal marks an error of StopCheck.
type stopRefusal struct{ error }

type costRefusal struct{ error }

// reason is "error" when the stop marker could not be read.
func (s stopRefusal) reason() string {
	var coded interface{ ExitCode() int }
	if errors.As(s.error, &coded) {
		return "stopped"
	}
	return "error"
}

func tokenBudgetError(n int, sessionID string, spent, cap int64) error {
	return &app.RunIncompleteError{Reason: "error", Detail: fmt.Sprintf("--until-review-pass: token budget exhausted before attempt %d: session %q spent %d tokens against --max-tokens %d", n, sessionID, spent, cap)}
}

func preAttemptExitReason(err error) string {
	var timeout *app.RunTimeoutError
	var incomplete *app.RunIncompleteError
	var cost costRefusal
	switch {
	case errors.As(err, &timeout), errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.As(err, &incomplete) && incomplete.Reason != "":
		return incomplete.Reason
	case errors.As(err, &cost):
		return "max_cost"
	default:
		return "error"
	}
}

// checkBeforeAttempt refuses to start an attempt whose budget is already
// gone: a dead context, the machine stop gate, or an exhausted
// --max-cost.
func checkBeforeAttempt(ctx context.Context, cfg PassConfig, sessionID string, n int) error {
	if err := ctx.Err(); err != nil {
		return preAttemptContextError(ctx, cfg.Role, cfg.ResumePlace, sessionID)
	}
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return preAttemptContextError(ctx, cfg.Role, cfg.ResumePlace, sessionID)
	}
	if n > 1 && cfg.Canceled != nil && cfg.Canceled(ctx, sessionID) {
		return &app.RunIncompleteError{Reason: "canceled", Detail: fmt.Sprintf("session %s cancelled by user before attempt %d", sessionID, n)}
	}
	if cfg.StopCheck != nil {
		if err := cfg.StopCheck(); err != nil {
			return stopRefusal{err}
		}
	}
	if cfg.MaxCost > 0 && cfg.Spent != nil && sessionID != "" {
		spent, known := cfg.Spent(ctx, sessionID)
		if known && spent >= cfg.MaxCost {
			return costRefusal{fmt.Errorf("--until-review-pass: cost budget exhausted before attempt %d: session %q spent $%.4f against --max-cost $%.4f", n, sessionID, spent, cfg.MaxCost)}
		}
	}
	return nil
}

// preAttemptContextError classifies a dead context before an attempt:
// an owned --timeout deadline becomes a RunTimeoutError with the resume
// command; a caller cancel and a bare deadline keep their own errors.
func preAttemptContextError(ctx context.Context, role, place, sessionID string) error {
	resume := ""
	if sessionID != "" {
		resume = review.ResumeCommand(role, place, sessionID)
	}
	var cause *watchdog.RunTimeoutCause
	if errors.As(context.Cause(ctx), &cause) && cause != nil {
		return &app.RunTimeoutError{Cause: cause, ResumeCommand: resume}
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return fmt.Errorf("rush run: canceled before the next attempt started: %w", ctx.Err())
	}
	return fmt.Errorf("rush run --until-review-pass: total --timeout expired before the next attempt could start: %w", context.DeadlineExceeded)
}
