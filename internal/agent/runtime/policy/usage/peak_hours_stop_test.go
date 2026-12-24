package usage

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestPeakHoursStoppedFinishText(t *testing.T) {
	t.Run("generic error falls back gracefully", func(t *testing.T) {
		underlying := errors.New("provider zai is in peak hours (08:00–12:00), refusing until 12:00")
		msg, details := PeakHoursStoppedFinishText(underlying)

		if msg == "" {
			t.Fatal("message must be non-empty — empty message looks identical to a voluntary finish")
		}
		if details == "" {
			t.Fatal("details must be non-empty")
		}
		if !strings.Contains(details, underlying.Error()) {
			t.Errorf("details %q must include the underlying checkPeakHours error verbatim (provider/window/reopen time)", details)
		}
		if !strings.Contains(strings.ToLower(details), "resume") {
			t.Errorf("details %q should instruct the orchestrator to schedule a resume", details)
		}
		if !strings.Contains(strings.ToLower(details), "not a crash") {
			t.Errorf("details %q should clarify this is an intentional stop, not a crash", details)
		}
	})

	t.Run("PeakHoursError yields an exact, cron-ready resume timestamp", func(t *testing.T) {
		reopensAt := time.Date(2026, 7, 8, 12, 0, 0, 0, time.Local)
		err := &PeakHoursError{ProviderID: "zai", Start: "08:00", End: "12:00", ReopensAt: reopensAt}
		_, details := PeakHoursStoppedFinishText(err)

		if !strings.Contains(details, "RESUME AT") {
			t.Fatalf("details %q must contain an explicit RESUME AT line an orchestrator can act on", details)
		}
		if !strings.Contains(details, reopensAt.Format(time.RFC3339)) {
			t.Errorf("details %q must contain the exact RFC3339 reopen timestamp for unambiguous cron scheduling, want %s", details, reopensAt.Format(time.RFC3339))
		}
	})
}

// Regression for the §8 texts2 finding: the scheduling paragraph must be
// appended only when a concrete structured ReopensAt time is known; the
// unknown-time text must state no time is known and defer to the operator.
func TestPeakHoursGuidance_SchedulingParagraphGatedOnKnownReopenTime(t *testing.T) {
	knownParagraph := "If an orchestrating agent is driving this session: schedule a resume " +
		"for RESUME AT above (e.g. CronCreate / a scheduled wakeup) and " +
		"re-invoke `rush run --role <this run's role> --session <this session>` then — do not retry " +
		"immediately, and do not pass --allow-peak-hours unless a human " +
		"operator explicitly asked for that specific run."

	t.Run("known ReopensAt keeps the exact scheduling paragraph", func(t *testing.T) {
		reopens := time.Date(2026, 7, 8, 12, 0, 0, 0, time.Local)
		err := &PeakHoursError{ProviderID: "zai", Start: "08:00", End: "12:00", ReopensAt: reopens}
		guidance := PeakHoursGuidance(err)
		want := "RESUME AT: 2026-07-08 12:00 (local time, RFC3339: " + reopens.Format(time.RFC3339) + ")\n\n" +
			"This is not a crash — rush is intentionally refusing/halting because " +
			"of the provider's peak-hours window. rush is exiting now; it will " +
			"not retry on its own.\n\n" + knownParagraph
		if guidance != want {
			t.Fatalf("known ReopensAt output must stay byte-identical to the pre-gate text:\n got %q\nwant %q", guidance, want)
		}
	})

	t.Run("zero ReopensAt carries no scheduling advice", func(t *testing.T) {
		err := &PeakHoursError{ProviderID: "zai", Start: "08:00", End: "12:00", ReopensAt: time.Time{}}
		guidance := PeakHoursGuidance(err)
		if strings.Contains(guidance, knownParagraph) {
			t.Fatalf("unknown ReopensAt must not append the timed-resume scheduling paragraph, got %q", guidance)
		}
		for _, phrase := range []string{"schedule a resume", "CronCreate"} {
			if strings.Contains(guidance, phrase) {
				t.Errorf("unknown ReopensAt guidance %q must not contain %q", guidance, phrase)
			}
		}
		if !strings.Contains(guidance, "No reopen time is known") {
			t.Errorf("unknown ReopensAt guidance %q must state that no reopen time is known", guidance)
		}
		if !strings.Contains(guidance, "wait for explicit operator direction") {
			t.Errorf("unknown ReopensAt guidance %q must instruct waiting for operator direction", guidance)
		}
		if !strings.Contains(guidance, "do not schedule a timed resume") {
			t.Errorf("unknown ReopensAt guidance %q must keep the explicit do-not-schedule resume line", guidance)
		}
	})

	t.Run("non-PeakHoursError is treated as unknown time", func(t *testing.T) {
		guidance := PeakHoursGuidance(errors.New("wrapped peak-hours refusal without structure"))
		if strings.Contains(guidance, knownParagraph) {
			t.Fatalf("unstructured error must not append the timed-resume scheduling paragraph, got %q", guidance)
		}
		if !strings.Contains(guidance, "wait for explicit operator direction") {
			t.Errorf("unstructured error guidance %q must defer to operator direction", guidance)
		}
	})
}

func TestPeakHoursGuidance_CustomMessage(t *testing.T) {
	reopensAt := time.Date(2026, 7, 8, 12, 0, 0, 0, time.Local)

	t.Run("custom message is appended after a blank-line separator", func(t *testing.T) {
		err := &PeakHoursError{ProviderID: "zai", Start: "08:00", End: "12:00", ReopensAt: reopensAt, Message: "Ping #ops-oncall before overriding this window."}
		guidance := PeakHoursGuidance(err)

		if !strings.HasSuffix(guidance, "\n\nPing #ops-oncall before overriding this window.") {
			t.Fatalf("guidance must end with a blank-line separator followed by the exact custom message verbatim, got %q", guidance)
		}
	})

	t.Run("empty message leaves guidance unchanged from the no-message case", func(t *testing.T) {
		withoutMessage := &PeakHoursError{ProviderID: "zai", Start: "08:00", End: "12:00", ReopensAt: reopensAt}
		withEmptyMessage := &PeakHoursError{ProviderID: "zai", Start: "08:00", End: "12:00", ReopensAt: reopensAt, Message: ""}

		if PeakHoursGuidance(withoutMessage) != PeakHoursGuidance(withEmptyMessage) {
			t.Fatal("an empty Message must be a no-op, not append a stray blank-line separator")
		}
	})

	t.Run("peakHoursStoppedFinishText carries the custom message through details", func(t *testing.T) {
		err := &PeakHoursError{ProviderID: "zai", Start: "08:00", End: "12:00", ReopensAt: reopensAt, Message: "See runbook RB-42."}
		_, details := PeakHoursStoppedFinishText(err)

		if !strings.Contains(details, "See runbook RB-42.") {
			t.Fatalf("details %q must include the custom message (peakHoursStoppedFinishText delegates to PeakHoursGuidance)", details)
		}
	})
}

func TestPeakHoursStoppedFinishText_IncludesOperatorMessage(t *testing.T) {
	pe := &PeakHoursError{ProviderID: "zai", Start: "20:00", End: "23:59", ReopensAt: time.Now().Add(time.Hour), Message: "OPERATOR-NOTE: resume after midnight"}
	_, details := PeakHoursStoppedFinishText(pe)
	if !strings.Contains(details, pe.Message) {
		t.Fatalf("mid-turn stop details %q must carry the operator message", details)
	}
}
