package queuecmd

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBatchHelp_DescribesInputAndControlBoundaries(t *testing.T) {
	_ = NewBatchCmd()
	run := oneLine(batchRunCmd.Long)
	require.Contains(t, run, "JSON or Ktav")
	require.Contains(t, run, "in this process")
	require.Contains(t, run, "no answering surface")
	require.Contains(t, run, "served intake")
	require.Contains(t, run, "There is no detached execution")
	require.Contains(t, oneLine(batchRunCmd.Flags().Lookup("spec").Usage), "JSON or Ktav")
	require.Contains(t, oneLine(batchAddCmd.Flags().Lookup("spec").Usage), "JSON or Ktav")
	require.Contains(t, oneLine(batchRunCmd.Flags().Lookup("detach").Usage), "Unsupported")

	add := oneLine(batchAddCmd.Long)
	require.Contains(t, add, "owner-process-only")
	require.Contains(t, add, "separate rush CLI process cannot access the owner's runtime")
	// CLI-LOGIC: add documents the P1 Add-fragment schema and sibling
	// reference semantics, matching the run/validate help family.
	require.Contains(t, add, "id (unique among the target's siblings)")
	require.Contains(t, add, "nonempty needs array of sibling ids")
	require.Contains(t, add, "if predicate string")
	require.Contains(t, add, "siblings that already exist on the target")
	require.Contains(t, add, "appended in the same fragment")
	require.Contains(t, add, "a name may never be reused")
	require.Contains(t, add, "typed diagnostics")

	stop := oneLine(batchStopCmd.Long)
	require.Contains(t, stop, "By default the result is queued")
	require.Contains(t, stop, "--wait (up to 30s)")
	require.Contains(t, stop, "confirms the request was accepted, not that the node or process has terminated")
	require.Contains(t, stop, "rush batch show")

	// CLI-LOGIC: run documents the P1 members; validate documents the
	// offline/no-authority boundary.
	require.Contains(t, run, "needs")
	require.Contains(t, run, "if predicate")
	require.Contains(t, run, `"if":false`)
	require.Contains(t, oneLine(batchCmd.Long), "validate")
	require.Contains(t, oneLine(batchCmd.Example), "rush batch validate -f spec.json")
	require.Contains(t, oneLine(batchValidateCmd.Long), "never attests")
	require.Contains(t, oneLine(batchValidateCmd.Long), "structure valid; runtime admission not checked")
	require.Contains(t, oneLine(batchValidateCmd.Long), "NO authority or admission checks")
	require.Contains(t, oneLine(batchValidateCmd.Short), "offline")
	require.Contains(t, oneLine(batchValidateCmd.Example), "validate -f spec.json")
	require.NotNil(t, batchValidateCmd.Flags().Lookup("spec"))
	require.NotNil(t, batchValidateCmd.Flags().Lookup("json"))
}

// Fails if answer help omits the new first-answer conflict contract.
func TestBatchAnswerHelpExplainsExpiredAndStoppedConflict(t *testing.T) {
	answer := NewBatchAnswerCmd()
	help := strings.Join(strings.Fields(answer.Long), " ")
	require.Contains(t, help, "An expired or stopped question cannot accept a first answer (exit 7, conflict)")
	require.Contains(t, help, "an unavailable store remains exit 8")
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }
