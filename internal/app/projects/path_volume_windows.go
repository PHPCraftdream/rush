//go:build windows

package projects

import (
	"os"
	"path/filepath"
	"strings"
)

func pathVolumeIdentity(path string) (string, bool) {
	root := filepath.VolumeName(path) + string(os.PathSeparator)
	if root == string(os.PathSeparator) {
		return "", false
	}
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		return "", false
	}
	return strings.ToLower(root), true
}
