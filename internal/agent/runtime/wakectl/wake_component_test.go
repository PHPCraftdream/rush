package wakectl

import (
	"context"
	"testing"
	"time"

	stopctl "github.com/PHPCraftdream/rush/internal/kit/fs/stopcontrol"
	"github.com/stretchr/testify/require"
)

// fakeWakeHost is a WakeHost double that records what the component asks of
// its port, so the tests pin the component's own decisions without a
// coordinator.
type fakeWakeHost struct {
	ownerDir         string
	hasOwner         bool
	ports            LaunchPorts
	recheck          []string
	launchPortsCalls int
}

func (h *fakeWakeHost) OwnerDataDir(string) (string, bool) { return h.ownerDir, h.hasOwner }

func (h *fakeWakeHost) AddToRecheckSet(sessionID string) { h.recheck = append(h.recheck, sessionID) }

func (h *fakeWakeHost) LaunchPorts() LaunchPorts {
	h.launchPortsCalls++
	return h.ports
}

func (h *fakeWakeHost) BuildErrorPorts() BuildErrorPorts { return h.ports.BuildErrorPorts }

func (h *fakeWakeHost) WakeWorker() *Scheduler { return nil }

// isolateGlobalStop points the global stop record at a throwaway directory and
// returns the directory a global stop must be written to.
func isolateGlobalStop(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	t.Setenv("RUSH_GLOBAL_DIR", root)
	t.Setenv("RUSH_GLOBAL_DATA", root+"/data")
	t.Setenv("RUSH_GLOBAL_CONFIG", root+"/config")
	return root + "/data"
}

// A global stop must hold the wake even when no session agent owns the
// session (the owner's data directory is then unknown, so only the explicit
// global check can see the stop): the wake is deferred to the recheck pass and
// no launch port is touched.
func TestWakeComponentGlobalStopWithoutOwnerDefersToRecheck(t *testing.T) {
	globalData := isolateGlobalStop(t)
	require.NoError(t, stopctl.Write(globalData, stopctl.Stop{
		End: time.Now().Add(time.Hour).UTC(), CreatedAt: time.Now().UTC(), Reason: "global maintenance", Scope: "global",
	}))
	host := &fakeWakeHost{}

	require.NoError(t, NewWakeComponent(host).WakeSession(context.Background(), "sess-1", true))

	require.Equal(t, []string{"sess-1"}, host.recheck, "a stopped wake must use the recheck retry")
	require.Zero(t, host.launchPortsCalls, "a stopped wake must not reach the launch ports")
}

// The fact flag is the caller's statement that a durable fact was committed:
// only then does the wake bump the driver hint. The component must hand the
// caller's value to the launch policy unchanged.
func TestWakeComponentForwardsFactToLaunchPolicy(t *testing.T) {
	isolateGlobalStop(t)
	for _, fact := range []bool{true, false} {
		var bumped []string
		host := &fakeWakeHost{ports: LaunchPorts{
			BumpHint:         func(sessionID string) { bumped = append(bumped, sessionID) },
			IsExternalDriver: func(string) bool { return true },
		}}

		require.NoError(t, NewWakeComponent(host).WakeSession(context.Background(), "sess-1", fact))

		require.Equal(t, fact, len(bumped) == 1, "fact=%v must reach the launch policy as given (bumped=%v)", fact, bumped)
		require.Empty(t, host.recheck)
	}
}
