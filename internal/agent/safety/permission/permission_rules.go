package permission

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/PHPCraftdream/rush/internal/config/domains/datadir"
	"github.com/PHPCraftdream/rush/internal/kit/fs/filepathext"
	"github.com/PHPCraftdream/rush/internal/kit/fs/fsext"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"golang.org/x/text/unicode/norm"
)

type (
	protectedPathsContextKey struct{}
	virtualDiskKey           struct{}
)

// WithVirtualDisk marks ctx as operating on a virtual disk.
func WithVirtualDisk(ctx context.Context) context.Context {
	return context.WithValue(ctx, virtualDiskKey{}, true)
}

func isVirtualDisk(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	virtual, _ := ctx.Value(virtualDiskKey{}).(bool)
	return virtual
}

// WithProtectedPaths stores paths that require explicit approval in ctx.
func WithProtectedPaths(ctx context.Context, paths []string) context.Context {
	return context.WithValue(ctx, protectedPathsContextKey{}, append([]string(nil), paths...))
}

// ProtectedPathsFrom returns the paths WithProtectedPaths put on ctx.
func ProtectedPathsFrom(ctx context.Context) []string {
	paths, _ := ctx.Value(protectedPathsContextKey{}).([]string)
	return paths
}

func foldProtectedPath(path string) string {
	return norm.NFC.String(strings.ToLower(filepath.Clean(path)))
}

// longSpelling expands links and Windows 8.3 names in the part of path that
// exists, so two spellings of one file compare equal.
func longSpelling(path string) string {
	rest := ""
	for current := filepath.Clean(path); ; {
		if long, err := filepath.EvalSymlinks(current); err == nil {
			return filepath.Join(long, rest)
		}
		parent := filepath.Dir(current)
		if parent == current {
			return path
		}
		rest = filepath.Join(filepath.Base(current), rest)
		current = parent
	}
}

func MatchesProtectedPaths(ctx context.Context, root, path string) bool {
	if ctx == nil || path == "" {
		return false
	}
	protected, _ := ctx.Value(protectedPathsContextKey{}).([]string)
	if len(protected) == 0 {
		return false
	}
	candidate := filepathext.SmartJoin(root, path)
	resolvedCandidate := candidate
	if !isVirtualDisk(ctx) {
		resolvedCandidate, _ = fsext.LinkTarget("", candidate)
		resolvedCandidate = longSpelling(resolvedCandidate)
	}
	within := func(candidate, base string) bool {
		candidate, base = foldProtectedPath(candidate), foldProtectedPath(base)
		return candidate == base || strings.HasPrefix(candidate, strings.TrimRight(base, string(filepath.Separator))+string(filepath.Separator))
	}
	for _, p := range protected {
		if p == "" {
			continue
		}
		base := p
		if !filepath.IsAbs(base) {
			base = filepathext.SmartJoin(root, base)
		}
		resolvedBase := base
		if !isVirtualDisk(ctx) {
			resolvedBase, _ = fsext.LinkTarget("", base)
			resolvedBase = longSpelling(resolvedBase)
		}
		if within(candidate, base) || within(resolvedCandidate, resolvedBase) || within(candidate, resolvedBase) || within(resolvedCandidate, base) {
			return true
		}
	}
	return false
}

