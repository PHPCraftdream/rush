package cfgmodel

import (
	"context"
	"fmt"
	"math"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// HookConsentGate returns the pinned use-time project consent admission of
// this hook entry, or nil when the entry carries no project-tier provenance
// (a global hook, including an identical-tuple twin, and every entry of a
// non-consent-gated candidate). hooks.Runner calls it at the actual firing;
// the pinned closure re-reads the consent record fresh under its file lock
// and fails closed (ErrConsentEpochChanged family). nil-safe.
func (h HookConfig) HookConsentGate() func(context.Context) error {
	return h.consentAdmission
}

// SetHookConsentAdmission attaches the pinned use-time admission to this
// entry. Called by the config store while building a consent-gated
// candidate (the store cannot touch the unexported field directly); never
// re-stamped after publication.
func (h *HookConfig) SetHookConsentAdmission(admission func(context.Context) error) {
	h.consentAdmission = admission
}

// NormalizeHookEvent folds a hook event key onto its canonical name.
func NormalizeHookEvent(name string) string { return normalizeHookEvent(name) }

// ValidateAutoPurgeOptions checks options.auto_purge_max_age.
func ValidateAutoPurgeOptions(options *Options) error {
	if options == nil {
		return nil
	}
	value := strings.TrimSpace(options.AutoPurgeMaxAge)
	if value == "" {
		if options.AutoPurgeMaxAge != "" {
			return fmt.Errorf("options.auto_purge_max_age: value must not be whitespace-only")
		}
		return nil
	}
	age, err := ParseAutoPurgeDuration(value)
	if err != nil || age < 24*time.Hour {
		return fmt.Errorf("options.auto_purge_max_age: invalid duration %q; must be a valid duration of at least 1d (for example 30d)", value)
	}
	return nil
}

// ValidateRunLimits checks the numeric run and stream limits.
func ValidateRunLimits(options *Options) error {
	if options == nil {
		return nil
	}
	if err := options.ValidateToolInputLimits(); err != nil {
		return err
	}
	if options.MaxConcurrentRuns < 0 {
		return fmt.Errorf("options.max_concurrent_runs: must be a non-negative integer (got %d)", options.MaxConcurrentRuns)
	}
	return nil
}

// ValidateMaxConcurrentRequests checks that every provider limit is positive.
func ValidateMaxConcurrentRequests(limits map[string]int) error {
	for provider, limit := range limits {
		if strings.TrimSpace(provider) == "" {
			return fmt.Errorf("options.max_concurrent_requests: provider ID must not be empty")
		}
		if limit <= 0 {
			return fmt.Errorf("options.max_concurrent_requests.%s: must be a positive integer (got %d)", provider, limit)
		}
	}
	return nil
}

// ParseAutoPurgeDuration parses a session age.
func ParseAutoPurgeDuration(value string) (time.Duration, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, fmt.Errorf("empty duration")
	}
	lower := strings.ToLower(value)
	index := 0
	for index < len(lower) && (lower[index] >= '0' && lower[index] <= '9' || lower[index] == '.') {
		index++
	}
	if index > 0 {
		number, err := strconv.ParseFloat(lower[:index], 64)
		if err != nil || number <= 0 || math.IsInf(number, 0) || math.IsNaN(number) {
			return 0, fmt.Errorf("invalid positive duration %q", value)
		}
		var unit time.Duration
		switch lower[index:] {
		case "s", "sec":
			unit = time.Second
		case "min":
			unit = time.Minute
		case "h":
			unit = time.Hour
		case "d":
			unit = 24 * time.Hour
		case "w":
			unit = 7 * 24 * time.Hour
		case "m", "mo", "mon":
			unit = 30 * 24 * time.Hour
		case "y":
			unit = 365 * 24 * time.Hour
		default:
			unit = 0
		}
		if unit > 0 {
			nanos := number * float64(unit)
			if nanos < 1 || nanos > float64(math.MaxInt64) {
				return 0, fmt.Errorf("duration out of range %q", value)
			}
			return time.Duration(nanos), nil
		}
	}
	// Preserve compound and sub-second time.ParseDuration forms, while
	// keeping the established session-age meanings for d/w/month/year.
	duration, err := time.ParseDuration(lower)
	if err != nil || duration <= 0 {
		return 0, fmt.Errorf("invalid positive duration %q", value)
	}
	return duration, nil
}

