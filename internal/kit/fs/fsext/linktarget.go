package fsext

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// maxLinkHops bounds link loops.
const maxLinkHops = 40

// IsNetworkPath reports whether opening path contacts another host or a device
// (Windows UNC). Elsewhere it is always false.
func IsNetworkPath(path string) bool {
	volume := filepath.VolumeName(filepath.Clean(path))
	if !strings.HasPrefix(volume, `\\`) {
		return false
	}
	rest, prefixed := strings.CutPrefix(volume, `\\?\`)
	return !prefixed || strings.HasPrefix(strings.ToUpper(rest), `UNC`)
}

// StatLocal calls stat on path unless a link leads it to another host: opening
// that would reach the network, so it reads as missing.
func StatLocal(stat func(string) (os.FileInfo, error), path string) (os.FileInfo, error) {
	if _, network := LinkTarget("", path); network {
		return nil, &os.PathError{Op: "stat", Path: path, Err: os.ErrNotExist}
	}
	return stat(path)
}

// LinkTarget follows every symlink and junction of path, the last element
// included. A network target outside base is returned with network=true and is
// never opened.
func LinkTarget(base, path string) (target string, network bool) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return path, IsNetworkPath(path)
	}
	for range maxLinkHops {
		if IsNetworkPath(abs) && (base == "" || !HasPrefix(abs, base)) {
			return abs, true
		}
		next, followed := followFirstLink(abs)
		if !followed {
			return next, false
		}
		abs = next
	}
	return abs, false
}

// followFirstLink replaces the first link of abs with its target. Junctions are
// not symlinks to Lstat and EvalSymlinks, so Readlink decides.
func followFirstLink(abs string) (string, bool) {
	volume := filepath.VolumeName(abs)
	separator := string(filepath.Separator)
	parts := strings.Split(strings.Trim(abs[len(volume):], separator), separator)
	current := volume + separator
	for i, part := range parts {
		next := filepath.Join(current, part)
		info, err := os.Lstat(next)
		if err != nil {
			return abs, false
		}
		if info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			if link, err := os.Readlink(next); err == nil {
				switch {
				case filepath.IsAbs(link):
				case strings.HasPrefix(filepath.FromSlash(link), separator):
					link = volume + link
				default:
					link = filepath.Join(current, link)
				}
				return filepath.Join(append([]string{link}, parts[i+1:]...)...), true
			}
		}
		current = next
	}
	return abs, false
}

// EvalLinks is filepath.EvalSymlinks that also follows junctions. A link to
// another host is returned as written, never opened.
func EvalLinks(path string) (string, error) {
	if runtime.GOOS != "windows" {
		return filepath.EvalSymlinks(path)
	}
	base := ""
	if IsNetworkPath(path) {
		base = filepath.VolumeName(path) + string(filepath.Separator)
	}
	target, network := LinkTarget(base, path)
	if network {
		return target, nil
	}
	return filepath.EvalSymlinks(target)
}
