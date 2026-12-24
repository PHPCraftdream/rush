package toolcore

import (
	"container/heap"
	"context"
	"fmt"
	"io/fs"
	pathpkg "path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/PHPCraftdream/rush/internal/kit/fs/fsext"
)

// SearchFilesFS performs the bounded fallback search through an anchored FS.
// Ripgrep cannot consume fs.FS, so rooted searches deliberately use this
// equivalent bounded walker instead of reopening a path by name. When ctx ends
// mid-walk, the matches collected so far are returned along with ctx's error.
func SearchFilesFS(ctx context.Context, pattern string, root fs.FS, start, displayRoot, anchorPath string, include string, limit int) ([]GrepMatch, bool, string, error) {
	internalMatches, truncated, note, err := searchFilesFS(ctx, pattern, root, start, displayRoot, anchorPath, include, limit)
	return exportGrepMatches(internalMatches), truncated, note, err
}

func searchFilesFS(ctx context.Context, pattern string, root fs.FS, start, displayRoot, anchorPath string, include string, limit int) ([]grepMatch, bool, string, error) {
	regex, err := searchRegexCache.Get(pattern)
	if err != nil {
		return nil, false, "", fmt.Errorf("invalid regex pattern: %w", err)
	}
	var includePattern *regexp.Regexp
	if include != "" {
		includePattern, err = globRegexCache.Get(GlobToRegex(include))
		if err != nil {
			return nil, false, "", fmt.Errorf("invalid include pattern: %w", err)
		}
	}

	walker := newGrepWalker(root, start)
	h := &boundedMatchHeap{}
	capacity := limit
	if capacity < 1 {
		capacity = 1
	}
	var seq int64
	var totalMatches int64
	var visited, unreadable int
	reason, err := fsext.WalkDirBounded(ctx, root, start, fsext.BoundedWalkOptions{Visited: &visited}, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			unreadable++
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if entry.IsDir() {
			// Like ripgrep: no hidden directories unless asked for by path.
			hidden := path != start && strings.HasPrefix(entry.Name(), ".")
			if hidden || walker.ShouldSkipDir(path) {
				return fs.SkipDir
			}
			return nil
		}
		if walker.ShouldSkip(path) || fsext.SkipHidden(path) {
			return nil
		}
		relPath := path
		if start != "." {
			relPath, _ = filepath.Rel(start, path)
		}
		if includePattern != nil && !includePattern.MatchString(filepath.ToSlash(relPath)) {
			return nil
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			unreadable++
			return nil
		}
		displayPath := filepath.Join(displayRoot, filepath.FromSlash(path))
		if path == start {
			displayPath = anchorPath
		} else if start != "." {
			displayPath = filepath.Join(displayRoot, filepath.FromSlash(relPath))
		}
		if hook, ok := ctx.Value(regexWalkHookKey{}).(func(string)); ok {
			hook(displayPath)
			if ctx.Err() != nil {
				return ctx.Err()
			}
		}
		matchErr := fileMatchesFS(ctx, root, path, regex, func(lm lineMatch) bool {
			seq++
			totalMatches++
			candidate := newGrepMatch(displayPath, info.ModTime(), lm.lineNum, lm.charNum, lm.lineText, seq)
			if h.Len() < capacity {
				heap.Push(h, candidate)
			} else if !evictFirst(candidate, (*h)[0]) {
				(*h)[0] = candidate
				heap.Fix(h, 0)
			}
			return true
		})
		if matchErr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// A link or a pipe is not a file ripgrep would search either.
			if entry.Type().IsRegular() {
				unreadable++
			}
		}
		return nil
	})
	if err != nil && ctx.Err() == nil {
		return nil, false, "", err
	}
	note := ""
	if reason == fsext.WalkStoppedEntries || reason == fsext.WalkStoppedTime {
		note = fsext.PartialNote(visited, fsext.BoundedWalkTimeout, filepath.ToSlash(start))
	}
	if unreadable > 0 {
		skipped := fmt.Sprintf("(%d files or directories could not be read and were skipped)", unreadable)
		note = strings.TrimPrefix(note+"\n"+skipped, "\n")
	}
	matches := []grepMatch(*h)
	sort.SliceStable(matches, func(i, j int) bool {
		if !matches[i].modTime.Equal(matches[j].modTime) {
			return matches[i].modTime.After(matches[j].modTime)
		}
		return matches[i].seq < matches[j].seq
	})
	if limit < 1 {
		matches = nil
	}
	return matches, totalMatches > int64(limit), note, err
}

// newGrepWalker applies the ignore files above start, as ripgrep does. A start
// inside an ignored directory was asked for by name, so rules begin at the
// deepest ignored directory on the way to it.
func newGrepWalker(root fs.FS, start string) *fsext.FastGlobWalker {
	walker := fsext.NewFastGlobWalkerFSAt(root, ".")
	if start == "." {
		return walker
	}
	prefix := ""
	for _, segment := range strings.Split(start, "/") {
		prefix = pathpkg.Join(prefix, segment)
		if walker.ShouldSkipDir(prefix) {
			walker = fsext.NewFastGlobWalkerFSAt(root, prefix)
		}
	}
	return walker
}

func grepTimeoutNote(limit time.Duration) string {
	return fmt.Sprintf("(search hit the %s time limit: results are incomplete. Narrow it with a more specific path, or an include filter such as \"*.go\".)", limit)
}

// regexWalkHookKey is a test-only context seam. Production callers never put
// a value under this key, so the walk remains allocation-free in normal use.
type regexWalkHookKey struct{}
