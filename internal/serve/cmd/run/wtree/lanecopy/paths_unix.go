//go:build !windows

package lanecopy

import "os"

func isReparsePoint(os.FileInfo) bool { return false }
