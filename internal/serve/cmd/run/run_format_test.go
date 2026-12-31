package run

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- resolveDefaultHardTimeout -------------------------------------------
//
// Covers the default hard wall-clock backstop installed for `rush run` when
// no --timeout is given (or --timeout 0). The backstop prevents a true zombie
// (deadlock / a read that ignores ctx) from holding its session lock forever.
// These tests exercise the pure resolver rather than waiting hours for a real
// timer to fire.

func TestResolveDefaultHardTimeout_EmptyEnvReturnsDefault(t *testing.T) {
	// No env override → the hardcoded 6h default applies.
	assert.Equal(t, defaultHardKillTimeout, resolveDefaultHardTimeout(""),
		"empty env must yield the default backstop")
	assert.Equal(t, 6*time.Hour, resolveDefaultHardTimeout(""),
		"default backstop must be 6h (backstop-of-last-resort, not task-completion)")
}

func TestResolveDefaultHardTimeout_WhitespaceEnvReturnsDefault(t *testing.T) {
	assert.Equal(t, defaultHardKillTimeout, resolveDefaultHardTimeout("   \t "),
		"whitespace-only env must fall back to default")
}

func TestResolveDefaultHardTimeout_ValidOverrideHonored(t *testing.T) {
	// Valid duration strings (same flexible syntax as --timeout) are honored.
	cases := []struct {
		in   string
		want time.Duration
	}{
		{"900", 900 * time.Second},     // plain number = seconds
		{"30m", 30 * time.Minute},      // Go duration
		{"2h", 2 * time.Hour},          // longer override
		{"90s", 90 * time.Second},      // shorter override
		{"3600", 1 * time.Hour},        // plain seconds for 1h
		{"10000", 10000 * time.Second}, // arbitrary plain number
	}
	for _, c := range cases {
		got := resolveDefaultHardTimeout(c.in)
		assert.Equalf(t, c.want, got, "input %q", c.in)
	}
}

func TestResolveDefaultHardTimeout_InvalidFallsBackToDefault(t *testing.T) {
	// Malformed values must NOT error out a run — they silently fall back.
	invalid := []string{
		"not-a-duration",
		"abc",
		"10x",
		"---",
		"m",
		"h",
	}
	for _, in := range invalid {
		got := resolveDefaultHardTimeout(in)
		assert.Equalf(t, defaultHardKillTimeout, got,
			"invalid input %q must fall back to default, not error", in)
	}
}

func TestResolveDefaultHardTimeout_NonPositiveFallsBackToDefault(t *testing.T) {
	// 0 or negative values are meaningless for a backstop → fall back.
	for _, in := range []string{"0", "-1", "-30m", "-3600"} {
		got := resolveDefaultHardTimeout(in)
		assert.Equalf(t, defaultHardKillTimeout, got,
			"non-positive input %q must fall back to default", in)
	}
}

// --- --timeout / --idle-timeout flag defaults ----------------------------
//
// Regression coverage for the "no overall time limit by default, but a
// bounded inactivity backstop" redesign: `rush run` used to default
// --timeout to 60m; it now defaults to 0 (disabled — unbounded run) and
// relies on the stream watchdog and its bounded retries to end a genuinely
// stuck invocation. A future edit silently reverting either default would not
// otherwise be caught by any test.

func TestRunCmdTimeoutFlag_DefaultsToDisabled(t *testing.T) {
	flag := runCmd.Flags().Lookup("timeout")
	require.NotNil(t, flag, "--timeout flag must exist")
	assert.Equal(t, "0", flag.DefValue, "rush run must have no overall time limit by default")
}

// Breaking line: `strings.TrimSpace(flag) == ""` in resolveIdleTimeout, or a
// default on the flag: either makes every run end at the first silence.
func TestRunCmdIdleTimeoutFlag_IsOffByDefault(t *testing.T) {
	flag := runCmd.Flags().Lookup("idle-timeout")
	require.NotNil(t, flag, "--idle-timeout flag must exist")
	for given, want := range map[string]time.Duration{
		flag.DefValue: 0,
		"5m":          5 * time.Minute,
		"0":           idleTimeoutDisabledSentinel,
	} {
		got, err := resolveIdleTimeout(given)
		require.NoError(t, err)
		assert.Equal(t, want, got, "--idle-timeout %q", given)
	}
	_, err := resolveIdleTimeout("soon")
	require.Error(t, err)
}

func TestParseDurationFlexible(t *testing.T) {
	cases := []struct {
		in   string
		want time.Duration
	}{
		{"", 0},
		{"0", 0},
		{"900", 900 * time.Second},
		{"15m", 15 * time.Minute},
		{"90s", 90 * time.Second},
		{"1h", time.Hour},
	}
	for _, c := range cases {
		got, err := parseDurationFlexible(c.in)
		require.NoErrorf(t, err, "input %q", c.in)
		assert.Equalf(t, c.want, got, "input %q", c.in)
	}
}

func TestParseDurationFlexible_Invalid(t *testing.T) {
	_, err := parseDurationFlexible("not-a-duration")
	assert.Error(t, err)
}

