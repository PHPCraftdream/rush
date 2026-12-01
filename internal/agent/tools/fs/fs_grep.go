package fs

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/safety/permission"
	"github.com/PHPCraftdream/rush/internal/agent/tools/toolcore"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/kit/fs/fsext"
	"github.com/PHPCraftdream/rush/internal/kit/text/stringext"
)

const FSFindToolName = "fs_find"

// FSFindMaxResults caps the matches one fs_find item may report. Keep
// in step with glob.go's own literal 100.
const FSFindMaxResults = 100

//go:embed templates/fs_find.md.tpl
var fsFindDescriptionTmpl []byte

var fsFindDescriptionTpl = template.Must(
	template.New("fsFindDescription").
		Parse(string(fsFindDescriptionTmpl)),
)

type fsFindDescriptionData struct {
	MaxResults int
}

func fsFindDescription() string {
	return toolcore.RenderTemplate(fsFindDescriptionTpl, fsFindDescriptionData{
		MaxResults: FSFindMaxResults,
	})
}

type FSFindItem struct {
	Pattern string `json:"pattern" description:"The glob pattern to match files against"`
	Path    string `json:"path,omitempty" description:"Directory to search in, absolute or relative to the working directory (defaults to the deepest folder-scope root that grants find)"`
}

type FSFindParams struct {
	Items []FSFindItem `json:"items" description:"Searches to run. Each item is scope-checked and reported independently (max 50 per call)"`
}

// NewFSFindTool builds the scoped, batch-capable file-name search tool.
// The zero FolderScope denies everything, which is the safe default.
func NewFSFindTool(scope permission.FolderScope, workingDir string, disk DiskProvider) fantasy.AgentTool {
	disk = DiskOrOS(disk)
	return fantasy.NewAgentTool(
		FSFindToolName,
		fsFindDescription(),
		func(ctx context.Context, params FSFindParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			items := make([]FSFindItem, len(params.Items))
			copy(items, params.Items)
			for i := range items {
				if items[i].Path == "" {
					if root, ok := FSDefaultScopeRoot(scope, permission.FileOpFind); ok {
						items[i].Path = root
					}
				}
			}

			return RunFSBatch(ctx, FSBatch[FSFindItem]{
				Tool: FSFindToolName, WorkingDir: workingDir, Scope: scope, Items: items, Disk: disk,
				PathOf:    func(item FSFindItem) string { return item.Path },
				Preflight: fsFindPreflight,
				Execute:   fsFindExecute(scope, workingDir, disk),
			})
		},
	)
}

// fsFindPreflight validates each item structurally; the pattern is the
// only required field, the path is resolved and scope-checked by the
// runner itself.
func fsFindPreflight(_ context.Context, item FSFindItem, _ int, _ string) (permission.FileOp, error) {
	if strings.TrimSpace(item.Pattern) == "" {
		return "", fmt.Errorf("pattern is required")
	}
	return permission.FileOpFind, nil
}

// fsFindExecute searches one group of items sharing a resolved
// directory, reporting one outcome per item in order.
func fsFindExecute(scope permission.FolderScope, workingDir string, disk DiskProvider) FSExecuteFunc[FSFindItem] {
	return func(ctx context.Context, group FSBatchGroup[FSFindItem]) ([]FSItemOutcome, error) {
		outcomes := make([]FSItemOutcome, len(group.Items))
		for i, member := range group.Items {
			block, err := FSFindOne(ctx, disk, scope, workingDir, group.Path, member.Item)
			if err != nil {
				outcomes[i] = FSItemOutcome{Status: FSStatusFailed, Error: err.Error()}
				continue
			}
			outcomes[i] = FSItemOutcome{Status: FSStatusOK, Block: block}
		}
		return outcomes, nil
	}
}

