// Run-scoped rate-limit diagnostic sink gating: prepareExecuteRun attaches
// agent.WithRateLimitNotifySink only for CLI-origin runs that carry their
// own stderr; every other origin gets no sink at all.

package app

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"testing"

	"github.com/PHPCraftdream/rush/internal/agent"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/stretchr/testify/require"
)

// REVERT CHECK: deleting the WithRateLimitNotifySink attachment in
// prepareExecuteRun (or widening the gate past OriginCLI / req.Stderr !=
// nil) turns exactly one of the three cases below red.
func TestPrepareExecuteRun_RateLimitSinkGate(t *testing.T) {
	app := newModelEffortApp(t)

	t.Run("CLIWithStderrGetsSink", func(t *testing.T) {
		var stderr bytes.Buffer
		ctx, cancel, _, err := app.prepareExecuteRun(t.Context(), RunRequest{
			Prompt: "p", Origin: message.OriginCLI, Stderr: &stderr, HideSpinner: true,
		})
		require.NoError(t, err)
		t.Cleanup(cancel)
		require.Same(t, &stderr, agent.RateLimitNotifySinkFrom(ctx),
			"a CLI run with its own stderr must carry that stderr as its rate-limit diagnostic sink")
	})

	t.Run("CLIWithoutStderrGetsNoSink", func(t *testing.T) {
		ctx, cancel, _, err := app.prepareExecuteRun(t.Context(), RunRequest{
			Prompt: "p", Origin: message.OriginCLI, HideSpinner: true,
		})
		require.NoError(t, err)
		t.Cleanup(cancel)
		require.Nil(t, agent.RateLimitNotifySinkFrom(ctx))
	})

	t.Run("NonCLIOriginGetsNoSink", func(t *testing.T) {
		var stderr bytes.Buffer
		for _, origin := range []message.Origin{message.OriginWeb, message.OriginSDK} {
			ctx, cancel, _, err := app.prepareExecuteRun(t.Context(), RunRequest{
				Prompt: "p", Origin: origin, Stderr: &stderr, HideSpinner: true,
			})
			require.NoError(t, err)
			cancel()
			require.Nil(t, agent.RateLimitNotifySinkFrom(ctx),
				"origin %q must not receive a rate-limit diagnostic sink", origin)
		}
	})
}

// Task #225: the user message row's TextContent.ContinuationPrompt marker
// and the row's Origin must never reflect an externally supplied harness
// continuation origin. normalizeAppRunOrigin in prepareExecuteRun is the
// only gate: deleting its `req.Origin = normalizeAppRunOrigin(req.Origin)`
// assignment lets a request origin like message.OriginContinuation (or
// message.ContinuationOriginFrom(message.OriginWeb)) reach PromptComponent,
// which then stamps the reserved ContinuationPrompt=true part marker on the
// persisted user row — so every case below goes red on the marker
// assertion FIRST, before any origin check.
func TestExecuteRun_ContinuationOriginGating_UserRowMarker(t *testing.T) {
	// Real App, serial (the fixture uses t.Setenv), clean SSE answers so
	// the run itself completes normally.
	app := newContinuationAppWithStub(t, false, func(_ int, w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, sseChunk("ok"))
		_, _ = fmt.Fprint(w, sseStopChunk)
		_, _ = fmt.Fprint(w, sseDone)
	})

	cases := []struct {
		name     string
		origin   message.Origin
		reserved bool
	}{
		{name: "ReservedBareMarker", origin: message.OriginContinuation, reserved: true},
		{name: "ReservedDerivedFromWeb", origin: message.ContinuationOriginFrom(message.OriginWeb), reserved: true},
		{name: "CLI", origin: message.OriginCLI},
		{name: "Web", origin: message.OriginWeb},
		{name: "SDK", origin: message.OriginSDK},
		{name: "API", origin: message.OriginAPI},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Unknown continue ids get get-or-create semantics with that
			// exact id (apprun.ResolveSession), so each case owns a fresh
			// session whose rows are entirely its own.
			sessionID := fmt.Sprintf("continuation-origin-gate-%d-%s", i, tc.origin)
			_, err := app.ExecuteRun(context.Background(), RunRequest{
				Prompt:            "p",
				Origin:            tc.origin,
				ContinueSessionID: sessionID,
				Overrides:         RunOverrides{ModelRole: config.SelectedModelTypeSmart},
				Mode:              RunModeJSON,
				Stdout:            io.Discard,
				Stderr:            io.Discard,
				HideSpinner:       true,
			})
			require.NoError(t, err)

			msgs, listErr := app.Messages.List(context.Background(), sessionID)
			require.NoError(t, listErr)
			var user *message.Message
			for idx := range msgs {
				if msgs[idx].Role == message.User {
					user = &msgs[idx]
					break
				}
			}
			require.NotNil(t, user, "the run must persist a user message row")

			// FIRST: the durable structural marker must never be stamped
			// from an external request origin (revert check keys here).
			marked := false
			for _, part := range user.Parts {
				if txt, ok := part.(message.TextContent); ok && txt.ContinuationPrompt {
					marked = true
					break
				}
			}
			require.False(t, marked,
				"origin %q must not stamp TextContent.ContinuationPrompt on the persisted user row", tc.origin)

			// THEN: the row's origin must never carry the reserved
			// continuation marker either.
			if tc.reserved {
				require.False(t, message.OriginIsContinuation(user.Origin),
					"reserved origin %q must be normalized away, got row origin %q", tc.origin, user.Origin)
			} else {
				require.Equal(t, tc.origin, user.Origin,
					"an ordinary origin must reach the row unchanged")
			}
		})
	}
}
