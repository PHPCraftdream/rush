package toolcore

import (
	"bufio"
	"bytes"
	"cmp"
	"container/heap"
	"container/list"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/safety/permission"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/kit/fs/filepathext"
	"github.com/PHPCraftdream/rush/internal/kit/fs/fsext"
	"github.com/PHPCraftdream/rush/internal/kit/text/stringext"
)

const RegexCacheCapacity = 128

// RegexCache is a bounded LRU of compiled patterns. Invalid patterns are not
// retained; concurrent callers share one in-flight compilation instead.
type RegexCache struct {
	mu         sync.Mutex
	capacity   int
	entries    map[string]*list.Element
	lru        *list.List
	pending    map[string]*regexCompile
	generation uint64
}

type RegexCacheEntry struct {
	key string
	re  *regexp.Regexp
}

type regexCompile struct {
	done chan struct{}
	re   *regexp.Regexp
	err  error
}

// newRegexCache creates a cache using RegexCacheCapacity, or a requested
// capacity for deterministic tests. Capacity zero disables retention.
func newRegexCache(capacities ...int) *RegexCache {
	capacity := RegexCacheCapacity
	if len(capacities) > 0 {
		capacity = max(0, capacities[0])
	}
	return &RegexCache{
		capacity: capacity,
		entries:  make(map[string]*list.Element),
		lru:      list.New(),
		pending:  make(map[string]*regexCompile),
	}
}

// get retrieves a compiled regex from the cache or compiles and caches it.
func (rc *RegexCache) Get(pattern string) (*regexp.Regexp, error) {
	rc.mu.Lock()
	if element := rc.entries[pattern]; element != nil {
		rc.lru.MoveToFront(element)
		re := element.Value.(RegexCacheEntry).re
		rc.mu.Unlock()
		return re, nil
	}
	if pending := rc.pending[pattern]; pending != nil {
		rc.mu.Unlock()
		<-pending.done
		return pending.re, pending.err
	}
	pending := &regexCompile{done: make(chan struct{})}
	rc.pending[pattern] = pending
	generation := rc.generation
	rc.mu.Unlock()

	re, err := regexp.Compile(pattern)

	rc.mu.Lock()
	pending.re, pending.err = re, err
	delete(rc.pending, pattern)
	if err == nil && rc.capacity > 0 && generation == rc.generation {
		element := rc.lru.PushFront(RegexCacheEntry{key: pattern, re: re})
		rc.entries[pattern] = element
		for rc.lru.Len() > rc.capacity {
			element := rc.lru.Back()
			delete(rc.entries, element.Value.(RegexCacheEntry).key)
			rc.lru.Remove(element)
		}
	}
	close(pending.done)
	rc.mu.Unlock()
	return re, err
}

// SearchRegex returns a compiled regular expression for pattern from the bounded cache.
func SearchRegex(pattern string) (*regexp.Regexp, error) { return searchRegexCache.Get(pattern) }

// GlobRegex returns a compiled include regular expression from the bounded cache.
func GlobRegex(pattern string) (*regexp.Regexp, error) { return globRegexCache.Get(pattern) }

// ResetCache clears compiled regex caches. In-flight compilations complete for
// their current callers but are not inserted into a cache reset meanwhile.
func ResetCache() {
	searchRegexCache.reset()
	globRegexCache.reset()
}

func (rc *RegexCache) reset() {
	rc.mu.Lock()
	rc.entries = make(map[string]*list.Element)
	rc.lru.Init()
	rc.generation++
	rc.mu.Unlock()
}

// Global regex cache instances
var (
	searchRegexCache = newRegexCache()
	globRegexCache   = newRegexCache()
	// Pre-compiled regex for glob conversion (used frequently)
	globBraceRegex = regexp.MustCompile(`\{([^}]+)\}`)
)

type GrepParams struct {
	Pattern     string `json:"pattern" description:"The regex pattern to search for in file contents"`
	Path        string `json:"path,omitempty" description:"The directory to search in. Defaults to the current working directory."`
	Include     string `json:"include,omitempty" description:"File pattern to include in the search (e.g. \"*.js\", \"*.{ts,tsx}\")"`
	LiteralText bool   `json:"literal_text,omitempty" description:"If true, the pattern will be treated as literal text with special regex characters escaped. Default is false."`
}

