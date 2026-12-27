package clipmcp

import (
	"os"
	"testing"

	"github.com/PHPCraftdream/rush/internal/kit/dev/testguard"
)

func TestMain(m *testing.M) {
	testguard.Main(m)
}

func TestGlobalStateIsIsolated(t *testing.T) {
	if os.Getenv("RUSH_TESTGUARD_ROOT") == "" {
		t.Fatal("RUSH_TESTGUARD_ROOT is empty")
	}
}
