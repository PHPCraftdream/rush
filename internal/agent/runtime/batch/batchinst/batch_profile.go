package batchinst

import (
	"errors"
	"fmt"
	"sort"

	"github.com/PHPCraftdream/rush/internal/session/jobbatch"
)

const (
	BatchGroupIO          = "io"
	BatchGroupCLIDriver   = "cli_driver"
	BatchGroupAgentDriver = "agent_driver"
	BatchGroupDefault     = "" // The explicit default group.
)

// Batch group ranks. Lower ranks must never wait on equal or higher ranks.
// BatchGroupDefault shares rank 0 with io: default-group work is plain
// non-delegating work, so it shares rank 0; it is still a distinct capped
// group.
var batchGroupRanks = map[string]int{
	BatchGroupIO:          0,
	BatchGroupCLIDriver:   1,
	BatchGroupAgentDriver: 2,
	BatchGroupDefault:     0,
}

// BatchGroupRank returns the fixed rank of a batch group (missing group:
// 0, false, matching map lookup semantics).
func BatchGroupRank(group string) (int, bool) {
	rank, ok := batchGroupRanks[group]
	return rank, ok
}

// BatchGroupRanksSnapshot returns a fresh copy of the fixed rank table;
// mutating the copy never affects the package's table (no exported
// mutable state).
func BatchGroupRanksSnapshot() map[string]int {
	out := make(map[string]int, len(batchGroupRanks))
	for name, rank := range batchGroupRanks {
		out[name] = rank
	}
	return out
}

// Typed constructor rejections. All are sentinel errors distinguishable via
// errors.Is.
var (
	ErrBatchCapInvalid       = errors.New("batch profile cap must be > 0")
	ErrBatchGlobalTooSmall   = errors.New("batch profile global cap below sum of group caps")
	ErrBatchMissingGroup     = errors.New("batch profile missing a required group cap")
	ErrBatchUnknownGroupName = errors.New("batch profile unknown group name")
	ErrBatchRankConflict     = errors.New("batch profile duplicate rank in rank table")
)

// BatchProfileCaps are the per-group and global caps of a profile. All group
// caps must be > 0 and Global must be >= their sum.
type BatchProfileCaps struct {
	IO          int
	CLIDriver   int
	AgentDriver int
	Default     int
	Global      int
}

// BatchProfile is an immutable closed capacity profile. It validates at
// construction and exposes only lookups; there are no setters and no exported
// mutable state.
type BatchProfile struct {
	caps   map[string]int
	ranks  map[string]int
	global int
}

// ValidateBatchRanks builds the fixed rank table and rejects duplicate ranks.
// The documented exception is the shared rank 0 of io and the default group:
// default-group work is plain non-delegating work, so it shares rank 0 with
// io while remaining a distinct capped group.
func ValidateBatchRanks(ranks map[string]int) error {
	sharedRank0 := map[string]bool{BatchGroupIO: true, BatchGroupDefault: true}
	seen := make(map[int]string, len(ranks))
	for group, rank := range ranks {
		if prev, ok := seen[rank]; ok {
			allow := rank == 0 && sharedRank0[prev] && sharedRank0[group]
			if !allow {
				return fmt.Errorf("%w: %q and %q both rank %d", ErrBatchRankConflict, prev, group, rank)
			}
			continue
		}
		seen[rank] = group
	}
	return nil
}

// NewBatchProfile validates caps and returns an immutable profile.
func NewBatchProfile(caps BatchProfileCaps) (*BatchProfile, error) {
	groups := map[string]int{
		BatchGroupIO:          caps.IO,
		BatchGroupCLIDriver:   caps.CLIDriver,
		BatchGroupAgentDriver: caps.AgentDriver,
		BatchGroupDefault:     caps.Default,
	}
	return newBatchProfileFromGroups(groups, caps.Global)
}

