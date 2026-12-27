package finalize

import (
	"context"
	"errors"
	"fmt"

	sessionfacade "github.com/PHPCraftdream/rush/internal/session"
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
// capability owner: the kind, the instance id the lease ledger attributes,
// and the owning session carried on the owner key itself (copied under the
// caps lock; "" = unattributable).
type BatchRootHoldOwnerKey struct {
	Kind     BatchRootHoldOwnerKind
	Instance string
	Session  string
}

// BatchRootHoldSource is the child-owned port the batch-root holds provider
// uses to reach the agent-root disk cluster (diskCapabilityManager behind
// DiskProviderRegistry), adapted in internal/agent.
type BatchRootHoldSource interface {
	// OwnerKeys snapshots the manager's owner keys of the given kinds under
	// one lock acquisition, releasing the lock before attribution runs.
	OwnerKeys(kinds ...BatchRootHoldOwnerKind) []BatchRootHoldOwnerKey
}

// NewFinalizationBatchRootHoldsProviderFromSource counts the batch-root
// physical holds owned by one session from the live capability owner set and
// the lease ledger. It returns a session.FinalizationHoldsProvider.
// (Moved verbatim from internal/agent/finalization_wiring.go
// NewFinalizationBatchRootHoldsProvider, task 225 finalwiring lane, with the
// disk-cluster reads routed through the BatchRootHoldSource port and the nil
// registries check folded into the nil-source check at the port adapter.)
//
// Attribution: the OwnerKeys snapshot carries each owner's session, copied
// under the caps lock, so one observation answers for both kinds and a root
// that settles meanwhile cannot make the count fail. A root's session is the
// one its lease acquired it with; an execution's prefers its launch root's,
// else the leaf payload's validated owning session, so it is attributable even
// before lease registration or on an owner-only CLI root. It stays until
// physical disposal (a dispose timeout or panic truthfully keeps the hold,
// never a silent zero). An owner with no session fails closed.
// Call/construction/continuation kinds are capability scopes, not hold sources.
//
// Window safety: the S1 fence refuses new batch roots after the owner
// binds. A CLI root itself never contributes a root-cap hold, so nothing
// is claimed before its first leaf start; from that start until physical
// dispose the execution owner carries the owning session and covers the
// window. Cross-process roots stay covered by the durable batch_nodes
// projection read by the descendants facts reader.
//
// Locking: one caps snapshot; no lock is held across the count.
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
		count := 0
		for _, key := range keys {
			if key.Kind != BatchRootHoldOwnerRoot && key.Kind != BatchRootHoldOwnerExecution {
				continue
			}
			if key.Session == "" {
				return 0, fmt.Errorf("%w: %s %s has no owning session recorded",
					FinalizationHoldsUnattributableError(), key.Kind, key.Instance)
			}
			if key.Session == ownerSessionID {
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
