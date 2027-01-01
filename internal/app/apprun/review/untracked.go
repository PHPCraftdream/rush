// Fingerprints of untracked and dirty tracked files: a path counts as changed
// only if it appeared, changed or disappeared between the two snapshots.

package review

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/PHPCraftdream/rush/internal/kit/fs/writescope"
)

const (
	// untrackedFileHashMax is the largest untracked file whose content is hashed.
	untrackedFileHashMax = 64 << 20
	// untrackedTotalHashMax bounds the bytes hashed per snapshot. Past either
	// bound a file is compared by mode, size and mtime.
	untrackedTotalHashMax = 256 << 20
)

// UntrackedPrint identifies one untracked file at snapshot time.
type UntrackedPrint struct {
	Stat    string // mode, size, mtime
	Content string // mode, size, hash; empty when over a bound
}

// same is false whenever equality cannot be established: a directory (nested
// repository) or an unreadable file is reported, not hidden.
func (p UntrackedPrint) same(q UntrackedPrint) bool {
	a, b := p.Stat, q.Stat
	if p.Content != "" && q.Content != "" {
		a, b = p.Content, q.Content
	}
	return a == b && a != "dir:" && !strings.HasSuffix(a, "unreadable")
}

func untrackedPrintOf(full string, hash bool) UntrackedPrint {
	print := UntrackedPrint{Stat: writescope.FileFingerprint(full, -1)}
	if hash {
		print.Content = writescope.FileFingerprint(full, untrackedFileHashMax)
	}
	return print
}

// readUntracked lists every untracked, not ignored file of the repository,
// keyed by repo-root-relative path. A nil map means the list is unknown.
func readUntracked(ctx context.Context, dir string) (string, map[string]UntrackedPrint) {
	top, err := EvidenceGit(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", nil
	}
	root := strings.TrimRight(top, "\r\n")
	// Unlike status, ls-files does not collapse an untracked directory.
	out, err := EvidenceGit(ctx, dir, "ls-files", "-z", "--others", "--exclude-standard", "--full-name", "--", ":/")
	if err != nil {
		return "", nil
	}
	return root, printFiles(root, strings.Split(out, "\x00"))
}

func printFiles(root string, paths []string) map[string]UntrackedPrint {
	files := make(map[string]UntrackedPrint)
	budget := int64(untrackedTotalHashMax)
	for _, path := range paths {
		if path == "" {
			continue
		}
		full := filepath.Join(root, filepath.FromSlash(path))
		var size int64
		if info, err := os.Lstat(full); err == nil && info.Mode().IsRegular() {
			size = info.Size()
		}
		hash := size <= untrackedFileHashMax && size <= budget
		if hash {
			budget -= size
		}
		files[path] = untrackedPrintOf(full, hash)
	}
	return files
}

// readTracked fingerprints the tracked files that status lists as dirty.
func readTracked(root string, status map[string]string) map[string]UntrackedPrint {
	if root == "" {
		return nil
	}
	var paths []string
	for path, xy := range status {
		if xy != "??" {
			paths = append(paths, path)
		}
	}
	slices.Sort(paths) // the same files fall under the budget in both snapshots
	return printFiles(root, paths)
}

// trackedSame compares a file that was dirty before the run. A submodule has no
// content to compare: its status and numstat decide alone.
func trackedSame(before, after GitSnapshot, path string) bool {
	was, now := before.Tracked[path], after.Tracked[path]
	return was.same(now) && was.Stat != "" || was.Stat == "dir:" && now.Stat == "dir:"
}

// untrackedKnown reports whether both snapshots listed their untracked files.
func untrackedKnown(before, after GitSnapshot) bool {
	return before.Untracked != nil && after.Untracked != nil
}

// changedUntracked calls add for every untracked path that appeared, changed or
// disappeared. A path that left the set (staged, committed, ignored) is compared
// with what is on disk now.
func changedUntracked(before, after GitSnapshot, add func(string)) {
	for path, now := range after.Untracked {
		if was, ok := before.Untracked[path]; !ok || !was.same(now) {
			add(path)
		}
	}
	for path, was := range before.Untracked {
		if _, still := after.Untracked[path]; still {
			continue
		}
		full := filepath.Join(after.Root, filepath.FromSlash(path))
		if !was.same(untrackedPrintOf(full, was.Content != "")) {
			add(path)
		}
	}
}