// FSFindOne searches one directory by pattern with policy filtering:
// disk.Find applies no scope policy, so every result path is re-checked
// and denied results are dropped before rendering.
//
// FindResult.Paths are documented as absolute matches, not canonical ones
// (fs_provider.go): a custom provider, or a future OSDisk change, may
// return an alias-spelled path (e.g. a followed directory symlink) whose
// canonical target sits under a symlink-canonicalized deny carve-out
// (fs_scope.go's CanonicalizeFolderScopeSpec). Checking the lexical
// spelling directly would let such a result dodge the carve-out — the
// same namespace-mismatch class R5-2 closed for directly REQUESTED paths,
// and R6-2 (P1 security review finding) found reopened here for RESULT
// paths, mirroring fs_list's FSListOne. Each result is therefore
// re-resolved through ResolveScopedPath before Check ever sees it; an
// unresolvable result is dropped, never rendered, exactly like a denied
// one. The rendered output still shows the result's original,
// provider-returned spelling — the model needs the name it would
// actually use to reach the file again.
func FSFindOne(ctx context.Context, disk DiskProvider, scope permission.FolderScope, workingDir, searchPath string, item FSFindItem) (string, error) {
	findResult, err := disk.Find(ctx, FindRequest{Pattern: item.Pattern, Dir: searchPath, Limit: FSFindMaxResults})
	if err != nil {
		return "", fmt.Errorf("error finding files: %w", err)
	}
	files, truncated := findResult.Paths, findResult.Truncated

	// Policy filter: GlobFiles applies no scope policy, so every result
	// path must be resolved and re-checked, and denied or unresolvable
	// results are dropped. The RESOLVED path (not the possibly
	// alias-spelled result path) is what Check sees — see FSFindOne's
	// doc comment for why. The rendered path stays the original spelling.
	dropped := 0
	kept := make([]string, 0, len(files))
	resolvedCache := make(map[string]string, len(files))
	for _, f := range files {
		resolved, ok := resolvedCache[f]
		if !ok {
			var err error
			resolved, err = ResolveScopedPath(ctx, disk, workingDir, f)
			if err != nil {
				resolvedCache[f] = ""
				dropped++
				continue
			}
			resolvedCache[f] = resolved
		}
		if resolved == "" {
			dropped++
			continue
		}
		if scope.Check(resolved, permission.FileOpFind) != nil {
			dropped++
			continue
		}
		kept = append(kept, f)
	}
	normalizeFilePaths(kept)

	var b strings.Builder
	if len(kept) == 0 {
		b.WriteString("No files found")
	} else {
		b.WriteString(strings.Join(kept, "\n"))
	}
	if truncated {
		b.WriteString("\n\n(Results are truncated. Consider using a more specific path or pattern.)")
	}
	if dropped > 0 {
		fmt.Fprintf(&b, "\n\n(%d results hidden by the folder scope)", dropped)
	}
	return b.String(), nil
}

// fs_grep is the scoped, batch-capable counterpart of grep with a
// context radius: every hit comes back as one numbered block containing
// up to ContextLines lines on each side of the hit, with overlapping or
// adjacent windows in the same file merged into a single block.
//
// Two search engines, mirroring grep.go:
//
//   - ripgrep, invoked with -C N. rg --json then emits "type":"context"
//     messages with the same data shape as "match" messages; both are
//     collected (one parser, shared below) and windows are rebuilt from
//     the hit line numbers at render time.
//   - a regex fallback tree walk, used when ripgrep is unavailable
//     (toolcore.GetRg returns "" under testing.Testing, so `go test` always runs
//     this path). The per-file scanner keeps a ring buffer of the last
//     ContextLines lines for before-context and a read-ahead counter
//     that records the ContextLines lines following each hit.
//
// Every rendered match path is resolved and checked against the folder
// scope with FileOpGrep — the batch runner only checked the item's ROOT,
// and matches can sit under deny-carved subtrees below it — so
// out-of-scope matches are dropped, never rendered.

const FSGrepToolName = "fs_grep"

//go:embed templates/fs_grep.md
var fsGrepDescription string

// FSGrepItem is one search inside an fs_grep batch. Path is the
// directory searched recursively; empty means the tool's working
// directory. ContextLines is the radius: lines shown on EACH side of a
// hit (0 = hit line only), capped at FSBatchMaxContextLines.
type FSGrepItem struct {
	Pattern      string `json:"pattern" description:"The regex pattern to search for in file contents"`
	Path         string `json:"path,omitempty" description:"The directory to search in. Defaults to the working directory."`
	Include      string `json:"include,omitempty" description:"File pattern to include in the search (e.g. \"*.js\", \"*.{ts,tsx}\")"`
	LiteralText  bool   `json:"literal_text,omitempty" description:"If true, the pattern is treated as literal text with special regex characters escaped. Default is false."`
	ContextLines int    `json:"context_lines,omitempty" description:"Lines of context to show on each side of every hit (0-50, default 0). Overlapping windows are merged."`
}

