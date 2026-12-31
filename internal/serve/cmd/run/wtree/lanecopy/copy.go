package lanecopy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
)

type entry struct {
	name string
	info os.FileInfo
}

// Apply copies the planned files from main into lane without replacing any
// existing lane files, then records the paths that were copied.
func Apply(ctx context.Context, main, lane string, patterns []string, stderr io.Writer) (count int, retErr error) {
	if err := CheckRoots(main, lane); err != nil {
		return 0, err
	}

	src, err := os.OpenRoot(main)
	if err != nil {
		return 0, fmt.Errorf("open main root: %w", err)
	}
	defer func() { retErr = errors.Join(retErr, src.Close()) }()

	dst, err := os.OpenRoot(lane)
	if err != nil {
		return 0, fmt.Errorf("open lane root: %w", err)
	}
	defer func() { retErr = errors.Join(retErr, dst.Close()) }()

	planned, err := plan(ctx, src, dst, patterns, stderr)
	if err != nil {
		return 0, err
	}

	paths := make([]string, 0, len(planned))
	for _, file := range planned {
		if err := ctx.Err(); err != nil {
			return len(paths), err
		}
		if err := copyEntry(ctx, src, dst, file); err != nil {
			return len(paths), fmt.Errorf("copy %q: %w", file.name, err)
		}
		paths = append(paths, file.name)
	}
	if err := ctx.Err(); err != nil {
		return len(paths), err
	}
	if err := save(ctx, lane, paths); err != nil {
		return len(paths), err
	}
	return len(paths), nil
}

func copyEntry(ctx context.Context, src, dst *os.Root, file entry) (err error) {
	if file.info == nil {
		return fmt.Errorf("planned file has no file information")
	}

	sourceInfo, err := safeInfo(src, file.name)
	if err != nil {
		return fmt.Errorf("inspect source: %w", err)
	}
	if !file.info.Mode().IsRegular() || !sourceInfo.Mode().IsRegular() {
		return fmt.Errorf("source is not a regular file")
	}
	if !os.SameFile(file.info, sourceInfo) || file.info.Size() != sourceInfo.Size() {
		return fmt.Errorf("source changed after planning")
	}

	destinationInfo, destinationExists, err := inspectDestination(dst, file.name)
	if err != nil {
		return fmt.Errorf("inspect destination: %w", err)
	}
	if destinationExists && os.SameFile(sourceInfo, destinationInfo) {
		return fmt.Errorf("source and destination are the same file")
	}
	if destinationExists {
		return fmt.Errorf("destination already exists")
	}

	in, err := src.Open(filepath.FromSlash(file.name))
	if err != nil {
		return fmt.Errorf("open source: %w", err)
	}
	defer func() { err = errors.Join(err, in.Close()) }()

	openedInfo, err := in.Stat()
	if err != nil {
		return fmt.Errorf("stat opened source: %w", err)
	}
	if !openedInfo.Mode().IsRegular() || !os.SameFile(sourceInfo, openedInfo) ||
		openedInfo.Size() != sourceInfo.Size() {
		return fmt.Errorf("opened source changed or is not a regular file")
	}

	parent := path.Dir(file.name)
	if parent != "." {
		if err := dst.MkdirAll(filepath.FromSlash(parent), 0o755); err != nil {
			return fmt.Errorf("create destination directory: %w", err)
		}
	}
	// Recheck after creating parents: safeInfo rejects links and reparse
	// points in every existing component beneath the destination root.
	destinationInfo, destinationExists, err = inspectDestination(dst, file.name)
	if err != nil {
		return fmt.Errorf("inspect destination: %w", err)
	}
	if destinationExists {
		if os.SameFile(sourceInfo, destinationInfo) {
			return fmt.Errorf("source and destination are the same file")
		}
		return fmt.Errorf("destination already exists")
	}

	out, err := dst.OpenFile(filepath.FromSlash(file.name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, sourceInfo.Mode().Perm())
	if err != nil {
		return fmt.Errorf("create destination exclusively: %w", err)
	}
	defer func() { err = errors.Join(err, out.Close()) }()

	if _, err := io.CopyN(out, contextReader{ctx: ctx, reader: in}, sourceInfo.Size()); err != nil {
		return fmt.Errorf("copy file contents: %w", err)
	}
	if err := out.Chmod(sourceInfo.Mode().Perm()); err != nil {
		return fmt.Errorf("preserve file mode: %w", err)
	}
	return nil
}

func inspectDestination(root *os.Root, name string) (os.FileInfo, bool, error) {
	info, err := safeInfo(root, name)
	if err == nil {
		return info, true, nil
	}
	if os.IsNotExist(err) {
		return nil, false, nil
	}
	return nil, false, err
}

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}
