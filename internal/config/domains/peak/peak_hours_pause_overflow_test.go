package peak

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Revert check: remove the day-count guard before multiplication.
func TestParsePeakPauseRejectsOverflowBeforeSevenDayCheck(t *testing.T) {
	now := time.Date(2026, time.December, 31, 12, 0, 0, 0, time.UTC)
	for _, spec := range []string{"7d1s", "213504d", "7d7d", "4294967295d", "1h9223372036854775807ns"} {
		_, err := ParsePeakPauseDuration(spec, now)
		require.Error(t, err, "%s must exceed the budget without overflowing", spec)
	}
	until, err := ParsePeakPauseDuration("7d", now)
	require.NoError(t, err)
	require.Equal(t, now.Add(7*24*time.Hour), until)
}
