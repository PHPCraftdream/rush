package drainctl

import (
	"context"
	"log/slog"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/provider/cliprovider/clipspec"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/contract/agentcall"
)

// minCLIBudgetUSD is passed for a spent budget: zero would mean no cap.
const minCLIBudgetUSD = 0.01

// SubtreeBudgeter reads what the session tree has already spent.
type SubtreeBudgeter interface {
	SubtreeBudget(ctx context.Context, sessionID string) (float64, error)
}

// WithCLIRunGuard hands a CLI model this call's remaining caps and the loop
// rule: its whole turn is one step, so the between-step checks never run inside
// it. Always sets a value, so a child turn does not inherit its parent's.
func WithCLIRunGuard(ctx context.Context, budgets SubtreeBudgeter, call agentcall.SessionAgentCall) context.Context {
	guard := clipspec.RunGuard{Loop: cliLoop, Notices: agentcall.RateLimitNotifySinkFrom(ctx)}
	if call.MaxCost > 0 {
		spent, err := budgets.SubtreeBudget(ctx, call.SessionID)
		if err != nil {
			slog.Warn("agent: cannot read the spent budget, passing the whole cap to the CLI", "session_id", call.SessionID, "err", err)
			spent = 0
		}
		guard.BudgetUSD = max(call.MaxCost-spent, minCLIBudgetUSD)
	}
	if call.MaxTokens > 0 {
		var spent int64
		if call.Recovery != nil {
			spent = call.Recovery.Spent.Load()
		}
		guard.MaxTokens = max(call.MaxTokens-spent, 1)
	}
	return clipspec.WithRunGuard(ctx, guard)
}

func cliLoop(steps []fantasy.StepResult) (clipspec.LoopStop, bool) {
	found, detail := HasRepeatedToolCalls(steps, LoopDetectionWindowSize, LoopDetectionMaxRepeats)
	return clipspec.LoopStop{ToolName: detail.ToolName, Count: detail.Count, Threshold: detail.Threshold}, found
}

// CLIBudgetSpent reports that the step just finished ended on the CLI's own
// spend cap: the max-cost abort applies even if rounding leaves the sum under.
func CLIBudgetSpent(history []fantasy.StepResult) bool {
	return len(history) > 0 && clipspec.BudgetStopped(history[len(history)-1].ProviderMetadata)
}

// StepLoop is the loop verdict for the step just finished: the one a CLI stream
// reached inside it, else the rule over the turn's steps.
func StepLoop(history []fantasy.StepResult) (bool, LoopDetail) {
	if stop, ok := clipspec.StreamLoop(history[len(history)-1].ProviderMetadata); ok {
		return true, LoopDetail{ToolName: stop.ToolName, Count: stop.Count, Threshold: stop.Threshold}
	}
	return HasRepeatedToolCalls(history, LoopDetectionWindowSize, LoopDetectionMaxRepeats)
}
