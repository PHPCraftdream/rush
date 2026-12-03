package finalize

import (
	"context"
	"errors"
	"fmt"

	sessionfacade "github.com/PHPCraftdream/rush/internal/session"
	"github.com/PHPCraftdream/rush/internal/session/jobbatch"
)

// errFinalizationHoldsUnattributable reports a live physical hold whose
// owning session cannot be proven from the in-process registries, so the
// per-owner count is uncomputable and the provider fails closed.
// Access it through FinalizationHoldsUnattributableError: the sentinel stays
// private (no new exported mutable vars).
var errFinalizationHoldsUnattributable = errors.New(
	"finalization physical hold is not attributable to the owner session " +
		"from the in-process registries")

// FinalizationHoldsUnattributableError returns the canonical
// unattributable-hold sentinel; callers wrap it and compare with errors.Is.
func FinalizationHoldsUnattributableError() error {
	return errFinalizationHoldsUnattributable
}

// errFinalizationHoldsRegistryUnreadable reports provider wiring whose
// registries are nil, so the source cannot be observed at all.
// Access it through FinalizationHoldsRegistryUnreadableError: the sentinel
// stays private (no new exported mutable vars).
var errFinalizationHoldsRegistryUnreadable = errors.New(
	"finalization physical holds registry is unreadable")

// FinalizationHoldsRegistryUnreadableError returns the canonical
// registry-unreadable sentinel; callers wrap it and compare with errors.Is.
func FinalizationHoldsRegistryUnreadableError() error {
	return errFinalizationHoldsRegistryUnreadable
}

// BatchRootHoldOwnerKind mirrors one disk-cluster capability owner kind; the
// agent root maps its diskOwnerKind values onto these at the port adapter.
type BatchRootHoldOwnerKind string

const (
	// BatchRootHoldOwnerRoot covers accepted-but-not-started children of one
	// root (disk cluster diskOwnerRoot).
	BatchRootHoldOwnerRoot BatchRootHoldOwnerKind = "root"
	// BatchRootHoldOwnerExecution covers one accepted execution until its
	// physical dispose completes (disk cluster diskOwnerExecution).
	BatchRootHoldOwnerExecution BatchRootHoldOwnerKind = "execution"
)

// BatchRootHoldOwnerKey is the port-level view of one live disk-cluster
// capability owner: the kind plus the instance id the lease ledger attributes.
type BatchRootHoldOwnerKey struct {
	Kind     BatchRootHoldOwnerKind
	Instance string
}

// BatchRootHoldSource is the child-owned port (3 methods) the batch-root
// holds provider uses to reach the agent-root disk cluster
// (diskCapabilityManager/DiskProviderRegistry and
// batchRootLeaseStore/BatchRootLeaseStore). DEPENDENCY RECORD (task 225
// finalwiring lane): the disk cluster files
// internal/agent/disk_provider_capability.go,
// internal/agent/batch_runtime.go and internal/agent/batch_install_adapters.go
// are being reshaped by another lane and were NOT edited here; all access is
// through this port, adapted in internal/agent/finalization_wiring.go.
type BatchRootHoldSource interface {
	// OwnerKeys snapshots the manager's owner keys of the given kinds under
	// one lock acquisition, releasing the lock before attribution runs.
	OwnerKeys(kinds ...BatchRootHoldOwnerKind) []BatchRootHoldOwnerKey
	// LeaseRoots snapshots the lease ledger's root ids under one lock
	// acquisition — delegated to the lease's Roots read (batchflow port via
	// batchRootLeaseStore.roots), one independent observation beside the caps
	// owners snapshot in the caller.
	LeaseRoots() map[jobbatch.ID]struct{}
	// OwnerForRoot reads the owning session recorded by the lease acquire
	// call sites.
	OwnerForRoot(root jobbatch.ID) string
}

