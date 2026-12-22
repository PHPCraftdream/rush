package writescope

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/PHPCraftdream/rush/internal/kit/sys/platform"
)

// RevertRefusal says why a violating path was not reverted.
type RevertRefusal struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// Revert restores violating paths: tracked paths are restored from HEAD
// with `git checkout HEAD -- <path>`, untracked paths are removed with
// os.Remove. A path present in preDirty (it had uncommitted changes
// before the run started) is not touched and is reported in refused.
// It returns the paths actually restored or removed.
func Revert(
	ctx context.Context,
	root string,
	violations []Violation,
	preDirty map[string]bool,
) (reverted []string, refused []RevertRefusal) {
	reverted = make([]string, 0)
	refused = make([]RevertRefusal, 0)

	seen := make(map[string]bool)

	for _, violation := range violations {
		rel := toSlashRel(violation.Path)

		if seen[rel] {
			continue
		}

		seen[rel] = true

		if filepath.IsAbs(rel) || rel == ".." ||
			strings.HasPrefix(rel, "../") {
			refused = append(refused, RevertRefusal{
				Path:   rel,
				Reason: "path is outside the worktree",
			})

			continue
		}

		if preDirty[rel] {
			refused = append(refused, RevertRefusal{
				Path: rel,
				Reason: "path had uncommitted changes " +
					"before the run started",
			})

			continue
		}

		if tracked, err := isTracked(ctx, root, rel); err != nil {
			refused = append(refused, RevertRefusal{
				Path:   rel,
				Reason: err.Error(),
			})

			continue
		} else if tracked {
			if err := checkoutHEAD(ctx, root, rel); err != nil {
				refused = append(refused, RevertRefusal{
					Path:   rel,
					Reason: err.Error(),
				})

				continue
			}

			reverted = append(reverted, rel)

			continue
		}

		full := filepath.Join(root, filepath.FromSlash(rel))

		if err := os.Remove(full); err != nil {
			if os.IsNotExist(err) {
				// The violation was a deletion of an untracked path;
				// nothing to remove.
				continue
			}

			refused = append(refused, RevertRefusal{
				Path:   rel,
				Reason: err.Error(),
			})

			continue
		}

		reverted = append(reverted, rel)
	}

	if len(reverted) == 0 {
		reverted = nil
	}

	if len(refused) == 0 {
		refused = nil
	}

	return reverted, refused
}

// gitOut runs a git command in root and returns trimmed stdout.
func gitOut(ctx context.Context, root string, args ...string) (string, error) {
	cmd := platform.Command(ctx, "git", args...)
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0")

	var stdout, stderr bytes.Buffer

	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		reason := strings.TrimSpace(stderr.String())

		if reason == "" {
			reason = err.Error()
		}

		return "", fmt.Errorf("git %s: %s", strings.Join(args, " "), reason)
	}

	return strings.TrimSpace(stdout.String()), nil
}

// isTracked reports whether rel exists in HEAD.
func isTracked(ctx context.Context, root, rel string) (bool, error) {
	cmd := platform.Command(ctx, "git", "cat-file", "-e", "HEAD:"+rel)
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0")

	var stderr bytes.Buffer

	cmd.Stderr = &stderr

	err := cmd.Run()
	if err == nil {
		return true, nil
	}

	var exitErr *exec.ExitError

	if errors.As(err, &exitErr) {
		// Exit status 1 means the object does not exist: untracked.
		return false, nil
	}

	return false, fmt.Errorf(
		"git cat-file -e HEAD:%s: %s",
		rel,
		strings.TrimSpace(stderr.String()),
	)
}

// checkoutHEAD restores rel from HEAD.
func checkoutHEAD(ctx context.Context, root, rel string) error {
	_, err := gitOut(ctx, root, "checkout", "HEAD", "--", rel)

	return err
}
