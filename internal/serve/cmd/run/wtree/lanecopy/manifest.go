package lanecopy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	cfgmodel "github.com/PHPCraftdream/rush/internal/config/model"
	"github.com/PHPCraftdream/rush/internal/kit/sys/gitcmd"
)

const manifestName = "rush-lanecopy.paths"

// save writes copied paths to a lane-private manifest, refusing to replace an
// existing manifest.
func save(ctx context.Context, lane string, paths []string) error {
	gitDir, err := laneGitDir(ctx, lane)
	if err != nil {
		return err
	}
	var content []byte
	for _, name := range paths {
		if err := cfgmodel.ValidateWorktreeCopyPath(name); err != nil {
			return fmt.Errorf("invalid manifest path %q: %w", name, err)
		}
		content = append(content, name...)
		content = append(content, 0)
	}
	manifest := filepath.Join(gitDir, manifestName)
	file, err := os.OpenFile(manifest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create lane-copy manifest: %w", err)
	}
	if _, err := io.Copy(file, bytes.NewReader(content)); err != nil {
		closeErr := file.Close()
		removeErr := os.Remove(manifest)
		return fmt.Errorf("write lane-copy manifest: %w", errors.Join(err, closeErr, removeErr))
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(manifest)
		return fmt.Errorf("close lane-copy manifest: %w", err)
	}
	return nil
}

// Copied reads the lane-private manifest. A missing manifest represents an
// empty set.
func Copied(ctx context.Context, lane string) (map[string]bool, error) {
	gitDir, err := laneGitDir(ctx, lane)
	if err != nil {
		return nil, err
	}
	content, err := os.ReadFile(filepath.Join(gitDir, manifestName))
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]bool{}, nil
		}
		return nil, fmt.Errorf("read lane-copy manifest: %w", err)
	}
	copied := make(map[string]bool)
	for _, name := range bytes.Split(content, []byte{0}) {
		if len(name) == 0 {
			continue
		}
		copied[string(name)] = true
	}
	return copied, nil
}

func laneGitDir(ctx context.Context, lane string) (string, error) {
	output, err := gitcmd.Bytes(ctx, lane, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return "", fmt.Errorf("find lane git directory: %w", err)
	}
	gitDir := strings.TrimSuffix(string(output), "\n")
	gitDir = strings.TrimSuffix(gitDir, "\r")
	if gitDir == "" {
		return "", fmt.Errorf("git returned an empty lane git directory")
	}
	return gitDir, nil
}
