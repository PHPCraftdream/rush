package lanecopy

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	cfgmodel "github.com/PHPCraftdream/rush/internal/config/model"
	"github.com/PHPCraftdream/rush/internal/kit/sys/gitcmd"
)

const (
	maxPlannedFiles = 200
	maxPlannedBytes = int64(50 << 20)
)

// plan selects safe, untracked regular files in src that match patterns and
// do not already exist in dst. It performs all selection and limit checks
// before Apply starts copying files.
func plan(ctx context.Context, src, dst *os.Root, patterns []string, stderr io.Writer) ([]entry, error) {
	compiled := make([][]string, len(patterns))
	for i, pattern := range patterns {
		if err := validate(pattern); err != nil {
			return nil, fmt.Errorf("invalid pattern %q: %w", pattern, err)
		}
		compiled[i] = strings.Split(pattern, "/")
	}

	srcTracked, err := gitCachedFiles(ctx, src)
	if err != nil {
		return nil, fmt.Errorf("list cached source files: %w", err)
	}
	dstTracked, err := gitCachedFiles(ctx, dst)
	if err != nil {
		return nil, fmt.Errorf("list cached destination files: %w", err)
	}

	matched := make([]bool, len(patterns))
	selected := make(map[string]os.FileInfo)
	warnedSecrets := make(map[string]bool)
	var total int64
	var skipped int
	var walk func(string) error
	walk = func(dir string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		r, err := src.Open(filepath.FromSlash(dir))
		if err != nil {
			return fmt.Errorf("open source directory %q: %w", dir, err)
		}
		children, readErr := r.ReadDir(-1)
		closeErr := r.Close()
		if readErr != nil {
			return fmt.Errorf("read source directory %q: %w", dir, readErr)
		}
		if closeErr != nil {
			return fmt.Errorf("close source directory %q: %w", dir, closeErr)
		}

		for _, child := range children {
			if err := ctx.Err(); err != nil {
				return err
			}
			rel := child.Name()
			if dir != "." {
				rel = dir + "/" + rel
			}
			// Reserved metadata is never considered, even for broad patterns.
			if cfgmodel.IsReservedWorktreeCopyPath(rel) {
				continue
			}
			components := strings.Split(rel, "/")
			// Prune irrelevant subtrees before validating or inspecting their
			// contents, so unrelated paths cannot make planning fail.
			if !couldMatch(compiled, components) {
				continue
			}
			info, err := child.Info()
			if err != nil {
				return fmt.Errorf("inspect source path %q: %w", rel, err)
			}
			if isLinkOrReparse(info) {
				if exactlyListedPathOrDescendant(patterns, rel) {
					return fmt.Errorf("exact pattern traverses link or reparse point %q", rel)
				}
				skipped++
				continue
			}
			// No pattern can list a name that is not portable, so it is only skipped.
			if (!info.IsDir() && !info.Mode().IsRegular()) || cfgmodel.ValidateWorktreeCopyPath(rel) != nil {
				skipped++
				continue
			}
			isMatch := matchesPathOrAncestor(compiled, components)
			if info.IsDir() {
				_, err := src.Lstat(filepath.Join(filepath.FromSlash(rel), ".git"))
				if err != nil && !os.IsNotExist(err) {
					return fmt.Errorf("inspect nested repository marker under %q: %w", rel, err)
				}
				if err == nil {
					continue
				}
				if err := walk(rel); err != nil {
					return err
				}
				continue
			}
			if !isMatch || !info.Mode().IsRegular() {
				continue
			}
			for i, pattern := range compiled {
				if matchesPathOrAncestor([][]string{pattern}, components) {
					matched[i] = true
				}
			}
			if secret(rel) && !exactlyListed(patterns, rel) {
				if !warnedSecrets[rel] {
					warnedSecrets[rel] = true
					if err := writeWarning(stderr, "skipping secret file %q; list it explicitly to include", rel); err != nil {
						return err
					}
				}
				continue
			}
			if _, tracked := srcTracked[rel]; tracked {
				continue
			}
			if _, tracked := dstTracked[rel]; tracked {
				continue
			}
			if _, exists, err := inspectDestination(dst, rel); err != nil {
				return fmt.Errorf("inspect destination path %q: %w", rel, err)
			} else if exists {
				continue
			}
			if _, exists := selected[rel]; exists {
				continue
			}
			if len(selected) >= maxPlannedFiles {
				return fmt.Errorf("copy plan exceeds %d files", maxPlannedFiles)
			}
			if info.Size() < 0 || info.Size() > maxPlannedBytes-total {
				return fmt.Errorf("copy plan exceeds 50 MB aggregate limit")
			}
			total += info.Size()
			selected[rel] = info
		}
		return nil
	}

	if err := walk("."); err != nil {
		return nil, err
	}
	if skipped > 0 {
		if err := writeWarning(stderr, "skipped %d link(s), special file(s) or name(s) that are not portable", skipped); err != nil {
			return nil, err
		}
	}
	for i, didMatch := range matched {
		if !didMatch {
			if err := writeWarning(stderr, "no files matched pattern %q", patterns[i]); err != nil {
				return nil, err
			}
		}
	}

	names := make([]string, 0, len(selected))
	for name := range selected {
		names = append(names, name)
	}
	sort.Strings(names)
	planned := make([]entry, 0, len(names))
	for _, name := range names {
		planned = append(planned, entry{name: name, info: selected[name]})
	}
	return planned, nil
}

