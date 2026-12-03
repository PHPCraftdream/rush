package apprun

import (
	"context"
	"testing"

	"github.com/PHPCraftdream/rush/internal/config"
	coresession "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/stretchr/testify/require"
)

func modelsWith(role config.SelectedModelType, model string) *config.Config {
	return &config.Config{Models: map[config.SelectedModelType]config.SelectedModel{
		role: {Provider: "openai", Model: model},
	}}
}

// The gate bodies moved verbatim from the app root; these table tests pin them
// in the child, where the exported functions now live.
//
// Revert-check: dropping the role clause (bypass or review for every role), or
// accepting an empty model id, fails a case.
func TestShouldBypassSubAgentBan(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		role config.SelectedModelType
		cfg  *config.Config
		want bool
	}{
		{"smart with a worker", config.SelectedModelTypeSmart, modelsWith(config.SelectedModelTypeWorker, "w1"), true},
		{"smart with a worker without a model id", config.SelectedModelTypeSmart, modelsWith(config.SelectedModelTypeWorker, ""), false},
		{"smart without a worker", config.SelectedModelTypeSmart, &config.Config{}, false},
		{"fast with a worker", config.SelectedModelTypeFast, modelsWith(config.SelectedModelTypeWorker, "w1"), false},
		{"smart with a nil config", config.SelectedModelTypeSmart, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, ShouldBypassSubAgentBan(tc.role, tc.cfg))
		})
	}
}

func TestShouldRunReviewerPass(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		role config.SelectedModelType
		cfg  *config.Config
		want bool
	}{
		{"smart with a reviewer", config.SelectedModelTypeSmart, modelsWith(config.SelectedModelTypeReviewer, "r1"), true},
		{"smart with a reviewer without a model id", config.SelectedModelTypeSmart, modelsWith(config.SelectedModelTypeReviewer, ""), false},
		{"smart without a reviewer", config.SelectedModelTypeSmart, &config.Config{}, false},
		{"fast with a reviewer", config.SelectedModelTypeFast, modelsWith(config.SelectedModelTypeReviewer, "r1"), false},
		{"smart with a nil config", config.SelectedModelTypeSmart, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, ShouldRunReviewerPass(tc.role, tc.cfg))
		})
	}
}

// Revert-check: handing the config slice to the spec instead of a copy lets the
// in-place write below reach the spec.
func TestRunAllowlistSpecFromConfigCopiesTheListsInPlace(t *testing.T) {
	t.Parallel()

	src := &config.Permissions{Run: &config.RunPermissions{
		Restrict:   true,
		AllowTools: []string{"view"},
		AllowBash:  []string{"git diff"},
	}}
	spec := RunAllowlistSpecFromConfig(src)

	src.Run.AllowTools[0] = "edit"
	src.Run.AllowBash[0] = "rm"

	require.Equal(t, []string{"view"}, spec.AllowTools)
	require.Equal(t, []string{"git diff"}, spec.AllowBash)
	require.True(t, spec.Restrict)
}

type childSessions struct{ coresession.Service }

// Get returns a child session. Any other method nil-panics, so a pass proves
// the drain path read the session back without the operator-start refusal.
func (childSessions) Get(_ context.Context, id string) (coresession.Session, error) {
	return coresession.Session{ID: id, ParentSessionID: "parent"}, nil
}

// A drain turn continues the session its first turn already resolved and
// claimed: it is read back as is, without the "cannot continue a child
// session" refusal that guards only what an operator may start.
//
// Revert-check: sending the drain turn through ResolveSession (condition
// disabled) turns the read-back into the child-session refusal (and a nil
// panic on the fake).
func TestResolveRunSessionReadsADrainTurnBackAsIs(t *testing.T) {
	t.Parallel()

	p := GateParams{Env: RunEnv{Sessions: func() coresession.Service { return childSessions{} }}}

	sess, err := ResolveRunSession(p, context.Background(), true, "child-1", false)

	require.NoError(t, err)
	require.Equal(t, "child-1", sess.ID)
}