type GrepMatch struct {
	Path     string
	ModTime  time.Time
	LineNum  int
	CharNum  int
	LineText string
	Seq      int64
}

type grepMatch struct {
	path     string
	modTime  time.Time
	lineNum  int
	charNum  int
	lineText string
	seq      int64
}

func newGrepMatch(path string, modTime time.Time, lineNum, charNum int, lineText string, seq int64) grepMatch {
	return grepMatch{path: path, modTime: modTime, lineNum: lineNum, charNum: charNum, lineText: lineText, seq: seq}
}

const ripgrepStatCacheCapacity = 128

type statCacheEntry struct {
	path string
	info os.FileInfo
}

// boundedStatCache keeps the one-stat-per-active-file optimization without
// retaining a path for every file in a high-cardinality rg stream.
type boundedStatCache struct {
	capacity int
	entries  map[string]*list.Element
	lru      *list.List
}

func newBoundedStatCache(capacity int) *boundedStatCache {
	return &boundedStatCache{
		capacity: max(0, capacity),
		entries:  make(map[string]*list.Element),
		lru:      list.New(),
	}
}

func (c *boundedStatCache) get(path string, stat func(string) (os.FileInfo, error)) (os.FileInfo, error) {
	if element := c.entries[path]; element != nil {
		c.lru.MoveToFront(element)
		return element.Value.(statCacheEntry).info, nil
	}
	info, err := stat(path)
	if err != nil {
		return nil, err
	}
	if c.capacity == 0 {
		return info, nil
	}
	element := c.lru.PushFront(statCacheEntry{path: path, info: info})
	c.entries[path] = element
	if c.lru.Len() > c.capacity {
		oldest := c.lru.Back()
		delete(c.entries, oldest.Value.(statCacheEntry).path)
		c.lru.Remove(oldest)
	}
	return info, nil
}

// boundedMatchHeap is a min-heap keyed by eviction priority: the root is the
// match that should be discarded FIRST when the heap is full — the one with
// the oldest modTime, and among ties the one inserted latest (largest seq).
// This retains the top-K newest matches while preserving line order within
// ties (same modTime), matching the previous sort.SliceStable behaviour.
type boundedMatchHeap []grepMatch

func (h boundedMatchHeap) Len() int { return len(h) }
func (h boundedMatchHeap) Less(i, j int) bool {
	if !h[i].modTime.Equal(h[j].modTime) {
		return h[i].modTime.Before(h[j].modTime) // older = more evictable
	}
	return h[i].seq > h[j].seq // same modTime: later line = more evictable
}
func (h boundedMatchHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *boundedMatchHeap) Push(x any)   { *h = append(*h, x.(grepMatch)) }
func (h *boundedMatchHeap) Pop() any {
	old := *h
	n := len(old)
	x := old[n-1]
	*h = old[:n-1]
	return x
}

// evictFirst reports whether a should be evicted before b (a is "less" in heap
// order — more evictable). Used to compare a candidate against the heap root.
func evictFirst(a, b grepMatch) bool {
	if !a.modTime.Equal(b.modTime) {
		return a.modTime.Before(b.modTime)
	}
	return a.seq > b.seq
}

type GrepResponseMetadata struct {
	NumberOfMatches int  `json:"number_of_matches"`
	Truncated       bool `json:"truncated"`
}

const (
	GrepToolName            = "grep"
	MaxGrepContentWidth     = 500
	maxRipgrepJSONLineBytes = 4 * 1024 * 1024
	MaxRipgrepJSONLineBytes = maxRipgrepJSONLineBytes
	// maxFallbackLineBytes bounds the bytes accumulated for a single source
	// line in the regex fallback scanner (fileMatches). A single pathological
	// line with no newline — a minified bundle, a base64 blob — would
	// otherwise be read in full by bufio.Reader.ReadString and force an
	// unbounded allocation. Lines longer than this are truncated and flagged.
	// Mirrors the 4 MiB cap already used by the ripgrep branch's scanner.
	maxFallbackLineBytes = 4 * 1024 * 1024
	MaxFallbackLineBytes = maxFallbackLineBytes
	// fallbackTruncateSuffix marks a line that exceeded maxFallbackLineBytes.
	fallbackTruncateSuffix = "...[truncated]"
	FallbackTruncateSuffix = fallbackTruncateSuffix
)

