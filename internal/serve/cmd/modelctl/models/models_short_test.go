package models

// Task #267 (lane helps): the `rush models` group Short used to say only
// "List all available models from known providers", describing the default
// listing while the group also selects and inspects the four model slots
// (use/state/unset/bump/efforts/cache). Revert-check: restoring the old
// Short turns both assertions red.
import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestModelsGroupShort_NamesSlotSelection(t *testing.T) {
	short := strings.Join(strings.Fields(NewModelsCmd().Short), " ")
	require.Contains(t, short, "select or inspect")
	require.Contains(t, short, "smart/fast/worker/reviewer")
}
