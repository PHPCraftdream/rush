package sessscan

// Tests for the additive delegation-activity annotation on `sessions list`
// rows. The existing STATUS meanings are preserved; the suffix is one word
// plus the named worker's activity age when known.

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"text/tabwriter"
	"time"

	cliout "github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit/out"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdtest"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/sessions/sesskit"
	coresession "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/message"
	"github.com/stretchr/testify/require"
)

func TestDelegationStatusAnnotation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		act  sesskit.DelegationActivity
		want string
	}{
		{
			name: "active with age",
			act: sesskit.DelegationActivity{
				State:  sesskit.DelegationActive,
				Worker: &sesskit.DelegationActivityWorker{ActivityAgeS: agePtr(6)},
			},
			want: " · active 6s",
		},
		{
			name: "reading with age",
			act: sesskit.DelegationActivity{
				State:  sesskit.DelegationReading,
				Worker: &sesskit.DelegationActivityWorker{ActivityAgeS: agePtr(20)},
			},
			want: " · reading 20s",
		},
		{
			name: "stalled with age",
			act: sesskit.DelegationActivity{
				State:  sesskit.DelegationStalled,
				Worker: &sesskit.DelegationActivityWorker{ActivityAgeS: agePtr(1200)},
			},
			want: " · stalled? 20m",
		},
		{
			name: "unknown without age",
			act:  sesskit.DelegationActivity{State: sesskit.DelegationUnknown},
			want: " · unknown",
		},
		{
			name: "no activity object",
			want: "",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, delegationStatusAnnotation(tc.act))
		})
	}
}

func TestDelegationStatusAnnotation_PreservesExistingStatus(t *testing.T) {
	t.Parallel()
	const existing = "delegating (batch live) (awaiting answer)"
	got := existing + delegationStatusAnnotation(sesskit.DelegationActivity{
		State:  sesskit.DelegationSlow,
		Worker: &sesskit.DelegationActivityWorker{ActivityAgeS: agePtr(30)},
	})
	require.Contains(t, got, existing, "the existing STATUS word and annotations must stay readable")
	require.Contains(t, got, " · slow 30s")
}

func agePtr(v int64) *int64 { return &v }

// Pin the named formatting so the annotation matches the reducer's wording.
func TestDelegationStatusAnnotation_AgeFormat(t *testing.T) {
	t.Parallel()
	require.Equal(t, "20m", sesskit.FormatDelegationSpan(20*time.Minute))
	require.Equal(t, "4m10s", sesskit.FormatDelegationSpan(250*time.Second))
}

// TestSessionsList_DelegationActivityAnnotation wires the reducer to the real
// list command and its read-only observer: a delegating row with a recently
// active worker gains the additive suffix.
func TestSessionsList_DelegationActivityAnnotation(t *testing.T) {
	a, _, _ := isolatedListEnvWithConfiguredDataDir(t)
	ctx := t.Context()
	parent, err := a.Sessions.Create(ctx, "list activity parent")
	require.NoError(t, err)
	child, err := a.Sessions.CreateTaskSession(ctx, "list-activity-child", parent.ID, "worker")
	require.NoError(t, err)
	cmdtest.AddFinishedAssistant(t, a.Messages, child.ID, message.FinishReasonEndTurn)
	cmdtest.ClaimDelegation(t, a, parent.ID, "list-activity-delegate", child.ID)
	a.Shutdown()

	stdout := cmdtest.CaptureStdout(t, func() {
		require.NoError(t, sessionsListCmd.RunE(sessionsListCmd, nil))
	})
	var parentRow string
	for _, line := range strings.Split(stdout, "\n") {
		if strings.Contains(line, parent.ID) {
			parentRow = line
			break
		}
	}
	require.NotEmpty(t, parentRow, "the delegating parent must be listed")
	require.Contains(t, parentRow, "delegating", "the existing STATUS meaning stays")
	require.Contains(t, parentRow, " · active",
		"the additive activity word must appear on the delegating row")

	// The JSON status string keeps its existing meaning and shape.
	require.NoError(t, sessionsListCmd.Flags().Set("json", "true"))
	defer func() { _ = sessionsListCmd.Flags().Set("json", "false") }()
	jsonOut := cmdtest.CaptureStdout(t, func() {
		require.NoError(t, sessionsListCmd.RunE(sessionsListCmd, nil))
	})
	for _, line := range strings.Split(jsonOut, "\n") {
		if strings.Contains(line, `"id":"`+parent.ID+`"`) {
			require.Contains(t, line, `"status":"delegating`)
			require.NotContains(t, line, " · ", "list --json status keeps its existing string")
			return
		}
	}
	t.Fatal("parent JSON row not found")
}

// TestFormatSessionRow_ActivityStates pins the complete table row for active,
// reading and stalled rows, including the additive suffix. The header is
// rendered too because tabwriter alignment is part of the row.
func TestFormatSessionRow_ActivityStates(t *testing.T) {
	t.Parallel()
	s := coresession.Session{
		ID: "demo", Title: "Move module", MessageCount: 27,
		UpdatedAt:        time.Date(2026, 12, 12, 16, 54, 0, 0, time.Local).Unix(),
		PromptTokens:     3000,
		CompletionTokens: 1100,
	}
	hash := cliout.Short(coresession.HashID(s.ID))
	tests := []struct {
		name  string
		state sesskit.DelegationActivityState
		age   int64
		want  string
	}{
		{"active", sesskit.DelegationActive, 6, "delegating · active 6s"},
		{"reading", sesskit.DelegationReading, 20, "delegating · reading 20s"},
		{"stalled", sesskit.DelegationStalled, 1200, "delegating · stalled? 20m"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			status := "delegating" + delegationStatusAnnotation(sesskit.DelegationActivity{
				State: tc.state, Worker: &sesskit.DelegationActivityWorker{ActivityAgeS: agePtr(tc.age)},
			})
			var buf bytes.Buffer
			tw := tabwriter.NewWriter(&buf, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "HASH\tID\tTITLE\tMSGS\tSTATUS\tUPDATED\tTOKENS\tCOST")
			fmt.Fprint(tw, formatSessionRow(s, status, 0.12))
			require.NoError(t, tw.Flush())
			lines := strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n")
			require.Len(t, lines, 2)
			wantRow := fmt.Sprintf("%s  demo  Move module  27    %s  2026-12-12 16:54  4100    $0.1200", hash, tc.want)
			require.Equal(t, wantRow, lines[1])
		})
	}
}