// NewFinalizationBatchRootHoldsProviderFromSource counts the batch-root
// physical holds owned by one session from the live capability owner set and
// the lease ledger. It returns a session.FinalizationHoldsProvider.
// (Moved verbatim from internal/agent/finalization_wiring.go
// NewFinalizationBatchRootHoldsProvider, task 225 finalwiring lane, with the
// disk-cluster reads routed through the BatchRootHoldSource port and the nil
// registries check folded into the nil-source check at the port adapter.)
//
// Attribution evidence: production root-kind owners are created only via
// batchRootLeaseStore.acquire (batch_ingress.go and batch_model_control.go
// acquire call sites, plus the CLI submit path in batch_cli_runtime.go),
// and acquire now records the OWNING SESSION in the ledger entry itself.
// That ledger attribution replaced the old CLI-only runner-adapter index
// (batchRunnerAdapter.owners): ownerForRoot is the single attribution
// reader, so model-control and ingress roots attribute the same way CLI
// roots always did.
//
// Execution over-count: an execution-kind owner carries no session
// attribution (there is no execution-to-session index), so every live
// execution is counted as a hold of the QUERIED owner too — a deliberate
// conservative over-count. It is the safe side: the seal defers until the
// physical dispose completes, then the count drops. Execution lifecycle:
// the engine releases execution owners via the Disposer path
// (internal/jobbatch/runner_control.go maybeDispose after terminate plus
// giveUp plus zero pins -> batchBindingExecution.Dispose -> the once
// release), NOT immediately at node-terminal; a dispose TIMEOUT or panic
// intentionally retains the owner (batch_exec.go), so the hold count stays
// elevated until the process restarts. That is truthful — physical
// disposal did not complete — never a silent zero. Call/construction/
// continuation kinds are capability scopes, not hold sources: construction
// pins are pinned-once app-level records that would block every
// finalization for the process lifetime, call owners are intra-invocation,
// and continuation is reserved and unused.
//
// Window safety: after the owner binds, the S1 fence refuses new
// reservations so batch roots only decrease, and cross-process roots stay
// covered by the durable batch_nodes projection read by the descendants
// facts reader.
//
// Locking: the function takes two separate snapshot acquisitions (caps
// owners, ledger entries) plus one ownerForRoot read, never nests them,
// and never holds either lock across attribution.
func NewFinalizationBatchRootHoldsProviderFromSource(source BatchRootHoldSource) sessionfacade.FinalizationHoldsProvider {
	return func(ctx context.Context, ownerSessionID string) (int, error) {
		if err := ctx.Err(); err != nil {
			return 0, fmt.Errorf("count finalization batch root holds: %w", err)
		}
		if source == nil {
			return 0, fmt.Errorf("%w: batch root hold registries are nil",
				FinalizationHoldsRegistryUnreadableError())
		}
		if ownerSessionID == "" {
			// Empty owner deterministically means zero owned holds.
			return 0, nil
		}
		keys := source.OwnerKeys(BatchRootHoldOwnerRoot, BatchRootHoldOwnerExecution)
		if len(keys) == 0 {
			// A sound empty observation for every owner: the live owner
			// set holds no root or execution keys at all.
			return 0, nil
		}
		leaseRoots := source.LeaseRoots()
		count := 0
		for _, key := range keys {
			if key.Kind == BatchRootHoldOwnerExecution {
				// CONSERVATIVE OVER-COUNT: a live execution of ANY owner
				// counts as a hold of the queried owner too; there is no
				// execution-to-session index, so this is the safe side —
				// the seal defers until physical dispose, then passes.
				count++
				continue
			}
			if key.Kind != BatchRootHoldOwnerRoot {
				continue
			}
			root := jobbatch.ID(key.Instance)
			if _, ok := leaseRoots[root]; !ok {
				return 0, fmt.Errorf("%w: root %s holds a capability owner "+
					"outside the lease ledger",
					FinalizationHoldsUnattributableError(), root)
			}
			owner := source.OwnerForRoot(root)
			if owner == "" {
				// No owning session recorded — impossible in production
				// (acquire refuses an empty owner); the check stays as a
				// fail-closed guard against a forgotten entry.
				return 0, fmt.Errorf("%w: root %s has no owning session recorded",
					FinalizationHoldsUnattributableError(), root)
			}
			if owner == ownerSessionID {
				count++
			}
		}
		return count, nil
	}
}

// NewFinalizationTrackedProcessHoldsProvider counts the tracked process
// trees as a PROCESS-level conservative over-approximation: the pid-keyed
// registries in package proctrack (Job Objects on Windows, process
// groups elsewhere) carry no owning session, and the cliprovider spawn sites have
// no session index, so ANY live tracked tree defers every owner's seal
// until physical teardown, then the count returns to baseline. It returns
// a session.FinalizationHoldsProvider.
//
// No-self-deadlock guarantee for the owner's own current CLI stream, with
// code evidence: the spawn sites are
// internal/agent/cliprovider/provider_stream.go:424 (PTY) and :626 (pipe);
// unregistration is provider_stream.go:663 proctrack.UntrackProcessTree
// (childPid) inside visibleCleanup, deferred in the stream generator at
// :697, so it runs when the stream generator returns — before the turn
// pipeline observes stream completion. TrySeal only runs when a candidate
// is recorded (internal/session/finalization_seal.go refuses
// AgentFinalizationSealNoCandidate otherwise), and the candidate is
// persisted only after the provider step fully consumed the stream
// (internal/agent/agent_turn_step.go persistFinalizationCandidate ~:827).
// During wait no stream runs; during compose the seal follows that compose
// turn's own completed stream. Therefore the owner's own current CLI
// stream is always unregistered by seal time — no permanent self-block.
func NewFinalizationTrackedProcessHoldsProvider() sessionfacade.FinalizationHoldsProvider {
	return func(ctx context.Context, ownerSessionID string) (int, error) {
		if err := ctx.Err(); err != nil {
			return 0, fmt.Errorf("count finalization tracked process holds: %w", err)
		}
		if ownerSessionID == "" {
			// Empty owner deterministically means zero owned holds.
			return 0, nil
		}
		return sessionfacade.CountFinalizationTrackedProcessHolds(), nil
	}
}