// FSGrepParams is the tool's decoded input.
type FSGrepParams struct {
	Items []FSGrepItem `json:"items" description:"The searches to run in this batch"`
}

// NewFSGrepTool builds the scoped fs_grep tool. The scope is checked
// twice: once per item root by the batch runner's preflight, and once
// per match path here — a root check cannot vouch for paths found
// underneath it.
func NewFSGrepTool(workingDir string, scope permission.FolderScope, grepConfig config.ToolGrep, disk DiskProvider) fantasy.AgentTool {
	disk = DiskOrOS(disk)
	return fantasy.NewAgentTool(
		FSGrepToolName,
		fsGrepDescription,
		func(ctx context.Context, params FSGrepParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			return RunFSBatch(ctx, FSBatch[FSGrepItem]{
				Tool:       FSGrepToolName,
				WorkingDir: workingDir,
				Scope:      scope,
				Items:      params.Items,
				Disk:       disk,
				PathOf:     func(item FSGrepItem) string { return cmp.Or(item.Path, ".") },
				Preflight:  fsGrepPreflight,
				Execute: func(ctx context.Context, group FSBatchGroup[FSGrepItem]) ([]FSItemOutcome, error) {
					outcomes := make([]FSItemOutcome, len(group.Items))
					for i, member := range group.Items {
						outcomes[i] = FSGrepRunItem(ctx, disk, grepConfig, workingDir, scope, group.Path, member.Item)
					}
					return outcomes, nil
				},
			})
		},
	)
}

// fsGrepPreflight validates one item structurally; the runner applies
// the scope check to the item's root afterwards. An out-of-range
// radius is a structural failure, not a silent clamp: the model chose
// the number and must see it rejected.
func fsGrepPreflight(_ context.Context, item FSGrepItem, _ int, _ string) (permission.FileOp, error) {
	if strings.TrimSpace(item.Pattern) == "" {
		return "", errors.New("pattern is required")
	}
	if item.ContextLines < 0 || item.ContextLines > FSBatchMaxContextLines {
		return "", fmt.Errorf("context_lines %d out of range (0-%d)",
			item.ContextLines, FSBatchMaxContextLines)
	}
	return permission.FileOpGrep, nil
}

// FSGrepRunItem searches one root and renders the item's block. Search
// errors fail the item (level 1: the model can correct the pattern or
// path); they never become Go errors. The search itself runs entirely
// through disk.Search — for the real disk that is ripgrep-then-fallback
// (FSGrepSearchContext, unchanged), for an injected provider it is
// whatever that provider implements, with no rg subprocess ever spawned.
func FSGrepRunItem(ctx context.Context, disk DiskProvider, grepConfig config.ToolGrep, workingDir string, scope permission.FolderScope, rootPath string, item FSGrepItem) FSItemOutcome {
	pattern := item.Pattern
	if item.LiteralText {
		pattern = toolcore.EscapeRegexPattern(pattern)
	}

	searchCtx, cancel := context.WithTimeout(ctx, grepConfig.GetTimeout())
	defer cancel()

	budget := NewFSGrepBudget()
	files := make(map[string]*FSGrepFileHits)
	searchResult, err := disk.Search(searchCtx, SearchRequest{
		Pattern:      pattern,
		Dir:          rootPath,
		Include:      item.Include,
		ContextLines: item.ContextLines,
		MaxLines:     FSBatchMaxGrepMatchesPerItem,
	})
	if err != nil {
		return FSItemOutcome{Status: FSStatusFailed, Error: fmt.Sprintf("error searching files: %v", err)}
	}
	matchedPaths := make(map[string]struct{})
	for _, line := range searchResult.Lines {
		if line.Hit {
			matchedPaths[line.Path] = struct{}{}
		}
	}
	for _, line := range searchResult.Lines {
		if _, matched := matchedPaths[line.Path]; !matched {
			continue
		}
		file := files[line.Path]
		if file == nil {
			file = NewFSGrepFileHits()
			files[line.Path] = file
		}
		if !file.Add(line.Line, line.Text, line.Hit, &budget) {
			break // Budget spent; the provider may have returned more than needed.
		}
	}
	block, spent := fsGrepRender(ctx, disk, files, &budget, scope, workingDir, item.ContextLines)
	if block == "" {
		block = fmt.Sprintf("No matches found for pattern %q under %s.",
			item.Pattern, filepath.ToSlash(rootPath))
	}
	if spent {
		block += fmt.Sprintf("\n(...output truncated at %d rendered lines per item...)",
			FSBatchMaxGrepMatchesPerItem)
	}
	return FSItemOutcome{Status: FSStatusOK, Block: block}
}