// NewBatchProfileFromMap validates a map-form profile. It rejects unknown
// group names, missing required groups (including "") and any cap <= 0.
func NewBatchProfileFromMap(groups map[string]int, global int) (*BatchProfile, error) {
	caps := make(map[string]int, len(groups))
	for name, cap := range groups {
		switch name {
		case BatchGroupIO, BatchGroupCLIDriver, BatchGroupAgentDriver, BatchGroupDefault:
			caps[name] = cap
		default:
			return nil, fmt.Errorf("%w: %q", ErrBatchUnknownGroupName, name)
		}
	}
	for _, name := range BatchProfileGroups() {
		if _, ok := caps[name]; !ok {
			return nil, fmt.Errorf("%w: %q", ErrBatchMissingGroup, name)
		}
	}
	return newBatchProfileFromGroups(caps, global)
}

// newBatchProfileFromGroups applies the shared cap, sum and rank validation.
func newBatchProfileFromGroups(caps map[string]int, global int) (*BatchProfile, error) {
	if global <= 0 {
		return nil, fmt.Errorf("%w: global cap %d", ErrBatchCapInvalid, global)
	}
	sum := 0
	for name, cap := range caps {
		if cap <= 0 {
			return nil, fmt.Errorf("%w: group %q cap %d", ErrBatchCapInvalid, name, cap)
		}
		sum += cap
	}
	if global < sum {
		return nil, fmt.Errorf("%w: global %d < sum %d", ErrBatchGlobalTooSmall, global, sum)
	}
	ranks := make(map[string]int, len(batchGroupRanks))
	for name, rank := range batchGroupRanks {
		if _, ok := caps[name]; !ok {
			return nil, fmt.Errorf("%w: %q", ErrBatchMissingGroup, name)
		}
		ranks[name] = rank
	}
	if err := ValidateBatchRanks(ranks); err != nil {
		return nil, err
	}
	capsCopy := make(map[string]int, len(caps))
	for name, cap := range caps {
		capsCopy[name] = cap
	}
	return &BatchProfile{caps: capsCopy, ranks: ranks, global: global}, nil
}

// NewBatchProfileDefault returns the documented default profile.
//
// IO = 50 anchors the existing background-shell cap MaxBackgroundJobs = 50 in
// internal/shell/background.go. CLIDriver = 1, AgentDriver = 1 and Default = 1
// have no existing code anchor: they are chosen minimal, i.e. strictly serial
// rank>0 delegation and minimal default-group width, not derived from code.
// Global = 53 is the sum of the four caps, the minimum legal global cap.
func NewBatchProfileDefault() (*BatchProfile, error) {
	return NewBatchProfile(BatchProfileCaps{IO: 50, CLIDriver: 1, AgentDriver: 1, Default: 1, Global: 53})
}

// Limits maps the profile onto engine limits. The ByGroup map is a fresh copy;
// mutating it never affects the profile.
func (p *BatchProfile) Limits(maxDepth, maxNodes int) jobbatch.Limits {
	byGroup := make(map[string]int, len(p.caps))
	for name, cap := range p.caps {
		byGroup[name] = cap
	}
	return jobbatch.Limits{MaxConcurrent: p.global, ByGroup: byGroup, MaxDepth: maxDepth, MaxNodes: maxNodes}
}

// NewBatchProfileRaw builds a profile WITHOUT validation, preserving the
// retained root admission-test fixtures that feed malformed profiles
// (missing default cap) to the validator's fail-closed paths.
func NewBatchProfileRaw(caps map[string]int, global int) *BatchProfile {
	return &BatchProfile{caps: caps, global: global}
}

// HasCaps reports whether the profile carries a caps table (the retained
// root wiring shims use it as a "wired" predicate).
func (p *BatchProfile) HasCaps() bool { return p != nil && p.caps != nil }

// GroupCap returns the cap of a group and whether the group is in the profile.
func (p *BatchProfile) GroupCap(group string) (int, bool) {
	cap, ok := p.caps[group]
	return cap, ok
}

// GroupRank returns the rank of a group, including the default group "".
func (p *BatchProfile) GroupRank(group string) (int, bool) {
	rank, ok := p.ranks[group]
	return rank, ok
}

// Groups returns the closed group set in sorted order.
func (p *BatchProfile) Groups() []string {
	return BatchProfileGroups()
}

// BatchProfileGroups returns a fresh sorted copy of the closed group set.
func BatchProfileGroups() []string {
	groups := make([]string, 0, len(batchGroupRanks))
	for name := range batchGroupRanks {
		groups = append(groups, name)
	}
	sort.Strings(groups)
	return groups
}