func TestParseJobTimeoutFlag(t *testing.T) {
	cases := []struct {
		in   string
		want time.Duration
	}{
		{"", 0},
		{"0", -1},
		{"0s", -1},
		{"off", -1},
		{"OFF", -1},
		{" off ", -1},
		{"2m", 2 * time.Minute},
		{"90", 90 * time.Second},
	}
	for _, c := range cases {
		got, err := parseJobTimeoutFlag(c.in)
		require.NoErrorf(t, err, "input %q", c.in)
		assert.Equalf(t, c.want, got, "input %q", c.in)
	}
	for _, bad := range []string{"-1m", "bogus"} {
		_, err := parseJobTimeoutFlag(bad)
		require.Errorf(t, err, "input %q must error", bad)
	}

	flag := NewRunCmd().Flags().Lookup("job-timeout")
	require.NotNil(t, flag, "--job-timeout flag must exist")
	assert.Contains(t, flag.Usage, "background_job_idle_timeout_seconds",
		"help must document the idle config key")
}

func TestRunTimeoutSummaryLeadConfigPrecedence(t *testing.T) {
	for _, tc := range []struct {
		name       string
		configured *int
		env        string
		flag       string
		changed    bool
		want       time.Duration
	}{
		{name: "config", configured: durationPointer(42), want: 42 * time.Second},
		{name: "config zero disables", configured: durationPointer(0), want: 0},
		{name: "sub-minute config", configured: durationPointer(30), want: 30 * time.Second},
		{name: "environment wins", configured: durationPointer(42), env: "20s", want: 20 * time.Second},
		{name: "flag wins", configured: durationPointer(42), env: "20s", flag: "10s", changed: true, want: 10 * time.Second},
		{name: "default", want: defaultTimeoutSummaryLead},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveTimeoutSummaryLead(tc.flag, tc.changed, tc.env, tc.configured)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func durationPointer(seconds int) *int { return &seconds }

func TestTimeoutSummaryTriggerUsesAbsoluteCappedDeadline(t *testing.T) {
	deadline := time.Date(2026, time.December, 30, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name  string
		total time.Duration
		lead  time.Duration
		want  time.Time
		ok    bool
	}{
		{"default lead retained", 2 * time.Hour, defaultTimeoutSummaryLead, deadline.Add(-defaultTimeoutSummaryLead), true},
		{"lead capped at ten percent", 10 * time.Minute, 5 * time.Minute, deadline.Add(-time.Minute), true},
		{"one minute total gets six seconds", time.Minute, 5 * time.Minute, deadline.Add(-6 * time.Second), true},
		{"positive lead below one minute", time.Hour, 30 * time.Second, deadline.Add(-30 * time.Second), true},
		{"total under one minute", time.Minute - time.Nanosecond, time.Minute, time.Time{}, false},
		{"zero lead disables", time.Hour, 0, time.Time{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := timeoutSummaryTrigger(deadline, tc.total, tc.lead)
			require.Equal(t, tc.ok, ok)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestTimeoutSummaryLeadResolution(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want time.Duration
	}{
		{"", 0}, {"0", 0}, {"5m", 5 * time.Minute}, {"300", 5 * time.Minute}, {"30s", 30 * time.Second},
	} {
		got, err := parseTimeoutSummaryLead(tc.raw)
		require.NoError(t, err)
		require.Equal(t, tc.want, got)
	}
	_, err := parseTimeoutSummaryLead("-1m")
	require.ErrorContains(t, err, "must be zero or greater")
	_, err = parseTimeoutSummaryLead("9223372037")
	require.Error(t, err, "more seconds than a duration holds")
	_, err = parseTimeoutSummaryLead("bad")
	require.Error(t, err)
	got, err := resolveTimeoutSummaryLead("5m", false, "30s", nil)
	require.NoError(t, err)
	require.Equal(t, 30*time.Second, got)
	got, err = resolveTimeoutSummaryLead("5m", false, "", durationPointer(0))
	require.NoError(t, err)
	require.Zero(t, got)
	got, err = resolveTimeoutSummaryLead("5m", false, "", durationPointer(30))
	require.NoError(t, err)
	require.Equal(t, 30*time.Second, got)
	got, err = resolveTimeoutSummaryLead("2m", true, "30s", durationPointer(60))
	require.NoError(t, err)
	require.Equal(t, 2*time.Minute, got)
}

func TestRunCmdTimeoutSummaryLeadFlag(t *testing.T) {
	flag := NewRunCmd().Flags().Lookup("timeout-summary-lead")
	require.NotNil(t, flag)
	require.Equal(t, defaultTimeoutSummaryLead.String(), flag.DefValue)
	require.Contains(t, flag.Usage, "capped at 10%")
	require.Contains(t, flag.Usage, "positive values under 1m are valid")
	require.Contains(t, flag.Usage, "RUSH_RUN_TIMEOUT_SUMMARY_LEAD")
	long := strings.Join(strings.Fields(NewRunCmd().Long), " ")
	require.Contains(t, long, "--timeout-summary-lead (default 5m)")
	require.Contains(t, long, "shared across automatic review retries")
}