//go:embed grep.md.tpl
var grepDescriptionTmpl []byte

var grepDescriptionTpl = template.Must(
	template.New("grepDescription").
		Parse(string(grepDescriptionTmpl)),
)

type grepDescriptionData struct {
	MaxResults int
}

func grepDescription() string {
	return RenderTemplate(grepDescriptionTpl, grepDescriptionData{
		MaxResults: 100,
	})
}

// EscapeRegexPattern escapes special regex characters so they're treated as literal characters
func EscapeRegexPattern(pattern string) string {
	specialChars := []string{"\\", ".", "+", "*", "?", "(", ")", "[", "]", "{", "}", "^", "$", "|"}
	escaped := pattern

	for _, char := range specialChars {
		escaped = strings.ReplaceAll(escaped, char, "\\"+char)
	}

	return escaped
}

func NewGrepTool(workingDir string, config config.ToolGrep, permissionServices ...permission.Service) fantasy.AgentTool {
	var permissions permission.Service
	if len(permissionServices) > 0 {
		permissions = permissionServices[0]
	}
	return fantasy.NewAgentTool(
		GrepToolName,
		grepDescription(),
		func(ctx context.Context, params GrepParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			if params.Pattern == "" {
				return fantasy.NewTextErrorResponse("pattern is required"), nil
			}

			searchPattern := params.Pattern
			if params.LiteralText {
				searchPattern = EscapeRegexPattern(params.Pattern)
			}

			searchPath := filepathext.SmartJoin(workingDir, cmp.Or(params.Path, workingDir))
			anchor, allowed, err := AuthorizeWorkspaceRead(
				ctx,
				permissions,
				workingDir,
				searchPath,
				GrepToolName,
				"read",
				call.ID,
				params,
			)
			if err != nil {
				return fantasy.NewTextErrorResponse(fmt.Sprintf("error authorizing search path: %v", err)), nil
			}
			if !allowed {
				return NewPermissionDeniedResponse(), nil
			}
			defer anchor.Close()

			searchCtx, cancel := context.WithTimeout(ctx, config.GetTimeout())
			defer cancel()

			matches, truncated, note, err := SearchFilesFS(searchCtx, searchPattern, anchor.FS(), anchor.RootPath(), anchor.Path(), anchor.Path(), params.Include, 100)
			if err != nil {
				return fantasy.NewTextErrorResponse(fmt.Sprintf("error searching files: %v", err)), nil
			}

			var output strings.Builder
			if len(matches) == 0 {
				output.WriteString("No files found")
			} else {
				fmt.Fprintf(&output, "Found %d matches\n", len(matches))

				currentFile := ""
				for _, match := range matches {
					if currentFile != match.Path {
						if currentFile != "" {
							output.WriteString("\n")
						}
						currentFile = match.Path
						fmt.Fprintf(&output, "%s:\n", filepath.ToSlash(match.Path))
					}
					if match.LineNum > 0 {
						lineText := match.LineText
						if len(lineText) > MaxGrepContentWidth {
							lineText = stringext.Truncate(lineText, MaxGrepContentWidth) + "..."
						}
						if match.CharNum > 0 {
							fmt.Fprintf(&output, "  Line %d, Char %d: %s\n", match.LineNum, match.CharNum, lineText)
						} else {
							fmt.Fprintf(&output, "  Line %d: %s\n", match.LineNum, lineText)
						}
					} else {
						fmt.Fprintf(&output, "  %s\n", match.Path)
					}
				}

				if truncated {
					output.WriteString("\n(Results are truncated. Consider using a more specific path or pattern.)")
				}
			}
			if note != "" {
				output.WriteString("\n" + note)
			}

			return fantasy.WithResponseMetadata(
				fantasy.NewTextResponse(output.String()),
				GrepResponseMetadata{
					NumberOfMatches: len(matches),
					Truncated:       truncated,
				},
			), nil
		},
	)
}

