package run

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/agent"
	"github.com/PHPCraftdream/rush/internal/app"
	"github.com/PHPCraftdream/rush/internal/app/appbatch"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/stretchr/testify/require"
)

func TestRunReportRetryFlagIsWired(t *testing.T) {
	cmd := NewRunCmd()
	flag := cmd.Flags().Lookup("report-retry")
	require.NotNil(t, flag)
	require.Equal(t, "1", flag.DefValue)
	require.NoError(t, cmd.Flags().Parse([]string{"--report-retry", "0"}))
	var overrides app.RunOverrides
	require.NoError(t, applyReportRetryOverride(cmd, &overrides))
	require.Zero(t, overrides.ReportRetries, "the CLI flag value passed into RunOverrides must be zero")
}

// Breaking line: direct `int(timeout.Seconds())` assignment overwrites omitted config and truncates zero/fractions.
func TestRunStallTimeoutFlagResolution(t *testing.T) {
	for _, tc := range []struct {
		name        string
		flagValue   string
		setFlag     bool
		configValue int
		want        time.Duration
	}{
		{name: "omitted", configValue: 75, want: 75 * time.Second},
		{name: "zero disables", flagValue: "0", setFlag: true, configValue: 90, want: 0},
		{name: "positive", flagValue: "2s", setFlag: true, configValue: 90, want: 2 * time.Second},
		{name: "fraction rounds up", flagValue: "500ms", setFlag: true, configValue: 90, want: time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := NewRunCmd()
			flag := cmd.Flags().Lookup("stall-timeout")
			previousValue, previousChanged := flag.Value.String(), flag.Changed
			t.Cleanup(func() {
				_ = flag.Value.Set(previousValue)
				flag.Changed = previousChanged
			})
			flag.Changed = false
			if tc.setFlag {
				require.NoError(t, cmd.Flags().Set("stall-timeout", tc.flagValue))
			}

			opts := &config.Options{TurnStallTimeoutSeconds: tc.configValue}
			require.NoError(t, applyStallTimeoutFlag(cmd, opts))
			call := &agent.CallOptions{TurnStallTimeout: time.Minute}
			appbatch.ApplyTurnStallCallTimeout(call, opts)
			require.Equal(t, tc.want, call.TurnStallTimeout)
		})
	}
}

func TestRunReviewerOutputLimitRefusalUsesSlotHarness(t *testing.T) {
	// Removing admission must leave the provider untouched.
	fx := newSlotFixture(t, nil)
	path := filepath.Join(fx.dataDir, "rush.json")
	body, err := os.ReadFile(path)
	require.NoError(t, err)
	const modelSlot = `"models":{"smart"`
	require.Contains(t, string(body), modelSlot)
	body = []byte(strings.Replace(string(body), modelSlot, `"models":{"reviewer":{"provider":"local","model":"m","max_tokens":2000},"smart"`, 1))
	require.NoError(t, os.WriteFile(path, body, 0o600))
	outPath := filepath.Join(fx.workspace, "refusal.json")
	stdout, err := fx.runSlotOnce(t, []string{"--role", "reviewer", "--out", outPath}, nil, "hello")
	require.ErrorContains(t, err, "reviewer_output_limit")
	outBytes, err := os.ReadFile(outPath)
	require.NoError(t, err)
	stdoutEnvelope := lastEnvelope(t, stdout)
	outEnvelope := lastEnvelope(t, string(outBytes))
	require.Equal(t, "reviewer_output_limit", stdoutEnvelope["exit_reason"])
	require.Equal(t, "reviewer_output_limit", outEnvelope["exit_reason"])
	require.Zero(t, fx.requests())
}

// TestRunPermissionFlagsRemoved pins the removal of the rush run permission
// CLI flags: neither registration nor parsing may accept them again. Revert-check:
// if any removed flag is re-registered, Lookup returns a non-nil flag and parsing
// accepts it, so the assertions fail.
func TestRunPermissionFlagsRemoved(t *testing.T) {
	cmd := NewRunCmd()
	for _, name := range []string{"restrict-run", "allow-bash", "allow-tool"} {
		require.Nil(t, cmd.Flags().Lookup(name),
			"rush run flag --%s was removed; re-registering it must fail this test", name)
		err := cmd.Flags().Parse([]string{"--" + name})
		require.Error(t, err, "passing --%s to rush run must be rejected", name)
		require.ErrorContains(t, err, "unknown flag: --"+name,
			"--%s must be rejected as an unknown cobra flag", name)
	}
}

// TestRunHelpOffersConfigNotPermissionFlags pins the run help text: it
// must not advertise the removed permission flags and must still point
// at the permissions.run config path. Revert-check: re-adding flag
// examples or flag descriptions to the help fails the NotContains
// assertions; dropping the config-path documentation from the help
// fails the Contains assertions.
func TestRunHelpOffersConfigNotPermissionFlags(t *testing.T) {
	t.Parallel()

	long := NewRunCmd().Long
	require.NotContains(t, long, "--restrict-run")
	require.NotContains(t, long, "--allow-bash")
	require.NotContains(t, long, "--allow-tool")
	require.Contains(t, long, "permissions.run")
	require.Contains(t, long, "allow_bash")
	require.Contains(t, long, "allow_tools")
}

// TestRunWriteScopeFlags pins the rush run write-scope flag set: the
// three flags must exist with the expected types, and the help text
// must document them, the scope_violation exit reason and the
// permissions.run config keys. Revert-check: removing a flag
// registration or the help documentation fails the assertions.
func TestRunWriteScopeFlags(t *testing.T) {
	t.Parallel()

	cmd := NewRunCmd()
	scopeFlag := cmd.Flags().Lookup("write-scope")
	require.NotNil(t, scopeFlag, "rush run must register --write-scope")
	require.Equal(t, "stringArray", scopeFlag.Value.Type())
	denyFlag := cmd.Flags().Lookup("write-deny")
	require.NotNil(t, denyFlag, "rush run must register --write-deny")
	require.Equal(t, "stringArray", denyFlag.Value.Type())
	revertFlag := cmd.Flags().Lookup("scope-revert")
	require.NotNil(t, revertFlag, "rush run must register --scope-revert")
	require.Equal(t, "bool", revertFlag.Value.Type())

	long := NewRunCmd().Long
	require.Contains(t, long, "--write-scope")
	require.Contains(t, long, "--write-deny")
	require.Contains(t, long, "--scope-revert")
	require.Contains(t, long, "scope_violation")
	require.Contains(t, long, "permissions.run.write_paths")
	require.Contains(t, long, "permissions.run.write_deny_paths")
}
