package verify

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/PHPCraftdream/rush/internal/kit/sys/platform"
	static "github.com/PHPCraftdream/rush/internal/serve/ops/verify/static"
)

func worktreeRoot(ctx context.Context, directory string) (string, error) {
	cmd := platform.Command(ctx, "git", "rev-parse", "--show-toplevel")
	cmd.Dir = directory
	b, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("directory is not inside a git worktree: %w", err)
	}
	root, err := filepath.Abs(strings.TrimSpace(string(b)))
	if err != nil {
		return "", fmt.Errorf("invalid repository root: %w", err)
	}
	return root, nil
}

func RunTree(ctx context.Context, target string) (static.Tree, error) {
	candidate := target
	var root string
	var err error
	if !filepath.IsAbs(candidate) {
		cwd, e := os.Getwd()
		if e != nil {
			return static.Tree{}, fmt.Errorf("cannot determine current directory: %w", e)
		}
		root, err = worktreeRoot(ctx, cwd)
		if err != nil {
			return static.Tree{}, err
		}
		candidate = filepath.Join(root, filepath.FromSlash(candidate))
	} else {
		candidate = filepath.Clean(candidate)
	}
	candidate, err = filepath.Abs(candidate)
	if err != nil {
		return static.Tree{}, err
	}
	if filepath.IsAbs(target) {
		root, err = worktreeRoot(ctx, candidate)
		if err != nil {
			return static.Tree{}, err
		}
	}
	// Windows reports temp paths in 8.3 short form on one side and long form on
	// the other; compare canonical forms so an inside path is never "outside".
	root = canonicalPath(root)
	candidate = canonicalPath(candidate)
	targetRel, err := filepath.Rel(root, candidate)
	if err != nil {
		return static.Tree{}, err
	}
	if targetRel == ".." || strings.HasPrefix(targetRel, ".."+string(filepath.Separator)) {
		return static.Tree{}, fmt.Errorf("target outside repository")
	}
	info, err := os.Stat(candidate)
	if err != nil || !info.IsDir() {
		return static.Tree{}, fmt.Errorf("target is missing or not a directory")
	}
	cmd := platform.Command(ctx, "git", "ls-files", "-z")
	cmd.Dir = root
	raw, err := cmd.Output()
	if err != nil {
		return static.Tree{}, fmt.Errorf("git ls-files failed: %w", err)
	}
	paths := []string{}
	trimmed := strings.TrimSuffix(string(raw), "\x00")
	if trimmed != "" {
		paths = strings.Split(trimmed, "\x00")
	}
	return static.InspectTree(root, filepath.ToSlash(targetRel), paths)
}

// canonicalPath resolves symlinks and, on Windows, short 8.3 names; a path
// that cannot be resolved is returned unchanged.
func canonicalPath(p string) string {
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return resolved
	}
	return p
}
