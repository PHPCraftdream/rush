package appbatch

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/PHPCraftdream/rush/internal/agent"
	"github.com/PHPCraftdream/rush/internal/config"
)

func TestTurnStallCallTimeoutResolvesDefault(t *testing.T) {
	require.Equal(t, 30*time.Minute, TurnStallCallTimeout(nil))
	require.Equal(t, 30*time.Minute, TurnStallCallTimeout(&config.Options{}))
	require.Equal(t, 30*time.Minute, TurnStallCallTimeout(&config.Options{TurnStallTimeoutSeconds: 0}))
	require.Equal(t, 30*time.Minute, TurnStallCallTimeout(&config.Options{TurnStallTimeoutSeconds: -5}))
}

func TestTurnStallCallTimeoutPositiveOverrideSeconds(t *testing.T) {
	require.Equal(t, 45*time.Second, TurnStallCallTimeout(&config.Options{TurnStallTimeoutSeconds: 45}))
	require.Equal(t, 90*time.Minute, TurnStallCallTimeout(&config.Options{TurnStallTimeoutSeconds: 5400}))
}

func TestApplyTurnStallCallTimeoutAssignsCallOptions(t *testing.T) {
	call := &agent.CallOptions{}
	ApplyTurnStallCallTimeout(call, nil)
	require.Equal(t, 30*time.Minute, call.TurnStallTimeout)

	call = &agent.CallOptions{}
	ApplyTurnStallCallTimeout(call, &config.Options{TurnStallTimeoutSeconds: 90})
	require.Equal(t, 90*time.Second, call.TurnStallTimeout)
}
