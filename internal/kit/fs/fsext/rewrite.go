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
