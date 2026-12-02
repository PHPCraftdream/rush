package sessionowner

// #859 Layer 1 tests (design doc §7.3, T9 "refuse outright" shape): a
// call carrying a caller-supplied DiskProvider must NEVER reach the
// durable run queue. Unlike a folder scope (T12), a DiskProvider is
// arbitrary in-process Go code with no serializable form at all — a row
// rebuilt from it would silently restart the turn on the REAL disk
// instead of the host's.
//
// Moved from the agent root's agent_ownership_disk_provider_test.go
// (task #114): the TestRestartOrphaned_* cases target the moved
// Component.RestartOrphanedWithRetry and run against a direct Component +
// fake Host with a real DB-backed session service; the
// TestStartDetachedRun_* cases (coordinator.startDetachedRun) stayed in
// the agent root — the coordinator is a root-layer component that did not
// move.

import (
	"context"
	"errors"
	"io"
	iofs "io/fs"
	"path/filepath"
	"testing"

	"github.com/PHPCraftdream/rush/internal/agent/runtime/batch/batchinst/diskport"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/contract/agentcall"
	rushfs "github.com/PHPCraftdream/rush/internal/agent/tools/fs"
	"github.com/stretchr/testify/require"
)

// fakeRefusalDiskProvider satisfies rushfs.DiskProvider without touching the
// OS: the refusal paths below must fire long before any provider method
// is invoked, so every method fails closed.
type fakeRefusalDiskProvider struct{}

func (fakeRefusalDiskProvider) Stat(context.Context, string) (iofs.FileInfo, error) {
	return nil, iofs.ErrNotExist
}

func (fakeRefusalDiskProvider) EvalSymlinks(_ context.Context, name string) (string, error) {
	return filepath.Clean(name), nil
}

func (fakeRefusalDiskProvider) Open(context.Context, string) (io.ReadCloser, error) {
	return nil, errors.New("refusal fake: no reads")
}

func (fakeRefusalDiskProvider) ReadFile(context.Context, string) ([]byte, error) {
	return nil, errors.New("refusal fake: no reads")
}

func (fakeRefusalDiskProvider) MkdirAll(context.Context, string, iofs.FileMode) error {
	return errors.New("refusal fake: no writes")
}

func (fakeRefusalDiskProvider) WriteFile(context.Context, string, []byte, iofs.FileMode) error {
	return errors.New("refusal fake: no writes")
}

func (fakeRefusalDiskProvider) Remove(context.Context, string) error {
	return errors.New("refusal fake: no writes")
}

func (fakeRefusalDiskProvider) List(context.Context, rushfs.ListRequest) (rushfs.ListResult, error) {
	return rushfs.ListResult{}, errors.New("refusal fake: no listing")
}

func (fakeRefusalDiskProvider) Find(context.Context, rushfs.FindRequest) (rushfs.FindResult, error) {
	return rushfs.FindResult{}, errors.New("refusal fake: no find")
}

func (fakeRefusalDiskProvider) Search(context.Context, rushfs.SearchRequest) (rushfs.DiskSearchResult, error) {
	return rushfs.DiskSearchResult{}, errors.New("refusal fake: no search")
}

// TestRestartOrphaned_RefusesToEnqueueDiskProviderCall is the mandatory
// revert-checked test for RestartOrphanedWithRetry's refusal (the
// finalizer path reached via AbandonOwnershipWithHandoff when a session
// owner exits with queued work still in its mailbox).
//
// REVERT CHECK PROCEDURE:
//  1. In sessionowner/restart_orphaned.go's RestartOrphanedWithRetry,
//     comment out (or delete) the `if diskport.CallCarriesDiskProvider(call) { ... return }`
//     block added right after the FromDurableQueue early-return.
//  2. Run: go test ./internal/agent/runtime/exec/sessionowner -run TestRestartOrphaned_RefusesToEnqueueDiskProviderCall -v
//  3. The test FAILS: the call is durably enqueued (ListPendingRunQueueEntries
//     is non-empty) and the returned error no longer wraps
//     ErrDiskProviderNotDurable.
//  4. Restore the block and the test passes again.
func TestRestartOrphaned_RefusesToEnqueueDiskProviderCall(t *testing.T) {
	comp, _, sessions, sessionID := newAbandonHandoffComponent(t)

	fake := fakeRefusalDiskProvider{}
	call := agentcall.SessionAgentCall{
		SessionID:   sessionID,
		Prompt:      "orphaned work carrying a caller-supplied disk provider",
		CallOptions: &agentcall.CallOptions{DiskProvider: fake},
	}

	retryErr := comp.RestartOrphanedWithRetry([]agentcall.SessionAgentCall{call})
	require.Error(t, retryErr,
		"a disk-provider-carrying orphaned call must be refused, not silently enqueued")
	require.ErrorIs(t, retryErr, diskport.ErrDiskProviderNotDurable)

	pending, err := sessions.ListPendingRunQueueEntries(t.Context())
	require.NoError(t, err)
	require.Empty(t, pending,
		"the refused call must NEVER reach the durable run queue — a rebuilt row would silently restart on the real disk")
}

func TestRestartOrphaned_RefusesToEnqueueCredentialedCall(t *testing.T) {
	comp, _, sessions, sessionID := newAbandonHandoffComponent(t)
	call := agentcall.SessionAgentCall{
		SessionID: sessionID,
		Prompt:    "orphaned tenant work",
		Credentials: &agentcall.CredentialSet{
			Credentials: []agentcall.Credential{{Provider: "tenant", Type: agentcall.ProviderTypeOpenAI, APIKey: "secret"}},
			Models:      map[agentcall.Role]agentcall.ModelChoice{agentcall.RoleSmart: {Provider: "tenant", Model: "tenant-model"}},
		},
	}

	retryErr := comp.RestartOrphanedWithRetry([]agentcall.SessionAgentCall{call})
	require.ErrorIs(t, retryErr, diskport.ErrCredentialSetNotDurable)
	pending, err := sessions.ListPendingRunQueueEntries(t.Context())
	require.NoError(t, err)
	require.Empty(t, pending, "tenant credentials must never be replaced by an operator replay")
}

// TestRestartOrphaned_StillEnqueuesPlainCalls is the control: a call with
// no DiskProvider at all is unaffected by the new check and still
// durably enqueues normally.
func TestRestartOrphaned_StillEnqueuesPlainCalls(t *testing.T) {
	comp, _, sessions, sessionID := newAbandonHandoffComponent(t)

	call := agentcall.SessionAgentCall{
		SessionID: sessionID,
		Prompt:    "plain orphaned work, no disk provider",
	}

	require.NoError(t, comp.RestartOrphanedWithRetry([]agentcall.SessionAgentCall{call}))

	pending, err := sessions.ListPendingRunQueueEntries(t.Context())
	require.NoError(t, err)
	require.Len(t, pending, 1, "a plain call must still be durably enqueued")
}
