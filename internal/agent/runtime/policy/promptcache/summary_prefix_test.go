package promptcache

import (
	"testing"

	"charm.land/fantasy"
	"github.com/stretchr/testify/require"
)

// Breaks if Continues drops the `items[0] == p.first` condition.
func TestSessionPrefixRejectsTrimmedHistory(t *testing.T) {
	t.Parallel()
	first, answer, last := fantasy.NewUserMessage("first"), fantasy.NewUserMessage("answer"), fantasy.NewUserMessage("last")
	sent := []fantasy.Message{fantasy.NewSystemMessage("system"), first, answer, last}
	prefix := CapturePrefix("p", "m", sent, nil, nil, nil)

	require.True(t, prefix.Continues([]fantasy.Message{first, answer, last, fantasy.NewUserMessage("new")}))
	require.False(t, prefix.Continues([]fantasy.Message{fantasy.NewUserMessage("summary"), answer, last}))
	require.False(t, prefix.Continues([]fantasy.Message{answer, last}))
}
