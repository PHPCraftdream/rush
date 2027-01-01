package provpeak

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdtest"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

const (
	localPauseGlobalFixture  = `{"providers":{"zai":{"name":"Zai","type":"openai","api_key":"sk-1234567890abcdef","base_url":"https://api.example.test/v1","models":[{"id":"fixture"}],"peak_hours":{"start":"09:00","end":"18:00"}}}}`
	localPauseMessageFixture = `{"providers":{"zai":{"peak_hours":{"message":"quota"}}}}`
)

func runLocalPauseCommand(t *testing.T, real *cobra.Command, localJSON, args string) (stdout, globalPath, workspacePath string, runErr error) {
	t.Helper()
	cmd := &cobra.Command{
		RunE: func(carrier *cobra.Command, args []string) error {
			dir, err := carrier.Flags().GetString("data-dir")
			if err != nil {
				return err
			}
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(dir, "rush.json"), []byte(localJSON), 0o644); err != nil {
				return err
			}
			return real.RunE(carrier, args)
		},
	}
	cmd.Flags().AddFlagSet(real.Flags())
	return cmdtest.RunProvidersCmdInIsolatedAppFull(t, cmd, localPauseGlobalFixture, args, ".rush")
}

// Breaking line: restore entry == nil drops the inherited legacy window.
func TestPeakHoursLocalPauseMaterializesEffectiveWindow(t *testing.T) {
	now := time.Date(2026, time.December, 31, 10, 0, 0, 0, time.Local)
	original := peakHoursNow
	peakHoursNow = func() time.Time { return now }
	defer func() { peakHoursNow = original }()

	_, globalPath, workspacePath, err := runLocalPauseCommand(
		t, peakHoursPauseCmd, localPauseMessageFixture, "zai 1h --local",
	)
	require.NoError(t, err)
	require.NotEmpty(t, workspacePath)
	raw, err := os.ReadFile(workspacePath)
	require.NoError(t, err)
	policy := localPausePolicy(t, raw)
	require.Equal(t, "quota", policy.Message)
	require.Equal(t, []config.PeakHoursWindowSpec{{Start: "09:00", End: "18:00"}}, policy.Windows)
	require.Equal(t, now.Add(time.Hour).Format(time.RFC3339), policy.PausedUntil)
	until, err := time.Parse(time.RFC3339, policy.PausedUntil)
	require.NoError(t, err)
	paused := policy.Evaluate(now.Add(30 * time.Minute))
	require.True(t, paused.InPeak)
	require.True(t, paused.Paused)
	require.False(t, paused.Blocked)
	expired := policy.Evaluate(until.Add(time.Minute))
	require.True(t, expired.InPeak)
	require.False(t, expired.Paused)
	require.True(t, expired.Blocked)

	globalRaw, err := os.ReadFile(globalPath)
	require.NoError(t, err)
	require.JSONEq(t, localPauseGlobalFixture, string(globalRaw))

	_, _, resumedPath, err := runLocalPauseCommand(t, peakHoursResumeCmd, string(raw), "zai --local")
	require.NoError(t, err)
	resumedRaw, err := os.ReadFile(resumedPath)
	require.NoError(t, err)
	resumed := localPausePolicy(t, resumedRaw)
	require.Empty(t, resumed.PausedUntil)
	require.Equal(t, "quota", resumed.Message)
	require.Equal(t, policy.Windows, resumed.Windows)
}

// Breaking line: drop `pol.Windows = nil` for a local entry with half a window.
func TestPeakHoursLocalPauseCompletesHalfWindow(t *testing.T) {
	now := time.Date(2026, time.December, 31, 12, 0, 0, 0, time.Local)
	original := peakHoursNow
	peakHoursNow = func() time.Time { return now }
	defer func() { peakHoursNow = original }()

	for local, want := range map[string]config.PeakHoursWindowSpec{
		`{"start":"10:00"}`: {Start: "10:00", End: "18:00"},
		`{"end":"17:00"}`:   {Start: "09:00", End: "17:00"},
	} {
		t.Run(local, func(t *testing.T) {
			_, _, path, err := runLocalPauseCommand(
				t, peakHoursPauseCmd, `{"providers":{"zai":{"peak_hours":`+local+`}}}`, "zai 1h --local",
			)
			require.NoError(t, err)
			raw, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, []config.PeakHoursWindowSpec{want}, localPausePolicy(t, raw).Windows)
		})
	}
}

