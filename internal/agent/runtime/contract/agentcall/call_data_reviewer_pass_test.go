package agentcall

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// The review turn runs from its persisted call, so the mark must survive it.
func TestCallOptionsSpecKeepsAutomaticReviewerPass(t *testing.T) {
	restored, err := fromSessionCallOptionsSpec(toSessionCallOptionsSpec(&CallOptions{AutomaticReviewerPass: true}))

	require.NoError(t, err)
	require.True(t, restored.AutomaticReviewerPass)
}
