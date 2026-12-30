package timeoutsummary_test

import (
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/agent/timeoutsummary"
	"github.com/stretchr/testify/require"
)

// Revert-check: ask any session, ask before the time, or ask twice.
func TestStepNoticeAsksTheRootOnceWhenDue(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, time.December, 30, 12, 0, 0, 0, time.UTC)
	now := at.Add(-time.Second)
	ctx := timeoutsummary.WithClock(timeoutsummary.WithTrigger(t.Context(), at), func() time.Time { return now })
	ctx = timeoutsummary.WithRoot(ctx, "root", timeoutsummary.Source{})

	_, asked := timeoutsummary.StepNotice(ctx, "root")
	require.False(t, asked, "not due yet")
	now = at
	_, asked = timeoutsummary.StepNotice(ctx, "child")
	require.False(t, asked, "only the root is asked")
	text, asked := timeoutsummary.StepNotice(ctx, "root")
	require.True(t, asked)
	require.Contains(t, text, "TIMEOUT SUMMARY REQUEST:")
	_, asked = timeoutsummary.StepNotice(ctx, "root")
	require.False(t, asked, "one request per run")
}

// Revert-check: return a text from AtTimeout without a trigger.
func TestRunWithoutTriggerIsUnchanged(t *testing.T) {
	t.Parallel()
	ctx := timeoutsummary.WithRoot(t.Context(), "root", timeoutsummary.Source{})
	_, asked := timeoutsummary.StepNotice(ctx, "root")
	require.False(t, asked)
	require.Empty(t, timeoutsummary.AtTimeout(ctx, "root", ""))
	require.Zero(t, timeoutsummary.BeforeWait(ctx, "root", nil, time.Time{}))
}