// ValidateWorktreeCopyPattern validates one main-checkout-relative copy glob.
func ValidateWorktreeCopyPattern(pattern string) error {
	if err := ValidateWorktreeCopyPath(pattern); err != nil {
		return err
	}
	for _, component := range strings.Split(pattern, "/") {
		if _, err := path.Match(component, "probe"); err != nil {
			return fmt.Errorf("invalid glob component %q: %w", component, err)
		}
	}
	return nil
}

func validateWorktreeCopyPatterns(patterns []string) error {
	for i, pattern := range patterns {
		if err := ValidateWorktreeCopyPattern(pattern); err != nil {
			return fmt.Errorf("options.worktree.copy[%d]: %w", i, err)
		}
	}
	return nil
}

// ValidateWorktreeCopyPath validates one main-checkout-relative copied path.
func ValidateWorktreeCopyPath(name string) error {
	if name == "" || strings.ContainsRune(name, 0) || strings.HasPrefix(name, "/") || strings.ContainsAny(name, `\\:`) {
		return fmt.Errorf("path must be a safe relative slash path without NUL")
	}
	for _, component := range strings.Split(name, "/") {
		if component == "" || component == "." || component == ".." {
			return fmt.Errorf("invalid path component %q", component)
		}
		if IsReservedWorktreeCopyComponent(component) {
			return fmt.Errorf("reserved path component %q", component)
		}
	}
	return nil
}

// IsReservedWorktreeCopyComponent reports whether a component is reserved.
func IsReservedWorktreeCopyComponent(component string) bool {
	return strings.EqualFold(component, ".git") || strings.EqualFold(component, ".rush") || strings.EqualFold(component, "worktrees")
}

// IsReservedWorktreeCopyPath reports whether a path contains a reserved component.
func IsReservedWorktreeCopyPath(name string) bool {
	for _, component := range strings.Split(name, "/") {
		if IsReservedWorktreeCopyComponent(component) {
			return true
		}
	}
	return false
}

// ValidateWorktreePublishOptions checks the global-only
// options.worktree.publish policy: remote names, branch globs, land
// targets and the audit file path. Nil sections are always valid.
func ValidateWorktreePublishOptions(options *Options) error {
	if options == nil || options.Worktree == nil || options.Worktree.Publish == nil {
		return nil
	}
	p := options.Worktree.Publish
	if err := validateWorktreePublishRemotes(p.Remotes); err != nil {
		return err
	}
	if err := validateWorktreePublishBranchPatterns(p.BranchPatterns); err != nil {
		return err
	}
	if err := validateWorktreePublishLandInto(p.LandInto); err != nil {
		return err
	}
	return validateWorktreePublishAuditFile(p.AuditFile)
}

// validateWorktreePublishRemotes rejects an empty allowlist and any
// remote name that is not a safe git remote shorthand.
func validateWorktreePublishRemotes(remotes []string) error {
	if len(remotes) == 0 {
		return fmt.Errorf("options.worktree.publish.remotes: must list at least one allowed remote when options.worktree.publish is set")
	}
	seen := make(map[string]struct{}, len(remotes))
	for _, remote := range remotes {
		if strings.TrimSpace(remote) == "" {
			return fmt.Errorf("options.worktree.publish.remotes: remote name must not be empty")
		}
		if strings.HasPrefix(remote, "-") {
			return fmt.Errorf("options.worktree.publish.remotes: remote name %q must not start with '-'", remote)
		}
		if err := rejectWorktreePublishForbiddenRunes("options.worktree.publish.remotes", remote); err != nil {
			return err
		}
		if strings.ContainsAny(remote, "/\\") || strings.Contains(remote, "..") {
			return fmt.Errorf("options.worktree.publish.remotes: remote name %q must not contain '/', '\\' or '..'", remote)
		}
		if _, duplicate := seen[remote]; duplicate {
			return fmt.Errorf("options.worktree.publish.remotes: duplicate remote name %q", remote)
		}
		seen[remote] = struct{}{}
	}
	return nil
}