func SearchFiles(ctx context.Context, pattern, rootPath, include string, limit int) ([]GrepMatch, bool, error) {
	matches, truncated, err := searchWithRipgrep(ctx, pattern, rootPath, include, limit)
	if err != nil {
		var outputErr *RipgrepJSONError
		if errors.As(err, &outputErr) {
			return nil, false, err
		}
		// If the operation was cancelled or the deadline expired — either the
		// ripgrep error says so, or the context is already done for any other
		// reason — do NOT fall back to the much heavier regex tree walk. The
		// caller has given up, and a full walk would just burn CPU/IO for a
		// result nobody wants.
		if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, false, err
		}
		matches, err = searchFilesWithRegex(ctx, pattern, rootPath, include)
		if err != nil {
			return nil, false, err
		}
		// Regex fallback path: sort + truncate as before.
		sort.SliceStable(matches, func(i, j int) bool {
			return matches[i].modTime.After(matches[j].modTime)
		})
		truncated = len(matches) > limit
		if truncated {
			matches = matches[:limit]
		}
	}
	return exportGrepMatches(matches), truncated, nil
}

func exportGrepMatches(matches []grepMatch) []GrepMatch {
	out := make([]GrepMatch, len(matches))
	for i, match := range matches {
		out[i] = GrepMatch{Path: match.path, ModTime: match.modTime, LineNum: match.lineNum, CharNum: match.charNum, LineText: match.lineText, Seq: match.seq}
	}
	return out
}

// SearchFilesFS performs the bounded fallback search through an anchored FS.
// Ripgrep cannot consume fs.FS, so rooted searches deliberately use this
// equivalent bounded walker instead of reopening a path by name.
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

	walker := fsext.NewFastGlobWalkerFSAt(root, start)
	h := &boundedMatchHeap{}
	capacity := limit
	if capacity < 1 {
		capacity = 1
	}
	var seq int64
	var totalMatches int64
	var visited int
	reason, err := fsext.WalkDirBounded(ctx, root, start, fsext.BoundedWalkOptions{Visited: &visited}, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if entry.IsDir() {
			if walker.ShouldSkipDir(path) {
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
			return nil
		}
		return nil
	})
	if err != nil {
		return nil, false, "", err
	}
	note := ""
	if reason == fsext.WalkStoppedEntries || reason == fsext.WalkStoppedTime {
		note = fsext.PartialNote(visited, fsext.BoundedWalkTimeout, filepath.ToSlash(start))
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
	return matches, totalMatches > int64(limit), note, nil
}

// regexWalkHookKey is a test-only context seam. Production callers never put
// a value under this key, so the walk remains allocation-free in normal use.
type regexWalkHookKey struct{}

func searchFilesWithRegex(ctx context.Context, pattern, rootPath, include string) ([]grepMatch, error) {
	matches := []grepMatch{}

	// Use cached regex compilation
	regex, err := searchRegexCache.Get(pattern)
	if err != nil {
		return nil, fmt.Errorf("invalid regex pattern: %w", err)
	}

	var includePattern *regexp.Regexp
	if include != "" {
		regexPattern := GlobToRegex(include)
		includePattern, err = globRegexCache.Get(regexPattern)
		if err != nil {
			return nil, fmt.Errorf("invalid include pattern: %w", err)
		}
	}

	// Create walker with gitignore and rushignore support
	walker := fsext.NewFastGlobWalker(rootPath)

	err = filepath.Walk(rootPath, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil // Skip errors
		}

		// Honour context cancellation before doing any per-file work.
		// Returning the context error aborts filepath.Walk and propagates to
		// the caller instead of grinding through the whole tree.
		if ctx.Err() != nil {
			return ctx.Err()
		}

		if info.IsDir() {
			// Check if directory should be skipped
			if walker.ShouldSkip(path) {
				return filepath.SkipDir
			}
			return nil // Continue into directory
		}

		// Use walker's shouldSkip method for files
		if walker.ShouldSkip(path) {
			return nil
		}

		// Skip hidden files (starting with a dot) to match ripgrep's default behavior
		base := filepath.Base(path)
		if base != "." && strings.HasPrefix(base, ".") {
			return nil
		}

		if includePattern != nil && !includePattern.MatchString(path) {
			return nil
		}

		if hook, ok := ctx.Value(regexWalkHookKey{}).(func(string)); ok {
			hook(path)
			if ctx.Err() != nil {
				return ctx.Err()
			}
		}

		stopWalk := false
		walkErr := fileMatches(ctx, path, regex, func(lm lineMatch) bool {
			matches = append(matches, newGrepMatch(path, info.ModTime(), lm.lineNum, lm.charNum, lm.lineText, int64(len(matches)+1)))
			if len(matches) >= 200 {
				stopWalk = true
				return false
			}
			return true
		})
		if walkErr != nil {
			// Propagate cancellation so the whole walk aborts immediately;
			// other read errors just skip the file (previous behaviour).
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return nil // Skip files we can't read.
		}
		if stopWalk {
			return filepath.SkipAll
		}

		return nil
	})
	if err != nil {
		// filepath.Walk may return a context error returned by the callback
		// above; surface it directly.
		return nil, err
	}

	return matches, nil
}

