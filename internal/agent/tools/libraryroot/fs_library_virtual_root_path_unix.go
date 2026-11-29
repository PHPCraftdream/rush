//go:build !windows

package libraryroot

import (
	"path/filepath"
	"strings"
)

func IsUnderLibraryVirtualRoot(path, root string) bool {
	path = filepath.ToSlash(filepath.Clean(path))
	root = filepath.ToSlash(filepath.Clean(root))
	return path == root || strings.HasPrefix(path, root+"/")
}
