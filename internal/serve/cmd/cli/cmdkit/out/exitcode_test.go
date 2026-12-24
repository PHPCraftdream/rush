package cliout

import (
	"errors"
	"fmt"
	"testing"

	"github.com/PHPCraftdream/rush/internal/kit/sys/gitcmd"
	"github.com/stretchr/testify/require"
)

// Revert-check: dropping the *exec.ExitError branch of OwnExitCode.
func TestChildExitCodeIsNotRushExitCode(t *testing.T) {
	installInvocationTestCommands(t)
	_, childErr := gitcmd.Combined(t.Context(), t.TempDir(), "cat-file", "-t", "deadbeef")
	require.Error(t, childErr)
	_, isExit := gitcmd.ExitCode(childErr)
	require.True(t, isExit, "need a real exit status: %v", childErr)

	_, ok := TokensExitCode([]string{"run"}, fmt.Errorf("run failed: %w", childErr))
	require.False(t, ok)

	own := NewExitCodeError(7, errors.New("boom"))
	_, ok = OwnExitCode(own)
	require.False(t, ok, "api codes go through ErrorExitCode")

	code, ok := OwnExitCode(errors.Join(childErr, codedTestError(3)))
	require.True(t, ok)
	require.Equal(t, 3, code)
}

type codedTestError int

func (e codedTestError) Error() string { return "coded" }
func (e codedTestError) ExitCode() int { return int(e) }
