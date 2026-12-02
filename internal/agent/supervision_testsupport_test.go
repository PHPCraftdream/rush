package agent

import (
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/supervision"
)

func setSupervisionDefaultIntervalForTest(t *testing.T, d time.Duration) {
	t.Helper()
	if !testing.Testing() {
		panic("setSupervisionDefaultIntervalForTest called outside a test binary")
	}
	old := supervision.SwapDefaultIntervalForTest(d)
	t.Cleanup(func() { supervision.SwapDefaultIntervalForTest(old) })
}
