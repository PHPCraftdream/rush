package settingsctl

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/stretchr/testify/require"
)

// runLimitsCLI executes a fresh NewLimitsCmd() against the isolated
// lockCLIEnv environment (cmdtest.Main applies testguard in TestMain).
func runLimitsCLI(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := NewLimitsCmd()
	var output bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&output)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return output.String(), err
}

func limitsGlobalRushJSON(t *testing.T) string {
	t.Helper()
	return filepath.Join(os.Getenv("RUSH_GLOBAL_DATA"), "rush.json")
}

func writeGlobalRushJSON(t *testing.T, content string) {
	t.Helper()
	path := limitsGlobalRushJSON(t)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
}

func TestLimitsSetShowClearRoundTrip(t *testing.T) {
	lockCLIEnv(t)

	out, err := runLimitsCLI(t, "set", "--max-runs", "3")
	require.NoError(t, err)
	require.Contains(t, out, "max_concurrent_runs: 3 (global config)")

	n, err := config.ResolveMaxConcurrentRuns()
	require.NoError(t, err)
	require.Equal(t, 3, n)

	raw, readErr := os.ReadFile(limitsGlobalRushJSON(t))
	if readErr == nil {
		var doc map[string]any
		require.NoError(t, json.Unmarshal(raw, &doc))
		options, ok := doc["options"].(map[string]any)
		require.True(t, ok, "options key missing from global rush.json")
		require.Equal(t, float64(3), options["max_concurrent_runs"])
	} else {
		require.ErrorIs(t, readErr, os.ErrNotExist)
	}

	out, err = runLimitsCLI(t, "show")
	require.NoError(t, err)
	require.Contains(t, out, "max_concurrent_runs: 3 (global config)")

	out, err = runLimitsCLI(t, "clear")
	require.NoError(t, err)
	require.Contains(t, out, "max_concurrent_runs cleared (0 = unlimited)")

	n, err = config.ResolveMaxConcurrentRuns()
	require.NoError(t, err)
	require.Equal(t, 0, n)

	out, err = runLimitsCLI(t, "show")
	require.NoError(t, err)
	require.Contains(t, out, "max_concurrent_runs: 0 (unlimited)")
}

func TestLimitsSetRequiresFlag(t *testing.T) {
	lockCLIEnv(t)
	_, err := runLimitsCLI(t, "set")
	require.Error(t, err)
	require.Contains(t, err.Error(), "--max-runs is required")
}

func TestLimitsSetRejectsNegative(t *testing.T) {
	lockCLIEnv(t)
	_, err := runLimitsCLI(t, "set", "--max-runs", "-1")
	require.Error(t, err)
	require.Contains(t, err.Error(), "non-negative integer")

	raw, readErr := os.ReadFile(limitsGlobalRushJSON(t))
	if readErr == nil {
		require.NotContains(t, string(raw), "max_concurrent_runs")
	} else {
		require.ErrorIs(t, readErr, os.ErrNotExist)
	}
}

func TestLimitsShowEnvOverride(t *testing.T) {
	lockCLIEnv(t)
	t.Setenv("RUSH_MAX_RUNS", "5")
	out, err := runLimitsCLI(t, "show")
	require.NoError(t, err)
	require.Contains(t, out, "max_concurrent_runs: 5 (RUSH_MAX_RUNS)")
}

func TestLimitsShowRejectsInvalidConfig(t *testing.T) {
	lockCLIEnv(t)
	writeGlobalRushJSON(t, `{"options":{"max_concurrent_runs":-2}}`)
	_, err := runLimitsCLI(t, "show")
	require.Error(t, err)
	require.Contains(t, err.Error(), "options.max_concurrent_runs")

	// ResolveMaxConcurrentRuns validates the config before the env override,
	// so restore a valid config before exercising the invalid-env path.
	writeGlobalRushJSON(t, "{}")
	t.Setenv("RUSH_MAX_RUNS", "abc")
	_, err = runLimitsCLI(t, "show")
	require.Error(t, err)
	require.Contains(t, err.Error(), "RUSH_MAX_RUNS")
}

// Breaking line: settings CLI must persist, show, and clear global provider request ceilings.
func TestLimitsMaxRequestsSetShowClearRoundTrip(t *testing.T) {
	lockCLIEnv(t)

	// CLI output assertions collapse whitespace so presentation reflow is not a false break.
	out, err := runLimitsCLI(t, "set", "--max-requests", "openai=4,anthropic=2")
	require.NoError(t, err)
	require.Contains(t, strings.Join(strings.Fields(out), " "), "max_concurrent_requests: openai=4,anthropic=2 (global config)")

	store, err := config.Load("", "", false)
	require.NoError(t, err)
	require.NotNil(t, store.Config().Options)
	require.Equal(t, map[string]int{"openai": 4, "anthropic": 2}, store.Config().Options.MaxConcurrentRequests)

	out, err = runLimitsCLI(t, "show")
	require.NoError(t, err)
	shown := strings.Join(strings.Fields(out), " ")
	require.Contains(t, shown, "max_concurrent_requests.anthropic: 2 (global config)")
	require.Contains(t, shown, "max_concurrent_requests.openai: 4 (global config)")

	out, err = runLimitsCLI(t, "clear", "--max-requests")
	require.NoError(t, err)
	require.Contains(t, strings.Join(strings.Fields(out), " "), "max_concurrent_requests cleared")

	store, err = config.Load("", "", false)
	require.NoError(t, err)
	if options := store.Config().Options; options != nil {
		require.Nil(t, options.MaxConcurrentRequests)
	}
}

// Breaking line: show accepts no provider-limit flags and must reject them.
func TestLimitsShowRejectsUnusedFlags(t *testing.T) {
	for _, flag := range []string{"--max-runs", "--max-requests"} {
		t.Run(flag, func(t *testing.T) {
			lockCLIEnv(t)
			_, err := runLimitsCLI(t, "show", flag)
			require.Error(t, err)
			require.Contains(t, err.Error(), "unknown flag")
		})
	}
}

func TestLimitsClearWhenUnset(t *testing.T) {
	lockCLIEnv(t)
	writeGlobalRushJSON(t, "{}")
	out, err := runLimitsCLI(t, "clear")
	require.NoError(t, err)
	require.True(t, strings.Contains(out, "max_concurrent_runs cleared"))
}