// FSGrepLine is one collected line of a hit window: its trimmed text and
// whether it is itself a hit.
type FSGrepLine struct {
	Text string
	Hit  bool
}

// ErrFSGrepLineTooLong identifies a fallback source line whose unbounded
// suffix could contain a match that the bounded scanner cannot inspect.
var ErrFSGrepLineTooLong = errors.New("fs_grep source line exceeds fallback limit")

// FSGrepLineTooLongError preserves the source line and configured limit.
type FSGrepLineTooLongError struct {
	line  int
	limit int
}

func (e *FSGrepLineTooLongError) Error() string {
	return fmt.Sprintf("fs_grep source line %d exceeds fallback limit of %d bytes", e.line, e.limit)
}

func (e *FSGrepLineTooLongError) Unwrap() error { return ErrFSGrepLineTooLong }

// FSGrepFileHits collects, for one file, every line that belongs to some
// rendered window plus which lines are hits. Lines may arrive twice —
// rg emits a line once per role (context of one hit, match of the next)
// — so adds are deduplicated by line number and the hit flag is sticky.
type FSGrepFileHits struct {
	Lines   map[int]FSGrepLine
	Hits    []int
	Seen    map[int]struct{}
	MaxLine int
}

// NewFSGrepFileHits returns an initialized collector for a grep file.
func NewFSGrepFileHits() *FSGrepFileHits {
	return &FSGrepFileHits{
		Lines: make(map[int]FSGrepLine),
		Seen:  make(map[int]struct{}),
	}
}

// add records one line and returns false when the item's line budget is
// spent, telling the scanners to stop. A line longer than
// toolcore.MaxGrepContentWidth is truncated the same way the legacy grep tool
// truncates its match lines.
// Add records one line and returns false when the item line budget is spent.
func (f *FSGrepFileHits) Add(lineNum int, text string, hit bool, budget *FSGrepBudget) bool {
	prev := f.Lines[lineNum]
	if _, dup := f.Seen[lineNum]; !dup {
		if !budget.take() {
			return false
		}
		f.Seen[lineNum] = struct{}{}
		text = truncateFSGrepContent(text)
		f.Lines[lineNum] = FSGrepLine{Text: text, Hit: hit}
		f.MaxLine = max(f.MaxLine, lineNum)
	} else if hit && !prev.Hit {
		// The same line arrived earlier as another hit's context:
		// upgrade it to a hit without spending the budget twice.
		f.Lines[lineNum] = FSGrepLine{Text: prev.Text, Hit: true}
	}
	if hit && !prev.Hit {
		f.Hits = append(f.Hits, lineNum)
	}
	return true
}

// truncateFSGrepContent bounds retained and rendered content while keeping a
// fallback overflow marker visible when one is already present.
func truncateFSGrepContent(text string) string {
	if len(text) <= toolcore.MaxGrepContentWidth {
		return text
	}
	if strings.HasSuffix(text, toolcore.FallbackTruncateSuffix) {
		contentWidth := toolcore.MaxGrepContentWidth - len(toolcore.FallbackTruncateSuffix)
		return stringext.Truncate(text[:len(text)-len(toolcore.FallbackTruncateSuffix)], contentWidth) + toolcore.FallbackTruncateSuffix
	}
	const marker = "..."
	return stringext.Truncate(text, toolcore.MaxGrepContentWidth-len(marker)) + marker
}

// FSGrepBudget is the per-item output cap: FSBatchMaxGrepMatchesPerItem
// rendered lines, counting hits AND context lines (deduplicated), the
// same number the legacy grep tool caps its flat match list at.
type FSGrepBudget struct{ Remaining int }

