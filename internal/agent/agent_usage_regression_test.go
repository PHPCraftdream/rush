package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/provider/cliprovider/clipspec"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/provauth"
	"github.com/PHPCraftdream/rush/internal/kit/sync/csync"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/stretchr/testify/require"
)

func TestAddStepUsageTokensUsesLargestTotal(t *testing.T) {
	// Revert-check: removing TotalTokens from the per-step cap calculation
	// makes the first assertion return only 15 instead of 30.
	got := provauth.AddStepUsageTokens(0, fantasy.Usage{InputTokens: 10, OutputTokens: 5, TotalTokens: 30})
	require.EqualValues(t, 30, got, "provider-reported total includes tokens absent from the parts")

	got = provauth.AddStepUsageTokens(0, fantasy.Usage{
		InputTokens: 20, CacheReadTokens: 4, CacheCreationTokens: 6, OutputTokens: 10, TotalTokens: 25,
	})
	require.EqualValues(t, 40, got, "parts must win when their sum exceeds TotalTokens")
}

func TestApplyStepUsageEnforcesTotalTokensIndependentOfCumulativeUsage(t *testing.T) {
	env := testEnv(t)
	sess, err := env.sessions.Create(t.Context(), "provider total token cap")
	require.NoError(t, err)

	assistant, err := env.messages.Create(t.Context(), sess.ID, message.CreateMessageParams{Role: "assistant"})
	require.NoError(t, err)

	ts := &turnStream{
		a:                &sessionAgent{sessions: env.sessions, messages: env.messages, activeRequests: csync.NewMap[string, context.CancelFunc]()},
		ctx:              t.Context(),
		genCtx:           t.Context(),
		call:             SessionAgentCall{SessionID: sess.ID, MaxTokens: 500},
		smartModel:       Model{Model: &mockModel{}},
		currentAssistant: &assistant,
	}
	// A single step is under the cap by its parts (100) but over by the
	// provider's TotalTokens (750); this pins TotalTokens handling without
	// depending on multiple-step accumulation.
	step := fantasy.StepResult{Response: fantasy.Response{Usage: fantasy.Usage{
		InputTokens: 40, OutputTokens: 60, TotalTokens: 750,
	}}}
	_, err = ts.applyStepUsage(step)
	require.NoError(t, err)
	err = ts.enforceRunawayCaps(sess, message.FinishReasonEndTurn)
	require.Error(t, err)
	require.Contains(t, err.Error(), "750 tokens exceeds max 500")
}

func TestApplyStepUsageEnforcesCumulativeTokenCap(t *testing.T) {
	env := testEnv(t)
	sess, err := env.sessions.Create(t.Context(), "cumulative token cap")
	require.NoError(t, err)

	assistant, err := env.messages.Create(t.Context(), sess.ID, message.CreateMessageParams{Role: "assistant"})
	require.NoError(t, err)

	ts := &turnStream{
		a:                &sessionAgent{sessions: env.sessions, messages: env.messages, activeRequests: csync.NewMap[string, context.CancelFunc]()},
		ctx:              t.Context(),
		genCtx:           t.Context(),
		call:             SessionAgentCall{SessionID: sess.ID, MaxTokens: 150},
		smartModel:       Model{Model: &mockModel{}},
		currentAssistant: &assistant,
	}
	// Two 100-token steps cross the cap cumulatively; TotalTokens is absent,
	// isolating cumulative step accounting from provider-reported totals.
	for i := 0; i < 2; i++ {
		step := fantasy.StepResult{Response: fantasy.Response{Usage: fantasy.Usage{
			InputTokens: 40, OutputTokens: 60,
		}}}
		_, err := ts.applyStepUsage(step)
		require.NoError(t, err)
		if i == 0 {
			require.NoError(t, ts.enforceRunawayCaps(sess, message.FinishReasonEndTurn), "one step stays under the 150-token cap")
			continue
		}
		err = ts.enforceRunawayCaps(sess, message.FinishReasonEndTurn)
		require.Error(t, err, "two steps total 200 tokens and must exceed the cap")
		require.Contains(t, err.Error(), "200 tokens exceeds max 150")
	}
}

// A CLI's own cost reaches the session, and its spent cap is rush's max-cost
// abort even while the sum is still under the limit.
//
// Revert-check: agent_turn_step.go: drop CLIBudgetSpent from the max-cost condition.
func TestApplyStepUsageCLICostAndSpentCap(t *testing.T) {
	env := testEnv(t)
	sess, err := env.sessions.Create(t.Context(), "cli spend cap")
	require.NoError(t, err)

	assistant, err := env.messages.Create(t.Context(), sess.ID, message.CreateMessageParams{Role: "assistant"})
	require.NoError(t, err)

	ts := &turnStream{
		a:                &sessionAgent{sessions: env.sessions, messages: env.messages, activeRequests: csync.NewMap[string, context.CancelFunc]()},
		ctx:              t.Context(),
		genCtx:           t.Context(),
		call:             SessionAgentCall{SessionID: sess.ID, MaxCost: 5},
		smartModel:       Model{Model: &mockModel{}},
		currentAssistant: &assistant,
	}
	var run clipspec.RunUsage
	run.Observe(nil, []byte(`{"type":"result","subtype":"error_max_budget_usd","total_cost_usd":0.2}`))
	step := fantasy.StepResult{Response: fantasy.Response{ProviderMetadata: run.Metadata()}}
	ts.stepHistory = []fantasy.StepResult{step}

	_, err = ts.applyStepUsage(step)
	require.NoError(t, err)
	spent, err := env.sessions.SubtreeBudget(t.Context(), sess.ID)
	require.NoError(t, err)
	require.InDelta(t, 0.2, spent, 1e-9)
	err = ts.enforceRunawayCaps(sess, message.FinishReasonEndTurn)
	require.Error(t, err)
	require.Contains(t, err.Error(), "exceeds max")
}

// RUSH-GUARD-REVIEW defect 2, mutation-kill contract for the coordinator
// call sites: the output-limit derivation in coordinator_run.go (initial
// call and the 401-rebuild rebuildCall) must go through MaxOutputTokensFor
// — the clamp to the catalog's maximum output. Reverting either site to
// the raw DefaultMaxTokens/ModelCfg.MaxTokens selection (no clamp) makes
// this test fail, which the direct MaxOutputTokensFor unit tests alone
// cannot catch.
func TestCoordinatorMaxOutputTokensSitesUseClampedHelper(t *testing.T) {
	source, err := os.ReadFile(filepath.Join("coordinator_run.go"))
	require.NoError(t, err)
	text := string(source)

	sites := strings.Count(text, "maxOutputTokens := MaxOutputTokensFor(model.CatwalkCfg, model.ModelCfg.MaxTokens)")
	require.Equal(t, 2, sites,
		"both coordinator derivation sites (initial call and rebuildCall) must use MaxOutputTokensFor")

	require.NotContains(t, text, "maxOutputTokens := model.CatwalkCfg.DefaultMaxTokens",
		"the unclamped derivation must never come back")
	require.NotContains(t, text, "maxOutputTokens = model.ModelCfg.MaxTokens",
		"the unclamped operator override must never come back")
}
