package resume

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestEffectOperationRejectsMalformedDigests pins the digest check: a plan or
// input identity that is not a 64-hex digest never reaches the ledger.
func TestEffectOperationRejectsMalformedDigests(t *testing.T) {
	for name, mutate := range map[string]func(*Operation){
		"plan short":  func(o *Operation) { o.PlanDigest = "abc" },
		"plan nonhex": func(o *Operation) { o.PlanDigest = strings.Repeat("z", 64) },
		"input short": func(o *Operation) { o.InputDigest = "abc" },
		"input empty": func(o *Operation) { o.InputDigest = "" },
	} {
		op := effectOperation()
		mutate(&op)
		require.ErrorIs(t, validateOperation(op), ErrValidation, name)
	}
	require.NoError(t, validateOperation(effectOperation()))
}
