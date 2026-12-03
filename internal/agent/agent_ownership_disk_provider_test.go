package agent

// #859 Layer 1 tests (design doc §7.3, T9 "refuse outright" shape): a
// call carrying a caller-supplied DiskProvider must NEVER reach the
// durable run queue. Unlike a folder scope (T12), a DiskProvider is
// arbitrary in-process Go code with no serializable form at all — a row
// rebuilt from it would silently restart the turn on the REAL disk
// instead of the host's.
//
// Task #114: the TestRestartOrphaned_* cases (the moved Component.
// RestartOrphanedWithRetry producer) moved to
// internal/agent/runtime/exec/sessionowner/restart_refusal_test.go; the
// TestStartDetachedRun_* cases below stay here because they target
// coordinator.startDetachedRun, a root-layer component that did not move.

import (
	"testing"

	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/stretchr/testify/require"
)

// TestStartDetachedRun_RefusesDiskProviderCall is the mandatory
// revert-checked test for startDetachedRun's refusal (InterruptAndSend's
// idle-session path). Mirrors p0_2_cross_process_test.go's minimal
// *coordinator construction.
func TestStartDetachedRun_RefusesDiskProviderCall(t *testing.T) {
	env := testEnv(t)

	sess, err := env.sessions.Create(t.Context(), "disk-provider-detached-refusal")
	require.NoError(t, err)

	coord := &coordinator{
		cfg:      &config.ConfigStore{},
		sessions: env.sessions,
		messages: env.messages,
	}

	fake := newFakeDiskProvider(nil)
	call := SessionAgentCall{
		SessionID:   sess.ID,
		Prompt:      "detached run carrying a caller-supplied disk provider",
		CallOptions: &CallOptions{DiskProvider: fake},
	}

	startErr := coord.startDetachedRun(t.Context(), call)
	require.Error(t, startErr,
		"a disk-provider-carrying detached call must be refused, not silently enqueued")
	require.ErrorIs(t, startErr, ErrDiskProviderNotDurable)

	pending, err := env.sessions.ListPendingRunQueueEntries(t.Context())
	require.NoError(t, err)
	require.Empty(t, pending,
		"the refused call must NEVER reach the durable run queue")
}

func TestStartDetachedRun_RefusesCredentialedCall(t *testing.T) {
	env := testEnv(t)
	sess, err := env.sessions.Create(t.Context(), "credential-detached-refusal")
	require.NoError(t, err)
	coord := &coordinator{cfg: &config.ConfigStore{}, sessions: env.sessions, messages: env.messages}
	call := SessionAgentCall{
		SessionID: sess.ID,
		Prompt:    "detached tenant work",
		Credentials: &CredentialSet{
			Credentials: []Credential{{Provider: "tenant", Type: ProviderTypeOpenAI, APIKey: "secret"}},
			Models:      map[Role]ModelChoice{RoleSmart: {Provider: "tenant", Model: "tenant-model"}},
		},
	}

	startErr := coord.startDetachedRun(t.Context(), call)
	require.ErrorIs(t, startErr, ErrCredentialSetNotDurable)
	pending, err := env.sessions.ListPendingRunQueueEntries(t.Context())
	require.NoError(t, err)
	require.Empty(t, pending, "tenant credentials must never be serialized into the durable queue")
}

// TestStartDetachedRun_StillEnqueuesPlainCalls is the control for
// startDetachedRun: a call with no DiskProvider still durably enqueues.
func TestStartDetachedRun_StillEnqueuesPlainCalls(t *testing.T) {
	env := testEnv(t)

	sess, err := env.sessions.Create(t.Context(), "disk-provider-detached-control")
	require.NoError(t, err)

	coord := &coordinator{
		cfg:      &config.ConfigStore{},
		sessions: env.sessions,
		messages: env.messages,
	}

	call := SessionAgentCall{
		SessionID: sess.ID,
		Prompt:    "plain detached run, no disk provider",
	}

	require.NoError(t, coord.startDetachedRun(t.Context(), call))

	pending, err := env.sessions.ListPendingRunQueueEntries(t.Context())
	require.NoError(t, err)
	require.Len(t, pending, 1, "a plain call must still be durably enqueued")
}
