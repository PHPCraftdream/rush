package login

// Task #267 (lane helps, rev 3 accuracy audit): ValidArgs offers
// "github" and "github-copilot" (login.go), and RunE genuinely routes both
// through loginCopilot together with "copilot" (case "copilot", "github",
// "github-copilot") — so they are behavior-real aliases, not stale help.
// The Long now names them explicitly instead of leaving a help/behavior
// mismatch. Revert-check: removing the alias sentence from the Long turns
// the assertions red.

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLoginLong_NamesValidArgsAliases(t *testing.T) {
	require.Contains(t, loginCmd.Long, "aliases github and github-copilot")
	for _, arg := range loginCmd.ValidArgs {
		require.Contains(t, loginCmd.Long, arg)
	}
}