// validateWorktreePublishBranchPatterns rejects an empty allowlist,
// malformed globs and duplicates.
func validateWorktreePublishBranchPatterns(patterns []string) error {
	if len(patterns) == 0 {
		return fmt.Errorf("options.worktree.publish.branch_patterns: must list at least one allowed branch glob when options.worktree.publish is set")
	}
	seen := make(map[string]struct{}, len(patterns))
	for _, pattern := range patterns {
		if pattern == "" {
			return fmt.Errorf("options.worktree.publish.branch_patterns: pattern must not be empty")
		}
		if _, err := path.Match(pattern, "probe"); err != nil {
			return fmt.Errorf("options.worktree.publish.branch_patterns: invalid glob %q: %v", pattern, err)
		}
		if _, duplicate := seen[pattern]; duplicate {
			return fmt.Errorf("options.worktree.publish.branch_patterns: duplicate pattern %q", pattern)
		}
		seen[pattern] = struct{}{}
	}
	return nil
}

// validateWorktreePublishLandInto rejects unsafe PR target branch
// names; the list itself is optional.
func validateWorktreePublishLandInto(landInto []string) error {
	seen := make(map[string]struct{}, len(landInto))
	for _, branch := range landInto {
		if strings.TrimSpace(branch) == "" {
			return fmt.Errorf("options.worktree.publish.land_into: branch name must not be empty")
		}
		if strings.HasPrefix(branch, "-") {
			return fmt.Errorf("options.worktree.publish.land_into: branch name %q must not start with '-'", branch)
		}
		if err := rejectWorktreePublishForbiddenRunes("options.worktree.publish.land_into", branch); err != nil {
			return err
		}
		if strings.ContainsAny(branch, "@") || strings.Contains(branch, "..") || strings.HasSuffix(branch, "@{") {
			return fmt.Errorf("options.worktree.publish.land_into: branch name %q must not contain '@' or '..'", branch)
		}
		if strings.HasPrefix(branch, "/") || strings.HasSuffix(branch, "/") || strings.HasSuffix(branch, ".lock") {
			return fmt.Errorf("options.worktree.publish.land_into: branch name %q must not start or end with '/' or end with '.lock'", branch)
		}
		if _, duplicate := seen[branch]; duplicate {
			return fmt.Errorf("options.worktree.publish.land_into: duplicate branch name %q", branch)
		}
		seen[branch] = struct{}{}
	}
	return nil
}

// validateWorktreePublishAuditFile rejects a whitespace-only or
// control-character audit file path.
func validateWorktreePublishAuditFile(auditFile string) error {
	if auditFile == "" {
		return nil
	}
	if strings.TrimSpace(auditFile) == "" {
		return fmt.Errorf("options.worktree.publish.audit_file: must not be whitespace-only")
	}
	for _, r := range auditFile {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("options.worktree.publish.audit_file: must not contain control characters")
		}
	}
	return nil
}

// rejectWorktreePublishForbiddenRunes refuses whitespace, control
// characters and the git-reference metacharacters `~^:?*[\`.
func rejectWorktreePublishForbiddenRunes(prefix, value string) error {
	for _, r := range value {
		if r < 0x20 || r == 0x7f || unicode.IsSpace(r) {
			return fmt.Errorf("%s: %q must not contain whitespace or control characters", prefix, value)
		}
		if strings.ContainsRune("~^:?*[\\", r) {
			return fmt.Errorf("%s: %q must not contain any of '~^:?*[\\'", prefix, value)
		}
	}
	return nil
}
