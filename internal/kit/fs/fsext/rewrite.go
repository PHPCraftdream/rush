package fsext

import (
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
)

// AtomicRewriteFile is AtomicWriteFile for user files: an existing file keeps
// its permission bits, a new one gets perm less the umask.
func AtomicRewriteFile(path string, data []byte, perm os.FileMode) error {
	path = filepath.Clean(path)
	f, err := CreateRewriteTemp(path, perm)
	if err != nil {
		return fmt.Errorf("atomic write: create temp: %w", err)
	}
	return commitTemp(f, path, data)
}

var linkFile = os.Link // test seam

// AtomicCreateFile creates path and never replaces a file there: it links a
// complete temp file into place. Without hard links it creates path directly.
func AtomicCreateFile(path string, data []byte, perm os.FileMode) error {
	path = filepath.Clean(path)
	f, err := CreateRewriteTemp(path, perm)
	if err != nil {
		return fmt.Errorf("atomic create: create temp: %w", err)
	}

	tmp := f.Name()
	defer func() { _ = os.Remove(tmp) }()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("atomic create: write temp: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("atomic create: fsync temp: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("atomic create: close temp: %w", err)
	}
	if err := linkFile(tmp, path); err == nil {
		return nil
	} else if errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("atomic create: link %s -> %s: %w", tmp, path, err)
	}
	return createDirectly(path, data, perm)
}

func createDirectly(path string, data []byte, perm os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return fmt.Errorf("atomic create: %w", err)
	}
	_, err = f.Write(data)
	if err = errors.Join(err, f.Close()); err != nil {
		_ = os.Remove(path)
		return fmt.Errorf("atomic create: write %s: %w", path, err)
	}
	return nil
}

// CreateRewriteTemp creates the temp file to be renamed over path, with the
// mode AtomicRewriteFile promises.
func CreateRewriteTemp(path string, perm os.FileMode) (*os.File, error) {
	info, err := os.Stat(path)
	if err == nil && info.Mode().IsRegular() {
		f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
		if err != nil {
			return nil, err
		}
		if err := f.Chmod(info.Mode().Perm()); err != nil {
			f.Close()
			_ = os.Remove(f.Name())
			return nil, err
		}
		return f, nil
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	// os.CreateTemp fixes the mode at 0600, so name the file here.
	for range 100 {
		name := path + "." + strconv.FormatUint(rand.Uint64(), 36) + ".tmp"
		f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
		if !errors.Is(err, fs.ErrExist) {
			return f, err
		}
	}
	return nil, fmt.Errorf("no free temp name for %s", path)
}
