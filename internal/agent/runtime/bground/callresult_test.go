package bground

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// Tests for the newly exported call-result APIs moved from
// internal/agent/coordinator_await_tasks.go into this child package. They
// pin generation scoping, sealing, nil-safety and the context
// arm/read/detach cycle; the root package keeps alias/delegates and its own
// white-box tests for the coordinator-facing wiring.

func TestCallResultRecorderCaptureScopesToGeneration(t *testing.T) {
	r := NewCallResultRecorder()
	cb := r.Capture()
	cb("a")
	require.True(t, r.Owns("a"))
	require.Equal(t, map[string]struct{}{"a": {}}, r.IDs())
	require.Equal(t, "a", r.Resolve())

	// BeginCall clears prior identity and advances the generation: a stale
	// callback from the earlier generation must not re-arm the old ID.
	r.BeginCall()
	require.False(t, r.Owns("a"))
	require.Empty(t, r.IDs())
	require.Empty(t, r.Resolve())
	cb("stale")
	require.False(t, r.Owns("stale"))

	r.Capture()("b")
	require.True(t, r.Owns("b"))
}

func TestCallResultRecorderSealRejectsLateCallbacks(t *testing.T) {
	r := NewCallResultRecorder()
	cb := r.Capture()
	r.Seal()
	cb("late")
	require.False(t, r.Owns("late"))
	require.Empty(t, r.Resolve())
}

func TestCallResultRecorderNilSafety(t *testing.T) {
	var r *CallResultRecorder
	require.NotPanics(t, func() {
		r.BeginCall()
		r.Seal()
		require.NotNil(t, r.Capture())
		r.Capture()("x")
		require.False(t, r.Owns("x"))
		require.Nil(t, r.IDs())
		r.RecordConfirmed("x")
	})
}

// Resolve deliberately keeps the production body unchanged (r.mu deref), so
// a nil receiver panics; the nil-safety contract covers every other method.
func TestCallResultRecorderNilResolvePanics(t *testing.T) {
	var r *CallResultRecorder
	require.Panics(t, func() { r.Resolve() })
}

func TestCallResultRecorderRecordConfirmed(t *testing.T) {
	r := NewCallResultRecorder()
	r.RecordConfirmed("confirmed")
	require.True(t, r.Owns("confirmed"))
	require.Equal(t, "confirmed", r.Resolve())
	r.RecordConfirmed("")
	require.True(t, r.Owns("confirmed"))
}

func TestCallResultRecorderContextArmReadDetach(t *testing.T) {
	r := NewCallResultRecorder()
	ctx := WithCallResultRecorder(context.Background(), r)
	require.Same(t, r, RecorderFrom(ctx))
	require.Nil(t, RecorderFrom(context.Background()))
	detached := WithoutRecorder(ctx)
	require.Nil(t, RecorderFrom(detached))
}
