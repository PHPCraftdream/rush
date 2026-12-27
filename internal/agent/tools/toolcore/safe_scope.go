package toolcore

import (
	"path/filepath"
	"slices"
	"strings"

	"github.com/PHPCraftdream/rush/internal/kit/fs/filepathext"
	"github.com/PHPCraftdream/rush/internal/kit/fs/fsext"
	"github.com/PHPCraftdream/rush/internal/kit/sys/shell"
)

// IsSafeReadOnlyIn is IsSafeReadOnlyCommand for a run rooted at root that
// executes in dir: a command that reads outside root needs a permission.
func IsSafeReadOnlyIn(command, root, dir string) bool {
	if !IsSafeReadOnlyCommand(command) {
		return false
	}
	args, _ := shell.ParseVerbatimCommand(command)
	switch {
	case commandNameMatches(args[0], "du"):
		return insideRoot(root, dir)
	case commandNameMatches(args[0], "git"), commandNameMatches(args[0], "ls"):
		if !insideRoot(root, dir) {
			return false
		}
		options := true
		for _, arg := range args[1:] {
			switch {
			case options && arg == "--":
				options = false
			case options && strings.HasPrefix(arg, "-"):
			case !argInsideRoot(root, dir, arg):
				return false
			}
		}
	}
	return true
}

// argInsideRoot reads arg as a path, the widest thing it can be.
func argInsideRoot(root, dir, arg string) bool {
	if strings.HasPrefix(arg, "~") || slices.Contains(strings.Split(filepath.ToSlash(arg), "/"), "..") {
		return false
	}
	path := arg
	if !filepathext.SmartIsAbs(arg) {
		if filepath.VolumeName(arg) != "" {
			return false // drive-relative
		}
		path = filepath.Join(dir, arg)
	}
	if strings.ContainsAny(arg, "*?") {
		matches, err := filepath.Glob(path)
		if err != nil {
			return false
		}
		for _, match := range matches {
			if !insideRoot(root, match) {
				return false
			}
		}
	}
	return insideRoot(root, path)
}

// insideRoot resolves links on both sides before comparing.
func insideRoot(root, path string) bool {
	rel, err := filepath.Rel(resolveExisting(root), resolveExisting(path))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// resolveExisting resolves the longest prefix of path that resolves, following
// junctions too (filepath.EvalSymlinks leaves Windows junctions unresolved). Any
// error walks up: "HEAD:file" is an invalid name on Windows, not a missing one.
func resolveExisting(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		return path
	}
	for prefix := abs; ; prefix = filepath.Dir(prefix) {
		if resolved, err := fsext.EvalLinks(prefix); err == nil {
			return filepath.Join(resolved, strings.TrimPrefix(abs, prefix))
		}
		if filepath.Dir(prefix) == prefix {
			return abs
		}
	}
}
