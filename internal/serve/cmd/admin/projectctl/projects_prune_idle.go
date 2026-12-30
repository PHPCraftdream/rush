package projectctl

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/PHPCraftdream/rush/internal/kit/fs/filelock"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/sessions/lockscan"
)

func storeBusy(dir string) (string, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return "", err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "store is not a directory", nil
	}

	hosts, exists, reason, err := storeEntries(filepath.Join(dir, "hosts"))
	if err != nil {
		return "", err
	}
	if reason != "" {
		return reason, nil
	}
	if exists {
		for _, entry := range hosts {
			if filepath.Ext(entry.Name()) != ".lock" || !entry.Type().IsRegular() {
				return "unrecognized host entry", nil
			}
		}
		offenders, err := lockscan.LiveHosts(dir)
		if err != nil {
			return "", err
		}
		if len(offenders) != 0 {
			return "live or unknown host lock: " + strings.Join(offenders, ", "), nil
		}
	}

	locks, exists, reason, err := storeEntries(filepath.Join(dir, "locks"))
	if err != nil {
		return "", err
	}
	if reason != "" {
		return reason, nil
	}
	if exists {
		for _, entry := range locks {
			name := entry.Name()
			lockName := sessionLockName(name)
			pidName := strings.HasSuffix(name, ".pid") && sessionLockName(strings.TrimSuffix(name, ".pid"))
			genName := strings.HasSuffix(name, ".gen") && sessionLockName(strings.TrimSuffix(name, ".gen"))
			if !lockName && !pidName && !genName {
				continue
			}
			if !entry.Type().IsRegular() || lockName && !readable(filepath.Join(dir, "locks", name)) {
				return fmt.Sprintf("unreadable session lock entry %q", name), nil
			}
		}
		offenders, err := lockscan.LiveSessionLocksKernel(dir)
		if err != nil {
			return "", err
		}
		if len(offenders) != 0 {
			return "live or unreadable session lock: " + strings.Join(offenders, ", "), nil
		}
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == "hosts" || name == "locks" || name == "trees" || filepath.Ext(name) != ".lock" {
			continue
		}
		busy, err := heldLock(filepath.Join(dir, name))
		if err != nil {
			return "", err
		}
		if busy {
			return fmt.Sprintf("held root lock: %s", name), nil
		}
	}

	trees, exists, reason, err := storeEntries(filepath.Join(dir, "trees"))
	if err != nil {
		return "", err
	}
	if reason != "" {
		return reason, nil
	}
	if !exists {
		return "", nil
	}
	for _, entry := range trees {
		path := filepath.Join(dir, "trees", entry.Name())
		if filepath.Ext(entry.Name()) == ".lock" {
			busy, err := heldLock(path)
			if err != nil {
				return "", err
			}
			if busy {
				return fmt.Sprintf("held tree lock %q", filepath.Join("trees", entry.Name())), nil
			}
			continue
		}
		if entry.IsDir() {
			reason, err := treeLocksBusy(path)
			if err != nil || reason != "" {
				return reason, err
			}
		}
	}
	return "", nil
}

func storeEntries(path string) ([]fs.DirEntry, bool, string, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, "", nil
	}
	if err != nil {
		return nil, false, "", err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, true, fmt.Sprintf("expected directory %q", filepath.Base(path)), nil
	}
	entries, err := os.ReadDir(path)
	return entries, true, "", err
}

func sessionLockName(name string) bool {
	return strings.HasPrefix(name, "session-") && strings.HasSuffix(name, ".lock") && len(name) > len("session-.lock")
}

func readable(path string) bool {
	for _, candidate := range []string{path + ".pid", path} {
		file, err := os.Open(candidate)
		if err != nil {
			continue
		}
		var b [1]byte
		_, readErr := file.Read(b[:])
		closeErr := file.Close()
		if (readErr == nil || errors.Is(readErr, io.EOF)) && closeErr == nil {
			return true
		}
	}
	return false
}

func heldLock(path string) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return false, fmt.Errorf("lock path %s is not a regular file", path)
	}
	status, err := filelock.ProbeShared(path)
	if err != nil {
		return false, err
	}
	if status == filelock.LockStatusUnknown {
		return false, fmt.Errorf("lock probe for %s returned unknown status", path)
	}
	return status == filelock.LockStatusAlive, nil
}

func treeLocksBusy(dir string) (string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	for _, entry := range entries {
		if filepath.Ext(entry.Name()) != ".lock" {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		busy, err := heldLock(path)
		if err != nil {
			return "", err
		}
		if busy {
			return fmt.Sprintf("held tree lock %q", filepath.Join(filepath.Base(dir), entry.Name())), nil
		}
	}
	return "", nil
}
