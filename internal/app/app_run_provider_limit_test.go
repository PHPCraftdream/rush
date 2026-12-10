package app

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/agent/runtime/contract/agentcall"
	"github.com/stretchr/testify/require"
)

// Revert-check: the Codex-shaped response latches provider_limit through
// status, reset, and classification.
func TestCLIProviderLimit1282CodexShape(t *testing.T) {
	// https://github.com/acmiyaguchi/fen/issues/583; not reproduced locally.
	setProviderMaxRetriesForTest(t, 1)
	h := newLoopHarness(t, func(_ *loopHarness, w http.ResponseWriter, _ []byte, _ bool, _ int) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = fmt.Fprint(w, `{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached","resets_in_seconds":1800}}`)
	})
	before := time.Now()
	result, _, err := h.run(loopCtx(t), RunOverrides{})
	require.Error(t, err)
	require.Equal(t, "provider_limit", result.ExitReason)
	require.NotEmpty(t, result.ResumeCommand)
	reset, parseErr := time.Parse(time.RFC3339, result.QuotaResetAt)
	require.NoError(t, parseErr)
	require.True(t, reset.After(before.Add(29*time.Minute)))
	// initial attempt + 1 pinned retry: a hard-quota response IS retried before the latch.
	require.EqualValues(t, agentcall.ProviderMaxRetries+1, h.requests.Load())
}