// NewFSGrepBudget returns an initialized per-item grep output budget.
func NewFSGrepBudget() FSGrepBudget {
	return FSGrepBudget{Remaining: FSBatchMaxGrepMatchesPerItem}
}

func (b *FSGrepBudget) take() bool {
	if b.Remaining <= 0 {
		return false
	}
	b.Remaining--
	return true
}

func (b *FSGrepBudget) spent() bool { return b.Remaining <= 0 }

// FSGrepSearchContext runs the radius-aware search: ripgrep when
// available, the regex fallback walk otherwise. If the ripgrep run
// failed after emitting partial output, the partial lines are discarded and
// the budget is restored before fallback so one file can never render twice
// under two path spellings.
// FSGrepSearchContext runs the per-item radius-aware grep search.
func FSGrepSearchContext(ctx context.Context, pattern, rootPath, include string, contextLines int, files map[string]*FSGrepFileHits, budget *FSGrepBudget) error {
	originalBudget := budget.Remaining
	err := fsGrepRipgrepSearch(ctx, pattern, rootPath, include, contextLines, files, budget)
	if err == nil {
		return nil
	}
	// A given-up caller must not trigger the heavier walk (same rule as
	// grep.go's searchFiles).
	if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var outputErr *toolcore.RipgrepJSONError
	if errors.As(err, &outputErr) {
		return err
	}
	clear(files)
	budget.Remaining = originalBudget
	return fsGrepFallbackSearch(ctx, pattern, rootPath, include, contextLines, files, budget)
}

// FSGrepRipgrepSearchFunc is the injectable ripgrep search function type.
type FSGrepRipgrepSearchFunc func(context.Context, string, string, string, int, map[string]*FSGrepFileHits, *FSGrepBudget) error

// FSGrepRipgrepSearchKey identifies an injected ripgrep search function.
type FSGrepRipgrepSearchKey struct{}

func fsGrepRipgrepSearch(ctx context.Context, pattern, rootPath, include string, contextLines int, files map[string]*FSGrepFileHits, budget *FSGrepBudget) error {
	if fn, ok := ctx.Value(FSGrepRipgrepSearchKey{}).(FSGrepRipgrepSearchFunc); ok {
		return fn(ctx, pattern, rootPath, include, contextLines, files, budget)
	}
	return searchWithRipgrepContext(ctx, pattern, rootPath, include, contextLines, files, budget)
}

// FSGrepFallbackSearchFunc is the injectable fallback search function type.
type FSGrepFallbackSearchFunc func(context.Context, string, string, string, int, map[string]*FSGrepFileHits, *FSGrepBudget) error

// FSGrepFallbackSearchKey identifies an injected fallback search function.
type FSGrepFallbackSearchKey struct{}

func fsGrepFallbackSearch(ctx context.Context, pattern, rootPath, include string, contextLines int, files map[string]*FSGrepFileHits, budget *FSGrepBudget) error {
	if fn, ok := ctx.Value(FSGrepFallbackSearchKey{}).(FSGrepFallbackSearchFunc); ok {
		return fn(ctx, pattern, rootPath, include, contextLines, files, budget)
	}
	return searchFilesWithRegexContext(ctx, pattern, rootPath, include, contextLines, files, budget)
}

// searchWithRipgrepContext runs one rg search with -C N and parses both
// match and context messages into files. It reports the same
// "ripgrep not found" error as the legacy search when rg is absent, so
// the dispatcher falls back identically.
func searchWithRipgrepContext(ctx context.Context, pattern, rootPath, include string, contextLines int, files map[string]*FSGrepFileHits, budget *FSGrepBudget) error {
	cmd := toolcore.GetRgSearchCmd(ctx, pattern, rootPath, include, contextLines)
	if cmd == nil {
		return errors.New("ripgrep not found in $PATH")
	}
	toolcore.AppendRgIgnoreFiles(cmd, rootPath)
	return RunRipgrepContextSearch(ctx, cmd, files, budget)
}

