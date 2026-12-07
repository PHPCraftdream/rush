package apiruns

import (
	"strings"
	"testing"

	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdtest"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) { cmdtest.Main(m) }

func TestAPITaskLong_DocumentsNoWaitTextAndJSONModes(t *testing.T) {
	long := strings.Join(strings.Fields(NewAPITaskCmd().Long), " ")
	require.Contains(t, long, "--no-wait returns after acceptance (plain mode prints the batch root id, --json prints the accepted object)")
	usage := NewAPITaskCmd().Flags().Lookup("no-wait").Usage
	require.Equal(t, "Return after acceptance: print the root id, or the accepted object with --json", usage)
}

func TestAPIBatchRunChildLong_DocumentsNoWaitTextAndJSONModes(t *testing.T) {
	var run *cobra.Command
	for _, child := range NewAPIBatchCmd().Commands() {
		if child.Name() == "run" {
			run = child
		}
	}
	require.NotNil(t, run)
	long := strings.Join(strings.Fields(run.Long), " ")
	require.Contains(t, long, "--no-wait returns after acceptance (plain mode prints the batch root id, --json prints the accepted object)")
	require.Equal(t, "Return after acceptance: print the root id, or the accepted object with --json", run.Flags().Lookup("no-wait").Usage)
}