func LexicalProtectedWrite(path string) (deny, ask bool) {
	normalize := func(s string) string {
		s = filepath.ToSlash(s)
		parts := strings.Split(s, "/")
		for i, p := range parts {
			if j := strings.IndexByte(p, ':'); j >= 0 {
				p = p[:j]
			}
			parts[i] = strings.ToLower(strings.TrimRight(p, ". "))
		}
		return strings.Join(parts, "/")
	}
	classify := func(candidate string) (bool, bool) {
		n := normalize(candidate)
		parts := strings.Split(n, "/")
		base := parts[len(parts)-1]
		if base == "api-tokens.json" || base == "api-tokens.ktav" || base == "api-tokens.state" {
			return true, false
		}
		askNames := map[string]bool{"skill.md": true, "agents.md": true, "claude.md": true, "claude.local.md": true, "gemini.md": true, "rush.md": true, "rush.local.md": true, ".cursorrules": true, "copilot-instructions.md": true}
		ask := false
		for i, p := range parts {
			if p == ".git" {
				return true, false
			}
			if p == ".rush" && i+1 < len(parts) && parts[i+1] == "state" {
				return true, false
			}
			if p == ".claude" || p == ".githooks" {
				ask = true
			}
			if p == ".agents" && i+1 < len(parts) && parts[i+1] == "skills" {
				ask = true
			}
			if p == ".rush" && i+1 < len(parts) && (parts[i+1] == "skills" || parts[i+1] == "system-prompts") {
				ask = true
			}
			if p == ".cursor" && i+1 < len(parts) && (parts[i+1] == "rules" || parts[i+1] == "skills") {
				ask = true
			}
		}
		if askNames[base] {
			ask = true
		}
		return false, ask
	}
	return classify(path)
}

func ProtectedWrite(root, path string) (deny, ask bool) {
	if path == "" {
		return false, false
	}

	absCandidate := path
	if root != "" {
		if !filepath.IsAbs(absCandidate) {
			absCandidate = filepath.Join(root, absCandidate)
		}
	} else if !filepath.IsAbs(absCandidate) {
		absCandidate, _ = filepath.Abs(absCandidate)
	}
	lexicalAsk := false
	if d, a := LexicalProtectedWrite(absCandidate); d {
		return true, false
	} else {
		lexicalAsk = a
	}
	resolved, network := fsext.LinkTarget("", absCandidate)
	if d, a := LexicalProtectedWrite(resolved); d {
		return true, false
	} else {
		lexicalAsk = lexicalAsk || a
	}
	if network {
		return false, lexicalAsk
	}
	for _, file := range []string{datadir.GlobalConfig(), datadir.GlobalConfigData()} {
		if file == "" || fsext.IsNetworkPath(file) {
			continue
		}
		dir := filepath.Dir(file)
		if sameFilePath(absCandidate, file) {
			return true, false
		}
		for _, name := range []string{"api-tokens.json", "api-tokens.ktav", "api-tokens.state"} {
			if sameFilePath(absCandidate, filepath.Join(dir, name)) {
				return true, false
			}
		}
		if root != "" && pathWithin(root, dir) {
			continue
		}
		target, _ := fsext.LinkTarget("", dir)
		if pathWithin(absCandidate, dir) || pathWithin(resolved, target) {
			return true, false
		}
	}
	for _, dir := range datadir.GlobalSkillsDirs() {
		if dir != "" && !fsext.IsNetworkPath(dir) && (pathWithin(absCandidate, dir) || pathWithin(resolved, dir)) {
			lexicalAsk = true
		}
	}
	return false, lexicalAsk
}

func pathWithin(path, dir string) bool {
	p, err1 := filepath.Abs(path)
	d, err2 := filepath.Abs(dir)
	if err1 != nil || err2 != nil {
		return false
	}
	rel, err := filepath.Rel(d, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// statFile is a test seam.
var statFile = os.Stat

func sameFilePath(a, b string) bool {
	ai, err := fsext.StatLocal(statFile, a)
	if err != nil {
		return false
	}
	bi, err := fsext.StatLocal(statFile, b)
	return err == nil && os.SameFile(ai, bi)
}

func (s *permissionService) ListSessionPermissions(ctx context.Context, sessionID string) ([]db.SessionPermission, error) {
	return s.q.ListSessionPermissions(ctx, sessionID)
}

func (s *permissionService) UpdatePermissionEnabled(ctx context.Context, ruleID string, enabled bool) error {
	var enabledInt int64
	if enabled {
		enabledInt = 1
	}
	return s.q.UpdatePermissionEnabled(ctx, db.UpdatePermissionEnabledParams{
		Enabled: enabledInt,
		ID:      ruleID,
	})
}

func (s *permissionService) DeletePermission(ctx context.Context, ruleID string) error {
	return s.q.DeletePermission(ctx, ruleID)
}
