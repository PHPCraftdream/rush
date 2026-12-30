//go:build unix

package projects

import (
	"fmt"
	"os"
	"syscall"
)

func pathVolumeIdentity(path string) (string, bool) {
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return "", false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", false
	}
	return fmt.Sprintf("%d", stat.Dev), true
}