// lineMatch is a single matching line within a file: its 1-based line
// number, the 1-based column of the first match on that line, and the
// line text (with the trailing newline stripped).
type lineMatch struct {
	lineNum  int
	charNum  int
	lineText string
}

// fileMatches calls onMatch for every line in filePath that matches pattern.
// Like ripgrep, it reports one entry per matching line (using the first match
// on the line for the column) instead of stopping at the first match in the
// file. If onMatch returns false, scanning stops immediately — the caller can
// bail out as soon as it has enough matches without reading the entire file.
// Lines longer than maxFallbackLineBytes are truncated and flagged rather than
// forcing an unbounded allocation. The context is honoured periodically so a
// cancelled caller does not wait for a huge file to finish scanning.
func fileMatches(ctx context.Context, filePath string, pattern *regexp.Regexp, onMatch func(lineMatch) bool) error {
	if pattern == nil {
		return nil
	}
	// Only search text files.
	if !IsTextFile(filePath) {
		return nil
	}

	file, err := os.Open(filePath)
	if err != nil {
		return err
	}
	defer file.Close()

	reader := bufio.NewReader(file)
	var lineBuf bytes.Buffer
	lineNum := 0
	for {
		truncated, rerr := ReadBoundedLine(ctx, reader, &lineBuf, maxFallbackLineBytes)
		lineNum++

		// A non-EOF error (e.g. context cancellation surfaced mid-line by
		// readBoundedLine's in-line cadence, or a real I/O error) means buf
		// holds a partial, not-fully-read line: matching against it could
		// report a spurious/truncated hit to onMatch right before the error
		// is returned. Only io.EOF is a legitimate "line complete" case for a
		// final line with no trailing '\n' — that one must still be matched.
		if rerr != nil && rerr != io.EOF {
			return rerr
		}

		// If the file ends exactly at a '\n' (the common case), the previous
		// iteration already consumed and matched that final line; this
		// iteration's read hits io.EOF immediately with an empty lineBuf —
		// there is no line N+1. Without this check, a pattern that matches
		// the empty string (e.g. "a*", "^$", ".*") would fire onMatch for a
		// phantom line past the real end of file. This is distinct from the
		// #147 fix above: that one keeps io.EOF matchable for a genuine
		// final line with NO trailing '\n' (lineBuf non-empty); this one
		// only short-circuits when EOF arrives with nothing accumulated.
		if rerr == io.EOF && lineBuf.Len() == 0 {
			break
		}

		line := lineBuf.String()
		line = strings.TrimSuffix(line, "\r")
		if loc := pattern.FindStringIndex(line); loc != nil {
			lineText := line
			if truncated {
				lineText = line + fallbackTruncateSuffix
			}
			if !onMatch(lineMatch{
				lineNum:  lineNum,
				charNum:  loc[0] + 1,
				lineText: lineText,
			}) {
				return nil
			}
		}

		if rerr == io.EOF {
			break
		}

		// Honour cancellation mid-file (e.g. a single huge file). Checking on
		// every line adds overhead on files with many short lines, so check on
		// a fixed cadence.
		if lineNum%1024 == 0 && ctx.Err() != nil {
			return ctx.Err()
		}
	}

	return nil
}

func fileMatchesFS(ctx context.Context, fsys fs.FS, path string, pattern *regexp.Regexp, onMatch func(lineMatch) bool) error {
	if pattern == nil {
		return nil
	}
	file, err := fsys.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()

	prefix := make([]byte, 512)
	n, err := file.Read(prefix)
	if err != nil && err != io.EOF {
		return err
	}
	contentType := http.DetectContentType(prefix[:n])
	if !(strings.HasPrefix(contentType, "text/") || contentType == "application/json" || contentType == "application/xml" || contentType == "application/javascript" || contentType == "application/x-sh") {
		return nil
	}
	reader := io.MultiReader(bytes.NewReader(prefix[:n]), file)
	if seeker, ok := file.(io.Seeker); ok {
		if _, err := seeker.Seek(0, io.SeekStart); err != nil {
			return err
		}
		reader = file
	}
	return fileMatchesReader(ctx, reader, pattern, onMatch)
}

