package clipstream

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/provider/cliprovider/clipspec"
	"github.com/PHPCraftdream/rush/internal/kit/sync/csync"
)

// costTurns runs a two-turn conversation: the second request resumes the CLI
// session of the first. It returns each turn's reported cost.
func costTurns(t *testing.T, version string, first, second []float64) (float64, float64) {
	t.Helper()
	var totals []float64
	m := &cliModel{
		spec: CLISpec{
			ModelID: "cli-claude-cost", Binary: "bash", NoPTY: true, SupportsResume: true,
			PromptFlag: "-p", StdinPrintFlag: "-p", NewPartParser: clipspec.ClaudePartParser,
			BuildArgs: func(bool) []string {
				script := "cat >/dev/null; printf '%s\\n' " +
					`'{"type":"system","subtype":"init","session_id":"cli-cost","claude_code_version":"` + version + `"}' ` +
					`'{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"ok"}}}'`
				for _, total := range totals {
					script += fmt.Sprintf(` '{"type":"result","total_cost_usd":%g}'`, total)
				}
				return []string{"-c", script}
			},
		},
		cliSessions: csync.NewMap[string, CLISessionEntry](), workingDir: t.TempDir(),
	}
	ctx := context.WithValue(t.Context(), SessionIDContextKey, "cost-session")
	run := func(prompt fantasy.Prompt, results []float64) float64 {
		totals = results
		stream, err := m.Stream(ctx, fantasy.Call{Prompt: prompt})
		if err != nil {
			t.Fatalf("Stream() error: %v", err)
		}
		cost := math.NaN()
		for part := range stream {
			switch part.Type {
			case fantasy.StreamPartTypeError:
				t.Fatalf("stream error: %v", part.Error)
			case fantasy.StreamPartTypeFinish:
				if usd, ok := clipspec.ReportedCostUSD(part.ProviderMetadata); ok {
					cost = usd
				}
			}
		}
		return cost
	}
	prompt := fantasy.Prompt{fantasy.NewUserMessage("one")}
	a := run(prompt, first)
	prompt = append(prompt, fantasy.Message{
		Role: fantasy.MessageRoleAssistant, Content: []fantasy.MessagePart{fantasy.TextPart{Text: "ok"}},
	}, fantasy.NewUserMessage("two"))
	return a, run(prompt, second)
}

// claude repeats a running total: several results are not summed, and a
// resumed session's earlier spend is not charged again.
//
// Revert-check: cost.go: sum the totals in observe; or provider_stream.go: drop
// `resumedCost = entry.CostUSD`.
func TestStreamChargesResumedCostOnce(t *testing.T) {
	first, second := costTurns(t, "2.1.300", []float64{0.4, 0.5}, []float64{0.8})
	if math.Abs(first-0.5) > 1e-9 || math.Abs(second-0.3) > 1e-9 {
		t.Fatalf("turn costs = %v, %v, want 0.5 and 0.3", first, second)
	}
}

// Before 2.1.277 a resumed claude counts from zero.
//
// Revert-check: cost.go restores: always return true.
func TestStreamKeepsWholeCostOfOldCLIAfterResume(t *testing.T) {
	_, second := costTurns(t, "2.1.200", []float64{0.5}, []float64{0.8})
	if math.Abs(second-0.8) > 1e-9 {
		t.Fatalf("second turn cost = %v, want 0.8", second)
	}
}

const spentCapResult = `{"type":"result","subtype":"error_max_budget_usd","is_error":true,"total_cost_usd":1.6}` + "\n"

// claude's own cap ends the turn normally, with its cost, though it exits
// non-zero.
//
// Revert-check: provider_stream.go: drop the usage.BudgetStop block.
func TestStreamSpentCapFinishesTheTurn(t *testing.T) {
	_, finish := guardedRun(t, clipspec.RunGuard{BudgetUSD: 1.5}, spentCapResult, errors.New("exit status 1"))
	usd, ok := clipspec.ReportedCostUSD(finish.ProviderMetadata)
	if !ok || usd != 1.6 || !clipspec.BudgetStopped(finish.ProviderMetadata) {
		t.Fatalf("finish metadata = %+v", finish.ProviderMetadata)
	}
}

// A summary cut by the cap stays an error.
//
// Revert-check: turn_guard.go NewTurnGuard: leave budgetFails unset.
func TestStreamSpentCapFailsASummary(t *testing.T) {
	model := &cliModel{
		spec: clipspec.ClaudeSpec("cli-claude-sonnet", "Claude", "sonnet", 1), workingDir: t.TempDir(),
		streamProcess: func(bool, []string) procHandle {
			return procHandle{
				stdout: strings.NewReader(spentCapResult), kill: func() {},
				wait: func() (string, error) { return "", nil },
			}
		},
	}
	ctx := clipspec.BudgetStopFails(clipspec.WithRunGuard(t.Context(), clipspec.RunGuard{BudgetUSD: 1.5}))
	if _, err := model.Generate(ctx, fantasy.Call{}); err == nil {
		t.Fatal("a spent cap must fail the summary")
	}
}