func gitCachedFiles(ctx context.Context, root *os.Root) (map[string]struct{}, error) {
	output, err := gitcmd.Bytes(ctx, root.Name(), "ls-files", "-z", "--cached")
	if err != nil {
		return nil, err
	}
	files := make(map[string]struct{})
	for _, name := range bytes.Split(output, []byte{0}) {
		if len(name) != 0 {
			files[string(name)] = struct{}{}
		}
	}
	return files, nil
}

func matchesPathOrAncestor(patterns [][]string, candidate []string) bool {
	for _, pattern := range patterns {
		states := patternStates(pattern)
		if states[len(pattern)] {
			return true
		}
		for _, component := range candidate {
			states = advancePattern(pattern, states, component)
			if states[len(pattern)] {
				return true
			}
		}
	}
	return false
}

// couldMatch reports whether candidate is a prefix of at least one path
// matching a pattern. The NFA keeps matching linear in path and pattern size,
// including patterns with repeated ** components.
func couldMatch(patterns [][]string, candidate []string) bool {
	for _, pattern := range patterns {
		states := patternStates(pattern)
		for _, component := range candidate {
			states = advancePattern(pattern, states, component)
		}
		for _, active := range states {
			if active {
				return true
			}
		}
	}
	return false
}

func patternStates(pattern []string) []bool {
	states := make([]bool, len(pattern)+1)
	states[0] = true
	return closePatternStates(pattern, states)
}

func closePatternStates(pattern []string, states []bool) []bool {
	for i := 0; i < len(pattern); i++ {
		if states[i] && pattern[i] == "**" {
			states[i+1] = true
		}
	}
	return states
}

func advancePattern(pattern []string, states []bool, component string) []bool {
	next := make([]bool, len(pattern)+1)
	for i, active := range states {
		if !active {
			continue
		}
		if i == len(pattern) {
			next[i] = true
			continue
		}
		if pattern[i] == "**" {
			next[i] = true
			continue
		}
		matched, err := path.Match(pattern[i], component)
		if err == nil && matched {
			next[i+1] = true
		}
	}
	return closePatternStates(pattern, next)
}

func exactlyListedPathOrDescendant(patterns []string, name string) bool {
	for _, pattern := range patterns {
		if !strings.ContainsAny(pattern, "*?[") && (pattern == name || strings.HasPrefix(pattern, name+"/")) {
			return true
		}
	}
	return false
}

func exactlyListed(patterns []string, name string) bool {
	for _, pattern := range patterns {
		if !strings.ContainsAny(pattern, "*?[") && pattern == name {
			return true
		}
	}
	return false
}

func writeWarning(w io.Writer, format string, args ...any) error {
	if w == nil {
		return nil
	}
	if _, err := fmt.Fprintf(w, "warning: "+format+"\n", args...); err != nil {
		return fmt.Errorf("write warning: %w", err)
	}
	return nil
}
