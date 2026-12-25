package modelatoms

import (
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const effortHangHelperEnv = "RUSH_EFFORT_HANG_HELPER"

func TestHelperEffortHelpHang(t *testing.T) {
	if os.Getenv(effortHangHelperEnv) == "1" {
		time.Sleep(10 * time.Minute)
	}
}

// A hung `--help` must not hold the effort cache mutex forever.
func TestEffortLevels_HungHelpFallsBack(t *testing.T) {
	exe, err := os.Executable()
	require.NoError(t, err)
	t.Setenv(effortHangHelperEnv, "1")
	old := effortHelpTimeout
	effortHelpTimeout = 200 * time.Millisecond
	t.Cleanup(func() {
		effortHelpTimeout = old
		resetEffortCache()
	})
	src := &cliEffortSource{Binary: exe, HelpArg: "-test.run=^TestHelperEffortHelpHang$", Regex: `^$`}

	done := make(chan []string, 1)
	go func() { done <- src.Levels() }()
	select {
	case levels := <-done:
		require.Equal(t, defaultEffortLevels, levels)
	case <-time.After(2 * time.Minute):
		t.Fatal("Levels is still waiting for the hung binary")
	}
}

// setRegistryEffortLevelsForTesting creates a mock effort source that returns fixed levels
// without shelling out. Returns a restore function.
func setRegistryEffortLevelsForTesting(levels []string) func() {
	mock := &cliEffortSource{
		Binary:  "__test__",
		HelpArg: "--help",
		Regex:   `^$`,
	}
	effortCacheMu.Lock()
	effortCache["__test__"] = levels
	effortCacheMu.Unlock()
	old := *claudeEffortSource
	*claudeEffortSource = *mock
	return func() {
		*claudeEffortSource = old
		resetEffortCache()
	}
}