// RunRipgrepContextSearch starts cmd and streams its rg --json output
// into the collectors. It is split from searchWithRipgrepContext so
// tests can run a real rg binary (resolved via exec.LookPath, bypassing
// the toolcore.GetRg testing guard) through the identical start/parse/drain/wait
// sequence. Early stops — budget spent or a scan error — drain the pipe
// before Wait, per os/exec's contract (see searchWithRipgrep in
// grep.go for the deadlock this prevents).
// RunRipgrepContextSearch consumes and validates a ripgrep JSON context stream.
func RunRipgrepContextSearch(ctx context.Context, cmd *exec.Cmd, files map[string]*FSGrepFileHits, budget *FSGrepBudget) error {
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	var diagnostic BoundedRipgrepDiagnostic
	cmd.Stderr = &diagnostic
	if err := cmd.Start(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return err
	}

	parseErr := ParseRipgrepContextStream(stdout, files, budget)
	if parseErr != nil || budget.spent() {
		_, _ = io.Copy(io.Discard, stdout)
	}
	waitErr := cmd.Wait()
	if waitErr != nil {
		waitErr = wrapRipgrepDiagnostic(waitErr, diagnostic.String())
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if parseErr != nil {
		if waitErr != nil && !isRipgrepNoMatch(waitErr) {
			return fmt.Errorf("%w (ripgrep process: %v)", parseErr, waitErr)
		}
		return parseErr
	}
	if waitErr != nil {
		if isRipgrepNoMatch(waitErr) {
			return nil // rg exit code 1 = no matches found.
		}
		return waitErr
	}
	return nil
}

const MaxRipgrepDiagnosticBytes = 64 * 1024

type BoundedRipgrepDiagnostic struct {
	Data []byte
}

func (b *BoundedRipgrepDiagnostic) Write(p []byte) (int, error) {
	if len(b.Data) < MaxRipgrepDiagnosticBytes {
		n := min(len(p), MaxRipgrepDiagnosticBytes-len(b.Data))
		b.Data = append(b.Data, p[:n]...)
	}
	return len(p), nil
}

func (b *BoundedRipgrepDiagnostic) String() string { return string(b.Data) }

func wrapRipgrepDiagnostic(err error, diagnostic string) error {
	if diagnostic == "" {
		return err
	}
	return fmt.Errorf("%w: %s", err, diagnostic)
}

func isRipgrepNoMatch(err error) bool {
	var exitErr *exec.ExitError
	return errors.As(err, &exitErr) && exitErr.ExitCode() == 1
}

// ParseRipgrepContextStream parses rg --json lines. Exactly one new
// event type is handled relative to the legacy parser: "context", whose
// data shape (path, lines.text, line_number) is identical to "match".
// begin/end/summary events are skipped. Malformed events are errors. Stops at
// EOF, on the item's spent budget, or on a scanner error.
// ParseRipgrepContextStream parses rg --json lines into bounded line collectors.
func ParseRipgrepContextStream(r io.Reader, files map[string]*FSGrepFileHits, budget *FSGrepBudget) error {
	scanner := bufio.NewScanner(r)
	// Allow long lines (minified JS etc.) — up to 4 MiB per JSON line,
	// matching the legacy parser.
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	lineNum := 0
	for scanner.Scan() {
		lineNum++
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var msg toolcore.RipgrepMatch
		if err := json.Unmarshal(line, &msg); err != nil {
			return toolcore.NewRipgrepJSONError(fmt.Errorf("invalid JSON at stream line %d: %w", lineNum, err))
		}
		if msg.Type != "match" && msg.Type != "context" {
			continue
		}
		if msg.Data.Path.Text == "" || msg.Data.LineNumber <= 0 || msg.Data.Lines.Text == "" {
			return toolcore.NewRipgrepJSONError(fmt.Errorf("incomplete %s event at stream line %d", msg.Type, lineNum))
		}
		file := files[msg.Data.Path.Text]
		if file == nil {
			file = NewFSGrepFileHits()
			files[msg.Data.Path.Text] = file
		}
		if !file.Add(msg.Data.LineNumber,
			strings.TrimSpace(msg.Data.Lines.Text), msg.Type == "match", budget) {
			return nil // Budget spent; caller drains and stops.
		}
	}
	if err := scanner.Err(); err != nil {
		return toolcore.NewRipgrepJSONError(err)
	}
	return nil
}

// searchFilesWithRegexContext walks rootPath with the same skip rules as
// the legacy searchFilesWithRegex (ignore files, hidden files, include
// glob, text-file detection) and scans every file with the radius-aware
// scanner, filling the shared collectors until the budget is spent.
func searchFilesWithRegexContext(ctx context.Context, pattern, rootPath, include string, contextLines int, files map[string]*FSGrepFileHits, budget *FSGrepBudget) error {
	regex, err := toolcore.SearchRegex(pattern)
	if err != nil {
		return fmt.Errorf("invalid regex pattern: %w", err)
	}
	var includePattern *regexp.Regexp
	if include != "" {
		includePattern, err = toolcore.GlobRegex(toolcore.GlobToRegex(include))
		if err != nil {
			return fmt.Errorf("invalid include pattern: %w", err)
		}
	}

	walker := fsext.NewFastGlobWalker(rootPath)
	stop := false
	return filepath.Walk(rootPath, func(path string, info os.FileInfo, err error) error {
		if stop {
			return filepath.SkipAll
		}
		if err != nil {
			return nil // Skip errors.
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if info.IsDir() {
			if walker.ShouldSkip(path) {
				return filepath.SkipDir
			}
			return nil
		}
		if walker.ShouldSkip(path) {
			return nil
		}
		if base := filepath.Base(path); base != "." && strings.HasPrefix(base, ".") {
			return nil // Match ripgrep's default: skip hidden files.
		}
		if includePattern != nil && !includePattern.MatchString(path) {
			return nil
		}

		if err := scanFileWithContext(ctx, path, regex, contextLines, files, budget); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			var lineErr *FSGrepLineTooLongError
			if errors.As(err, &lineErr) {
				return err
			}
			return nil // Skip files we cannot read, like the legacy walk.
		}
		if budget.spent() {
			stop = true
		}
		return nil
	})
}

// scanFileWithContext scans one text file and records every matching
// line plus up to contextLines lines of surrounding context for each
// hit. Before-context comes from a ring buffer holding the last
// contextLines lines; after-context comes from a read-ahead counter
// that keeps recording for contextLines lines past every hit. Window
// merging (overlapping or adjacent) is NOT done here: the collector
// just records which lines are hits, and fsGrepRender merges from the
// hit numbers. Budget exhaustion stops the scan mid-file; the caller
// reports the truncation.
func scanFileWithContext(ctx context.Context, filePath string, regex *regexp.Regexp, contextLines int, files map[string]*FSGrepFileHits, budget *FSGrepBudget) error {
	if regex == nil || !toolcore.IsTextFile(filePath) {
		return nil
	}
	file, err := os.Open(filePath)
	if err != nil {
		return err
	}
	defer file.Close()
	return ScanFSGrepReader(ctx, file, regex, contextLines, filePath, files, budget)
}

// ScanFSGrepReader scans a reader with bounded context and line storage.
func ScanFSGrepReader(ctx context.Context, source io.Reader, regex *regexp.Regexp, contextLines int, filePath string, files map[string]*FSGrepFileHits, budget *FSGrepBudget) error {
	var collector *FSGrepFileHits

	type ringEntry struct {
		num  int
		text string
	}
	var ring []ringEntry // The last contextLines lines not yet recorded.
	readAhead := 0       // Lines that must still be recorded after a hit.

	reader := bufio.NewReader(source)
	var lineBuf bytes.Buffer
	lineNum := 0
	for {
		truncated, rerr := toolcore.ReadBoundedLine(ctx, reader, &lineBuf, toolcore.MaxFallbackLineBytes)
		lineNum++
		// A non-EOF error means lineBuf holds a partial line that must
		// not be matched (see fileMatches in grep.go); EOF with an empty
		// buffer is the clean end of a newline-terminated file.
		if rerr != nil && rerr != io.EOF {
			return rerr
		}
		if rerr == io.EOF && lineBuf.Len() == 0 {
			break
		}
		if truncated {
			return &FSGrepLineTooLongError{line: lineNum, limit: toolcore.MaxFallbackLineBytes}
		}

		text := strings.TrimSuffix(lineBuf.String(), "\r")
		isHit := regex.MatchString(text)

		if isHit || readAhead > 0 {
			if collector == nil {
				collector = NewFSGrepFileHits()
				files[filePath] = collector
			}
			if isHit {
				readAhead = contextLines
			} else {
				readAhead--
			}
			// Before-context: the ring holds exactly the recorded-candidate
			// lines preceding this one; adds are deduplicated, so a line
			// already recorded (e.g. as a previous hit's after-context) is
			// not double-counted against the budget.
			from := lineNum - contextLines
			for _, entry := range ring {
				if entry.num >= from && !collector.Add(entry.num, entry.text, false, budget) {
					return nil // Budget spent.
				}
			}
			if !collector.Add(lineNum, text, isHit, budget) {
				return nil // Budget spent.
			}
			if budget.spent() {
				return nil
			}
		} else {
			ring = append(ring, ringEntry{lineNum, truncateFSGrepContent(text)})
			if len(ring) > contextLines {
				ring = ring[len(ring)-contextLines:]
			}
		}

		if rerr == io.EOF {
			break
		}
		// Honour cancellation mid-file on the same cadence as the legacy
		// scanner.
		if lineNum%1024 == 0 && ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return nil
}

// fsGrepWindow is one merged context window: the rendered line range and
// the hit that opened it.
type fsGrepWindow struct {
	start, end, firstHit int
}

// mergeFSGrepWindows turns ascending hit line numbers into merged
// windows: each hit claims contextLines lines on each side, and windows
// that overlap or touch (next start <= current end + 1) coalesce into
// one so no line is rendered twice.
func mergeFSGrepWindows(hits []int, contextLines int) []fsGrepWindow {
	sorted := slices.Clone(hits)
	slices.Sort(sorted)
	windows := make([]fsGrepWindow, 0, len(sorted))
	for _, hit := range sorted {
		start, end := max(1, hit-contextLines), hit+contextLines
		if n := len(windows); n > 0 && start <= windows[n-1].end+1 {
			windows[n-1].end = max(windows[n-1].end, end)
			continue
		}
		windows = append(windows, fsGrepWindow{start: start, end: end, firstHit: hit})
	}
	return windows
}

// fsGrepRender renders every in-scope file's merged hit windows into
// <match> blocks joined by newlines, dropping files whose resolved path
// the scope denies (a root check cannot vouch for matches found under
// deny-carved subtrees). Unresolvable match paths are dropped too:
// a path that cannot be resolved cannot be judged safe. It returns the
// blocks and whether the budget was spent (output truncated).
func fsGrepRender(ctx context.Context, disk DiskProvider, files map[string]*FSGrepFileHits, budget *FSGrepBudget, scope permission.FolderScope, workingDir string, contextLines int) (string, bool) {
	paths := make([]string, 0, len(files))
	for path := range files {
		paths = append(paths, path)
	}
	slices.Sort(paths)

	var b strings.Builder
	resolvedCache := make(map[string]string, len(paths))
	for _, path := range paths {
		collector := files[path]
		if len(collector.Hits) == 0 {
			continue
		}
		abs, ok := resolvedCache[path]
		if !ok {
			resolved, err := ResolveScopedPath(ctx, disk, workingDir, path)
			if err != nil {
				continue
			}
			resolvedCache[path] = resolved
			abs = resolved
		}
		if scope.Check(abs, permission.FileOpGrep) != nil {
			continue
		}
		for _, window := range mergeFSGrepWindows(collector.Hits, contextLines) {
			// A window may claim lines past the file's end or past the
			// budget cut; render only what was actually collected.
			window.end = min(window.end, collector.MaxLine)
			b.WriteString(renderFSMatchBlock(path, window, collector.Lines))
			b.WriteString("\n")
		}
	}
	return b.String(), budget.spent()
}

// renderFSMatchBlock renders one merged window as a <match> block: the
// path, the window range and the first hit line number in the
// attributes, then every collected line numbered and padded, hits
// prefixed with "> " and pure context with two spaces.
func renderFSMatchBlock(path string, window fsGrepWindow, lines map[int]FSGrepLine) string {
	var b strings.Builder
	fmt.Fprintf(&b, "<match path=%q lines=\"%d-%d\" hit=\"%d\">\n",
		filepath.ToSlash(path), window.start, window.end, window.firstHit)
	width := len(strconv.Itoa(window.end))
	for lineNum := window.start; lineNum <= window.end; lineNum++ {
		line, ok := lines[lineNum]
		if !ok {
			continue
		}
		marker := "  "
		if line.Hit {
			marker = "> "
		}
		fmt.Fprintf(&b, "%s%*d | %s\n", marker, width, lineNum, line.Text)
	}
	b.WriteString("</match>")
	return b.String()
}