// Breaking line: in writePeakEntry remove the field in every scope, so a resume drops the explicit off.
func TestPeakHoursLocalPauseNullAndEmptyStayOff(t *testing.T) {
	now := time.Date(2026, time.December, 31, 10, 0, 0, 0, time.Local)
	original := peakHoursNow
	peakHoursNow = func() time.Time { return now }
	defer func() { peakHoursNow = original }()

	for _, tc := range []struct {
		name string
		peak string
	}{
		{name: "null", peak: "null"},
		{name: "empty", peak: `{"timezone":"UTC","windows":[]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			localJSON := `{"providers":{"zai":{"peak_hours":` + tc.peak + `}}}`
			_, _, path, err := runLocalPauseCommand(t, peakHoursPauseCmd, localJSON, "zai 1h --local")
			require.NoError(t, err)
			require.NotEmpty(t, path)
			raw, err := os.ReadFile(path)
			require.NoError(t, err)
			policy := localPausePolicy(t, raw)
			require.Empty(t, policy.Windows)
			status := policy.Evaluate(now)
			require.False(t, status.InPeak)
			require.True(t, status.Paused)
			require.False(t, status.Blocked)
			require.True(t, now.Add(time.Hour).Equal(status.PausedUntil))

			_, _, path, err = runLocalPauseCommand(t, peakHoursResumeCmd, string(raw), "zai --local")
			require.NoError(t, err)
			raw, err = os.ReadFile(path)
			require.NoError(t, err)
			var doc struct {
				Providers map[string]map[string]json.RawMessage `json:"providers"`
			}
			require.NoError(t, json.Unmarshal(raw, &doc))
			require.Contains(t, doc.Providers["zai"], "peak_hours", "resume must keep the explicit local off")
		})
	}
}

// Breaking line: over-limit pause errors must leave global rush.json bytes untouched.
// Revert check: remove the day-count guard before multiplication.
func TestPeakHoursPauseDurationCLIValidation(t *testing.T) {
	now := time.Date(2026, time.December, 31, 10, 0, 0, 0, time.Local)
	original := peakHoursNow
	peakHoursNow = func() time.Time { return now }
	defer func() { peakHoursNow = original }()

	for _, duration := range []string{"213504d", "7d1s"} {
		t.Run(duration, func(t *testing.T) {
			_, path, _, runErr := cmdtest.RunProvidersCmdInIsolatedAppFull(
				t, peakHoursPauseCmd, localPauseGlobalFixture, "zai "+duration, "",
			)
			require.Error(t, runErr)
			require.Equal(t,
				`peak pause "`+duration+`": extends beyond the 168h0m0s maximum window`,
				strings.Join(strings.Fields(runErr.Error()), " "),
			)
			raw, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, localPauseGlobalFixture, string(raw))
		})
	}

	_, path, _, runErr := cmdtest.RunProvidersCmdInIsolatedAppFull(
		t, peakHoursPauseCmd, localPauseGlobalFixture, "zai 7d", "",
	)
	require.NoError(t, runErr)
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	policy := localPausePolicy(t, raw)
	require.Equal(t, now.Add(7*24*time.Hour).Format(time.RFC3339), policy.PausedUntil)
}

func localPausePolicy(t *testing.T, raw []byte) *config.PeakHoursPolicy {
	t.Helper()
	var doc struct {
		Providers map[string]struct {
			PeakHours *config.ProviderPeakHours `json:"peak_hours"`
		} `json:"providers"`
	}
	require.NoError(t, json.Unmarshal(raw, &doc))
	require.NotNil(t, doc.Providers["zai"].PeakHours)
	require.NotNil(t, doc.Providers["zai"].PeakHours.Policy)
	return doc.Providers["zai"].PeakHours.Policy
}