func fileMatchesReader(ctx context.Context, source io.Reader, pattern *regexp.Regexp, onMatch func(lineMatch) bool) error {
	reader := bufio.NewReader(source)
	var lineBuf bytes.Buffer
	lineNum := 0
	for {
		truncated, rerr := ReadBoundedLine(ctx, reader, &lineBuf, maxFallbackLineBytes)
		lineNum++
		if rerr != nil && rerr != io.EOF {
			return rerr
		}
		if rerr == io.EOF && lineBuf.Len() == 0 {
			break
		}
		line := strings.TrimSuffix(lineBuf.String(), "\r")
		if loc := pattern.FindStringIndex(line); loc != nil {
			lineText := line
			if truncated {
				lineText += fallbackTruncateSuffix
			}
			if !onMatch(lineMatch{lineNum: lineNum, charNum: loc[0] + 1, lineText: lineText}) {
				return nil
			}
		}
		if rerr == io.EOF {
			break
		}
		if lineNum%1024 == 0 && ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return nil
}

// readBoundedLine reads a single line (up to and including the next '\n', or
// until the underlying reader is exhausted) from r into buf, resetting buf
// first. It accumulates at most maxLen bytes of the line into buf; any bytes
// beyond maxLen are read and discarded so a single pathological line with no
// newline cannot force an unbounded allocation. The trailing '\n' is consumed
// but not stored; a preceding '\r' (CRLF) is left in buf for the caller to
// trim. Returns io.EOF when the reader is exhausted. If the line was longer
// than maxLen, truncated is true.
//
// The context is honoured every cancellationCheckBytes so a cancelled caller
// does not wait for a single pathological line (no newline, many MiB) to be
// read in full before the per-line cancellation check in fileMatches fires: a
// single line means that check never runs, so without this in-line cadence a
// huge line would keep this byte loop (and the caller) alive long past the
// deadline. The maxLen cap bounds memory; this cadence bounds latency.
func ReadBoundedLine(ctx context.Context, r *bufio.Reader, buf *bytes.Buffer, maxLen int) (truncated bool, err error) {
	buf.Reset()
	const cancellationCheckBytes = 64 * 1024
	var read int64
	for {
		b, rerr := r.ReadByte()
		if rerr != nil {
			return truncated, rerr
		}
		read++
		if b == '\n' {
			return truncated, nil
		}
		if buf.Len() < maxLen {
			buf.WriteByte(b)
		} else {
			truncated = true
		}
		if read%cancellationCheckBytes == 0 && ctx.Err() != nil {
			return truncated, ctx.Err()
		}
	}
}

// isTextFile checks if a file is a text file by examining its MIME type.
func IsTextFile(filePath string) bool {
	file, err := os.Open(filePath)
	if err != nil {
		return false
	}
	defer file.Close()

	// Read first 512 bytes for MIME type detection.
	buffer := make([]byte, 512)
	n, err := file.Read(buffer)
	if err != nil && err != io.EOF {
		return false
	}

	// Detect content type.
	contentType := http.DetectContentType(buffer[:n])

	// Check if it's a text MIME type.
	return strings.HasPrefix(contentType, "text/") ||
		contentType == "application/json" ||
		contentType == "application/xml" ||
		contentType == "application/javascript" ||
		contentType == "application/x-sh"
}

func GlobToRegex(glob string) string {
	regexPattern := strings.ReplaceAll(glob, ".", "\\.")
	regexPattern = strings.ReplaceAll(regexPattern, "*", ".*")
	regexPattern = strings.ReplaceAll(regexPattern, "?", ".")

	// Use pre-compiled regex instead of compiling each time
	regexPattern = globBraceRegex.ReplaceAllStringFunc(regexPattern, func(match string) string {
		inner := match[1 : len(match)-1]
		return "(" + strings.ReplaceAll(inner, ",", "|") + ")"
	})

	return regexPattern
}
