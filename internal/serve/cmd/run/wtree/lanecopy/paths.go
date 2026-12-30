package lanecopy

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	cfgmodel "github.com/PHPCraftdream/rush/internal/config/model"
)

// CheckRoots verifies that the main and lane roots themselves are safe.
func CheckRoots(main, lane string) error {
	if err := checkMainRoot(main); err != nil {
		return fmt.Errorf("invalid main root: %w", err)
	}
	if err := checkLaneRoot(lane); err != nil {
		return fmt.Errorf("invalid lane root: %w", err)
	}
	return nil
}

func checkMainRoot(path string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("path is not absolute")
	}
	for _, component := range strings.FieldsFunc(path, func(r rune) bool { return r == '/' || r == '\\' }) {
		if component == ".." {
			return fmt.Errorf("path contains parent traversal")
		}
	}
	path = filepath.Clean(path)
	volume := filepath.VolumeName(path)
	if filepath.Separator == '\\' && volume == "" {
		return fmt.Errorf("path is not fully qualified")
	}
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("inspect %q: %w", path, err)
	}
	if isLinkOrReparse(info) {
		return fmt.Errorf("path component %q is a link or reparse point", path)
	}
	if !info.IsDir() {
		return fmt.Errorf("path component %q is not a directory", path)
	}
	return nil
}

func checkLaneRoot(path string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("path is not absolute")
	}
	for _, component := range strings.FieldsFunc(path, func(r rune) bool { return r == '/' || r == '\\' }) {
		if component == ".." {
			return fmt.Errorf("path contains parent traversal")
		}
	}
	path = filepath.Clean(path)
	volume := filepath.VolumeName(path)
	if filepath.Separator == '\\' && volume == "" {
		return fmt.Errorf("path is not fully qualified")
	}
	parent := filepath.Dir(path)
	info, err := os.Lstat(parent)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("inspect %q: %w", parent, err)
	}
	if isLinkOrReparse(info) {
		return fmt.Errorf("path component %q is a link or reparse point", parent)
	}
	if !info.IsDir() {
		return fmt.Errorf("path component %q is not a directory", parent)
	}
	info, err = os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("inspect %q: %w", path, err)
	}
	if isLinkOrReparse(info) {
		return fmt.Errorf("path component %q is a link or reparse point", path)
	}
	if !info.IsDir() {
		return fmt.Errorf("path component %q is not a directory", path)
	}
	return nil
}

// safeInfo returns information for rel after lstat-checking every component
// beneath root. It never follows links or Windows reparse points.
func safeInfo(root *os.Root, rel string) (os.FileInfo, error) {
	if root == nil {
		return nil, fmt.Errorf("nil root")
	}
	if rel == "." {
		return root.Lstat(".")
	}
	if rel == "" || filepath.IsAbs(rel) || strings.HasPrefix(rel, "/") || strings.ContainsAny(rel, `\\:`) {
		return nil, fmt.Errorf("path must be relative")
	}
	components := strings.Split(rel, "/")
	current := ""
	for i, component := range components {
		if component == "" || component == "." || component == ".." {
			return nil, fmt.Errorf("invalid path component %q", component)
		}
		if current == "" {
			current = component
		} else {
			current = filepath.Join(current, component)
		}
		info, err := root.Lstat(current)
		if err != nil {
			return nil, err
		}
		if isLinkOrReparse(info) {
			return nil, fmt.Errorf("path component %q is a link or reparse point", current)
		}
		if i < len(components)-1 && !info.IsDir() {
			return nil, fmt.Errorf("path component %q is not a directory", current)
		}
		if i == len(components)-1 {
			return info, nil
		}
	}
	return nil, fmt.Errorf("invalid path %q", rel)
}

// validate delegates pattern validation to the shared worktree-copy path validator.
func validate(pattern string) error {
	return cfgmodel.ValidateWorktreeCopyPattern(pattern)
}

// secret reports whether name's basename matches a commonly sensitive file.
func secret(name string) bool {
	name = strings.ToLower(name)
	if i := strings.LastIndexAny(name, `/\\`); i >= 0 {
		name = name[i+1:]
	}
	return name == ".env" || strings.HasPrefix(name, ".env.") ||
		strings.HasSuffix(name, ".pem") || strings.HasSuffix(name, ".key") ||
		strings.HasPrefix(name, "id_rsa") || strings.HasPrefix(name, "credentials") ||
		strings.HasSuffix(name, ".pfx")
}

func isLinkOrReparse(info os.FileInfo) bool {
	return info.Mode()&os.ModeSymlink != 0 || isReparsePoint(info)
}
