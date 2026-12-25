package agent

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/agent/runtime/exec/titlegen"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/clibridge"
	usagepolicy "github.com/PHPCraftdream/rush/internal/agent/runtime/policy/usage"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/provider/cliprovider"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/stretchr/testify/require"

	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/retrycls"
)

// Every run of a failing claude is billed once: the turn, both title attempts
// and both kinds of summary.
//
// Revert-check: agent_turn.go, turn_budget.go, summarize_flow.go or
// titlegen/generate.go: pass the plain context to that Stream call.
func TestFailedCLIRunIsCharged(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("RUSH_GLOBAL_CONFIG", t.TempDir())
	t.Setenv("RUSH_GLOBAL_DATA", t.TempDir())
	const result = `{"type":"result","subtype":"error_during_execution","is_error":true,"result":"boom","total_cost_usd":0.25}`
	name, script := "claude", "#!/bin/sh\nprintf '%s\\n' '"+result+"'\nexit 1\n"
	if runtime.GOOS == "windows" {
		name, script = "claude.cmd", "@echo off\r\necho "+result+"\r\nexit /b 1\r\n"
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(script), 0o700))
	t.Setenv("PATH", dir)

	p := cliprovider.New(t.TempDir(), t.TempDir(), func() bool { return true }, nil, nil, nil)
	lm, err := p.LanguageModel(t.Context(), "cli-claude-sonnet")
	require.NoError(t, err)
	model := Model{Model: lm, CatwalkCfg: catwalk.Model{ContextWindow: 200000, DefaultMaxTokens: 1000}}
	env := testEnv(t)
	a := NewSessionAgent(SessionAgentOptions{
		SmartModel: model, FastModel: model, Sessions: env.sessions, Messages: env.messages,
		DisableAutoSummarize: true,
	}).(*sessionAgent)

	// The line break sends the prompt over stdin, so no PTY is opened.
	const prompt = "answer\nme"
	newSession := func() string {
		sess, err := env.sessions.Create(t.Context(), "failed cli cost")
		require.NoError(t, err)
		for range 4 {
			_, err = env.messages.Create(t.Context(), sess.ID, message.CreateMessageParams{
				Role: message.User, Parts: []message.ContentPart{message.TextContent{Text: prompt}},
			})
			require.NoError(t, err)
		}
		return sess.ID
	}
	requireCost := func(sessionID string, want float64) {
		sess, err := env.sessions.Get(t.Context(), sessionID)
		require.NoError(t, err)
		require.InDelta(t, want, sess.OwnCost, 1e-9)
	}

	turn := newSession()
	_, err = a.Run(t.Context(), SessionAgentCall{SessionID: turn, Prompt: prompt, MaxOutputTokens: 100})
	require.ErrorContains(t, err, "boom")
	requireCost(turn, 0.25)

	title := newSession()
	a.titleGen.Generate(t.Context(), title, prompt, titlegen.Config{SmartModel: model, FastModel: model})
	requireCost(title, 0.5)

	summary := newSession()
	require.ErrorContains(t, a.runSummarizeBody(t.Context(), summary, nil, model, ""), "boom")
	requireCost(summary, 0.25)

	silent := newSession()
	require.ErrorContains(t, a.runSummarizeSilent(t.Context(), silent, nil, model, ""), "boom")
	requireCost(silent, 0.25)
}

// Revert-check: removing mapCLIExitError in cliprovider.Stream must fail hard-wall checks; all wording here is synthetic, not captured CLI output.
func TestSyntheticCLIQuotaPolicy(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("RUSH_GLOBAL_CONFIG", t.TempDir())
	t.Setenv("RUSH_GLOBAL_DATA", t.TempDir())
	name := "gemini"
	if runtime.GOOS == "windows" {
		name += ".cmd"
	}
	fake := filepath.Join(dir, name)
	t.Setenv("PATH", dir)
	for _, tc := range []struct {
		name, text string
		hard       bool
	}{
		{"usage reset", "Usage limit reached. Your limit will reset at 2026-06-17 14:49:28", true},
		{"quota", "quota exceeded", true},
		{"generic rate", "HTTP 429 rate limit", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			script := "#!/bin/sh\nprintf '%s\\n' '" + tc.text + "' >&2\nexit 1\n"
			if runtime.GOOS == "windows" {
				script = "@echo off\r\necho " + tc.text + " 1>&2\r\nexit /b 1\r\n"
			}
			require.NoError(t, os.WriteFile(fake, []byte(script), 0o700))
			resolved, err := exec.LookPath("gemini")
			require.NoError(t, err)
			require.Equal(t, fake, resolved, "must resolve only the isolated fake CLI")
			p := cliprovider.New(t.TempDir(), t.TempDir(), func() bool { return true }, nil, nil, nil)
			model, err := p.LanguageModel(context.Background(), "cli-gemini-pro")
			require.NoError(t, err)
			_, err = model.Generate(context.Background(), fantasy.Call{Prompt: fantasy.Prompt{fantasy.NewUserMessage("synthetic test")}})
			require.Error(t, err)
			require.Equal(t, classTerminal, classifyProviderError(err))
			require.Equal(t, tc.hard, clibridge.IsHardQuotaLimit(err))
			require.False(t, retrycls.IsRateLimitError(err), "generic rate text remains generic terminal, not retryable")
			var exit *exec.ExitError
			require.True(t, errors.As(err, &exit))
			if tc.name == "usage reset" {
				reset, ok := usagepolicy.QuotaLimitResetTime(err, time.Now())
				require.True(t, ok)
				cst := time.FixedZone("CST", 8*60*60)
				expected := time.Date(2026, time.June, 17, 14, 49, 28, 0, cst)
				require.Equal(t, "2026-06-17T14:49:28+08:00", reset.In(cst).Format(time.RFC3339))
				require.Equal(t, expected.Format(time.RFC3339), reset.In(cst).Format(time.RFC3339))
			}
		})
	}
}
