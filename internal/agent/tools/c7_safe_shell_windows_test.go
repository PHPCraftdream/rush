//go:build windows

package tools

import (
	"testing"

	"github.com/PHPCraftdream/rush/internal/agent/tools/toolcore"

	"github.com/stretchr/testify/require"
)

func TestWindowsMutatingUtilitiesAreNotSafe(t *testing.T) {
	for _, command := range []string{
		"ipconfig /release",
		"ipconfig /renew",
		"ipconfig /flushdns",
	} {
		require.False(t, toolcore.IsSafeReadOnlyCommand(command), command)
	}
}
