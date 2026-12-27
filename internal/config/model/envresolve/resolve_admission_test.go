package envresolve_test

// Regression for the field-origin-aware consent expansion gate (plan A.2-5):
// the admission check runs immediately before each scoped expansion, is
// keyed by provider/field (FieldScope), never gates unscoped resolutions
// (global/unattributed values stay exempt), and survives a RUSH_ env
// rebasing — RebaseShellResolverEnv carries the option on the concrete
// resolver, and per-field views are rebuilt from the rebased base. Real
// shell sentinel: the command substitution appends to a file, so "no
// expansion ran" is observable on disk.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/PHPCraftdream/rush/internal/config/model/envresolve"
	"github.com/PHPCraftdream/rush/internal/kit/sys/env"
	"github.com/stretchr/testify/require"
)

func TestAdmissionCheckGatesScopedExpansionAndSurvivesRebase(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "sentinel")
	sentinel := "$(printf x >> '" + filepath.ToSlash(marker) + "'; printf key)"
	base := env.NewFromMap(map[string]string{})
	overlay := env.NewOverlay(base, map[string]string{"RUSH_TEST_OVERLAY": "1"})
	deny := func(context.Context, envresolve.FieldScope) error { return errors.New("project consent revoked") }

	guarded := envresolve.NewShellVariableResolver(base, envresolve.WithAdmissionCheck(deny))
	scoped := envresolve.WithFieldScope(guarded, "myllm", "api_key")
	_, err := scoped.ResolveValue(sentinel)
	require.ErrorIs(t, err, envresolve.ErrAdmissionDenied)
	_, err = envresolve.ResolveValueContext(context.Background(), scoped, sentinel)
	require.ErrorIs(t, err, envresolve.ErrAdmissionDenied)
	require.NoFileExists(t, marker, "the denied substitution must not execute")

	// Unscoped resolutions are never gated: the same guarded resolver
	// expands plain values (global exemption).
	out, err := guarded.ResolveValue("plain-value")
	require.NoError(t, err)
	require.Equal(t, "plain-value", out)

	// The option survives the RUSH_ rebase on the concrete resolver, and a
	// per-field view rebuilt from the rebased base is still gated.
	rebased := envresolve.RebaseShellResolverEnv(guarded, overlay)
	require.NotNil(t, rebased)
	_, err = envresolve.WithFieldScope(rebased, "myllm", "api_key").ResolveValue(sentinel)
	require.ErrorIs(t, err, envresolve.ErrAdmissionDenied)
	require.NoFileExists(t, marker)

	// The check itself is inspectable on the concrete type and absent on a
	// foreign resolver: the rebase fallback cannot establish preservation
	// for the latter and must fail closed at its call site.
	check, ok := envresolve.ShellResolverAdmission(rebased)
	require.True(t, ok)
	require.NotNil(t, check)
	_, ok = envresolve.ShellResolverAdmission(envresolve.IdentityResolver())
	require.False(t, ok)
	// Non-shell resolvers pass through WithFieldScope unchanged.
	require.Equal(t, envresolve.IdentityResolver(), envresolve.WithFieldScope(envresolve.IdentityResolver(), "p", "f"))

	// Positive control: with the gate open the same scoped expansion runs
	// exactly once through the real shell expander.
	allowed := envresolve.NewShellVariableResolver(base, envresolve.WithAdmissionCheck(func(context.Context, envresolve.FieldScope) error { return nil }))
	out, err = envresolve.WithFieldScope(envresolve.RebaseShellResolverEnv(allowed, overlay), "myllm", "api_key").ResolveValue(sentinel)
	require.NoError(t, err)
	require.Equal(t, "key", out)
	data, err := os.ReadFile(marker)
	require.NoError(t, err)
	require.Equal(t, "x", string(data))
}
