// Isolates the package tests from the real settings of the machine.
package projectctl

import (
	"testing"

	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdtest"
)

func TestMain(m *testing.M) {
	cmdtest.Main(m)
}
