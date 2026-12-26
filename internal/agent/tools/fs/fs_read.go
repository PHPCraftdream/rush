package fs

import (
	"bufio"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"path/filepath"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/PHPCraftdream/rush/internal/agent/tools/regularopen"
	"github.com/PHPCraftdream/rush/internal/agent/tools/toolcore"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/safety/permission"
	"github.com/PHPCraftdream/rush/internal/kit/fs/filepathext"
	"github.com/PHPCraftdream/rush/internal/kit/text/stringext"
	"github.com/PHPCraftdream/rush/internal/store/filetracker"
)

// fs_delete is the batch-capable delete member of the scoped fs_* family:
// N files, one permission request per target, per-item outcomes via RunFSBatch.
// Deleting is not a content write, so unlike fs_write/fs_replace/
// fs_write_lines it keeps no history and reads no filetracker state:
// each item is a stat-then-remove on the resolved path.

//go:embed templates/fs_delete.md
var fsDeleteDescription string

type FSDeleteItem struct {
	Path string `json:"path" description:"File path, absolute or relative to the working directory"`
}

type FSDeleteParams struct {
	Items []FSDeleteItem `json:"items" description:"Files to delete. Files only: directories and anything that is not a regular file are refused per item; there is no recursion"`
}

type FSDeletePermissionsParams struct {
	Paths []string `json:"paths"`
}

const FSDeleteToolName = "fs_delete"

func NewFSDeleteTool(scope permission.FolderScope, permissions permission.Service, workingDir string, disk DiskProvider) fantasy.AgentTool {
	disk = DiskOrOS(disk)
	return fantasy.NewAgentTool(
		FSDeleteToolName,
		fsDeleteDescription,
		func(ctx context.Context, params FSDeleteParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			if len(params.Items) == 0 {
				return fantasy.NewTextErrorResponse("at least one item is required"), nil
			}
			if len(params.Items) > FSBatchMaxItems {
				return fantasy.NewTextErrorResponse(fmt.Sprintf(
					"too many items: %d (maximum %d per call)", len(params.Items), FSBatchMaxItems)), nil
			}

			sessionID := toolcore.GetSessionFromContext(ctx)
			if sessionID == "" {
				return fantasy.ToolResponse{}, fmt.Errorf("session_id is required")
			}

			joinedPaths := make([]string, len(params.Items))
			for i, item := range params.Items {
				if item.Path == "" {
					return fantasy.NewTextErrorResponse(fmt.Sprintf("items[%d]: path is required", i)), nil
				}
				joinedPaths[i] = filepathext.SmartJoin(workingDir, item.Path)
			}

			// Every target path is authorized before any batch work, so a denial
			// ends the turn before the runner touches the filesystem.
			p, err := requestFSBatchPermissions(ctx, disk, permissions, sessionID, call.ID, FSDeleteToolName, "delete", fmt.Sprintf("delete %d files", len(params.Items)), joinedPaths, workingDir, FSDeletePermissionsParams{Paths: joinedPaths})
			if err != nil {
				return fantasy.ToolResponse{}, err
			}
			if !p {
				return toolcore.NewPermissionDeniedResponse(), nil
			}

			resp, err := RunFSBatch(ctx, FSBatch[FSDeleteItem]{
				Tool:       FSDeleteToolName,
				WorkingDir: workingDir,
				Scope:      scope,
				Items:      params.Items,
				Disk:       disk,
				PathOf: func(i FSDeleteItem) string {
					return i.Path
				},
				Preflight:   fsDeletePreflight,
				ResolvePath: FSDeleteResolvePath,
				Execute: func(ctx context.Context, group FSBatchGroup[FSDeleteItem]) ([]FSItemOutcome, error) {
					return FSDeleteExecuteGroup(ctx, disk, group)
				},
			})
			return resp, err
		},
	)
}

// FSDeleteResolvePath resolves parent components (including parent symlinks)
// while retaining the final entry's own name. Deleting a symlink acts on the
// link itself, so its target must not affect containment.
func FSDeleteResolvePath(ctx context.Context, disk DiskProvider, workingDir, raw string) (string, error) {
	joined := filepath.Clean(filepathext.SmartJoin(workingDir, raw))
	if err := checkDiskWrite(disk, joined, false); err != nil {
		return "", err
	}
	parent, err := ResolveScopedPath(ctx, disk, workingDir, filepath.Dir(joined))
	if err != nil {
		return "", err
	}
	resolved := filepath.Join(parent, filepath.Base(joined))
	if err := checkDiskWrite(disk, resolved, false); err != nil {
		return "", err
	}
	return resolved, nil
}

// fsDeletePreflight grants delete unconditionally: existence and type are
// verified during execution, where the lstat check happens anyway.
func fsDeletePreflight(_ context.Context, item FSDeleteItem, _ int, _ string) (permission.FileOp, error) {
	return permission.FileOpDelete, nil
}

// FSDeleteExecuteGroup removes each item of one same-path group in
// order, independently: the first removes the file, later duplicates
// honestly report "file not found". There is no history write, no
// filetracker read and no diff — deletion is not a content write.
func FSDeleteExecuteGroup(ctx context.Context, disk DiskProvider, group FSBatchGroup[FSDeleteItem]) ([]FSItemOutcome, error) {
	disk = DiskOrOS(disk)
	outcomes := make([]FSItemOutcome, len(group.Items))

	for i := range group.Items {
		info, err := disk.Stat(ctx, group.Path)
		if lstat, ok := disk.(interface {
			Lstat(context.Context, string) (fs.FileInfo, error)
		}); ok {
			info, err = lstat.Lstat(ctx, group.Path)
		}
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				outcomes[i] = FSItemOutcome{
					Status: FSStatusFailed,
					Error:  "file not found: " + group.Path,
				}
			} else {
				outcomes[i] = FSItemOutcome{
					Status: FSStatusFailed,
					Error:  fmt.Sprintf("cannot access %s: %v", group.Path, err),
				}
			}
			continue
		}
		if info.IsDir() {
			outcomes[i] = FSItemOutcome{
				Status: FSStatusFailed,
				Error:  fmt.Sprintf("%s is a directory — fs_delete removes regular files only and does not recurse", group.Path),
			}
			continue
		}
		if !info.Mode().IsRegular() && info.Mode()&fs.ModeSymlink == 0 {
			outcomes[i] = FSItemOutcome{
				Status: FSStatusFailed,
				Error:  fmt.Sprintf("%s is not a regular file", group.Path),
			}
			continue
		}
		if err := disk.Remove(ctx, group.Path); err != nil {
			outcomes[i] = FSItemOutcome{
				Status: FSStatusFailed,
				Error:  fmt.Sprintf("cannot delete %s: %v", group.Path, err),
			}
			continue
		}
		outcomes[i] = FSItemOutcome{Status: FSStatusOK}
	}

	return outcomes, nil
}

const FSReadToolName = "fs_read"

// fsReadFullFileLimit is the line count handed to ReadTextFile for
// full-file and open-ended reads; ReadTextFile's maxContentSize byte cap
// (MaxViewSize) is what actually bounds the result.
const fsReadFullFileLimit = 1_000_000

const fsReadMaxWindowLines = 1_000_000

//go:embed templates/fs_read.md.tpl
var fsReadDescriptionTmpl []byte

var fsReadDescriptionTpl = template.Must(
	template.New("fsReadDescription").
		Parse(string(fsReadDescriptionTmpl)),
)

type fsReadDescriptionData struct {
	MaxViewSizeKB int
}

func fsReadDescription() string {
	return toolcore.RenderTemplate(fsReadDescriptionTpl, fsReadDescriptionData{
		MaxViewSizeKB: MaxViewSize / 1024,
	})
}

type FSReadItem struct {
	Path      string `json:"path" description:"File to read, absolute or relative to the working directory"`
	StartLine int    `json:"start_line,omitempty" description:"First line to read (1-based, inclusive); pair with end_line, not with line/radius"`
	EndLine   int    `json:"end_line,omitempty" description:"Last line to read (1-based, inclusive); omit to read to end of file"`
	Line      int    `json:"line,omitempty" description:"Center line for a radius read (1-based); pair with radius, not with start_line/end_line"`
	Radius    int    `json:"radius,omitempty" description:"Lines of context on each side of line"`
}

type FSReadParams struct {
	Items []FSReadItem `json:"items" description:"Reads to perform. Each item is scope-checked and reported independently (max 50 per call)"`
}

// NewFSReadTool builds the scoped, batch-capable file-reading tool. The
// zero FolderScope denies everything, which is the safe default. Unlike
// fs_list, a read always requires an explicit path: there is no
// default-scope-root fallback.
//
// A successful read records itself via filetracker.RecordRead, the same
// as the legacy view tool: fs_replace/fs_write_lines both require a
// non-zero LastReadTime before they will act, and fs_read is the only
// read tool that survives into a folder-scoped toolset (the legacy view
// tool is stripped), so without this a scoped run could never satisfy
// the read-before-write gate on a file it only ever read.
func NewFSReadTool(scope permission.FolderScope, filetracker filetracker.Service, workingDir string, disk DiskProvider) fantasy.AgentTool {
	disk = DiskOrOS(disk)
	return fantasy.NewAgentTool(
		FSReadToolName,
		fsReadDescription(),
		func(ctx context.Context, params FSReadParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			return RunFSBatch(ctx, FSBatch[FSReadItem]{
				Tool: FSReadToolName, WorkingDir: workingDir, Scope: scope, Items: params.Items, Disk: disk,
				PathOf:    func(item FSReadItem) string { return item.Path },
				Preflight: fsReadPreflight,
				Execute:   fsReadExecute(disk, filetracker),
			})
		},
	)
}

// FSReadWindow translates one item's addressing mode into view.go's
// 0-based offset and line count, plus the 1-based number of the first
// line of the result.
type FSReadWindow struct {
	offset    int
	limit     int
	firstLine int
}

// FSReadWindowOf resolves one item's addressing mode. An item must use
// exactly one of the three modes: full file (path only), a 1-based
// inclusive range (start_line/end_line), or a center line with a radius
// (line/radius). The empty-path check comes first so an item without a
// path fails even when it also carries range or radius fields.
func FSReadWindowOf(item FSReadItem) (FSReadWindow, error) {
	if strings.TrimSpace(item.Path) == "" {
		return FSReadWindow{}, fmt.Errorf("path is required")
	}
	hasRange := item.StartLine != 0 || item.EndLine != 0
	hasRadius := item.Line != 0 || item.Radius != 0
	switch {
	case hasRange && hasRadius:
		return FSReadWindow{}, fmt.Errorf("specify either start_line/end_line or line/radius, not both")
	case hasRange:
		if item.StartLine < 1 {
			return FSReadWindow{}, fmt.Errorf("start_line must be 1 or greater")
		}
		if item.StartLine > fsReadMaxWindowLines {
			return FSReadWindow{}, fmt.Errorf("start_line must be no greater than %d", fsReadMaxWindowLines)
		}
		if item.EndLine != 0 && item.EndLine < item.StartLine {
			return FSReadWindow{}, fmt.Errorf("end_line (%d) is before start_line (%d)", item.EndLine, item.StartLine)
		}
		if item.EndLine > fsReadMaxWindowLines {
			return FSReadWindow{}, fmt.Errorf("end_line must be no greater than %d", fsReadMaxWindowLines)
		}
		limit := fsReadFullFileLimit
		if item.EndLine != 0 {
			limit = item.EndLine - item.StartLine + 1
		}
		if limit < 1 || limit > fsReadMaxWindowLines {
			return FSReadWindow{}, fmt.Errorf("line range is too large (maximum %d lines)", fsReadMaxWindowLines)
		}
		return FSReadWindow{offset: item.StartLine - 1, limit: limit, firstLine: item.StartLine}, nil
	case hasRadius:
		if item.Line < 1 {
			return FSReadWindow{}, fmt.Errorf("line must be 1 or greater")
		}
		if item.Line > fsReadMaxWindowLines {
			return FSReadWindow{}, fmt.Errorf("line must be no greater than %d", fsReadMaxWindowLines)
		}
		if item.Radius < 0 {
			return FSReadWindow{}, fmt.Errorf("radius must be 0 or greater")
		}
		if item.Radius > (fsReadMaxWindowLines-1)/2 {
			return FSReadWindow{}, fmt.Errorf("radius is too large (maximum %d)", (fsReadMaxWindowLines-1)/2)
		}
		first := max(item.Line-item.Radius, 1)
		return FSReadWindow{offset: first - 1, limit: 2*item.Radius + 1, firstLine: first}, nil
	default:
		return FSReadWindow{offset: 0, limit: fsReadFullFileLimit, firstLine: 1}, nil
	}
}

// fsReadPreflight rejects structurally invalid addressing before any
// execution; the runner applies the scope check itself.
func fsReadPreflight(_ context.Context, item FSReadItem, _ int, _ string) (permission.FileOp, error) {
	_, err := FSReadWindowOf(item)
	if err != nil {
		return "", err
	}
	return permission.FileOpRead, nil
}

// fsReadExecute reads one group of items sharing a resolved file,
// reporting one outcome per item in order. Scope checks already happened
// in the preflight, so no permission work happens here. Any successful
// read records the group's file once in filetracker, when a session ID
// is available, so a later fs_replace/fs_write_lines on the same file
// can pass its read-before-write check.
func fsReadExecute(disk DiskProvider, tracker filetracker.Service) FSExecuteFunc[FSReadItem] {
	return func(ctx context.Context, group FSBatchGroup[FSReadItem]) ([]FSItemOutcome, error) {
		outcomes := make([]FSItemOutcome, len(group.Items))
		anyOK := false
		for i, member := range group.Items {
			block, err := FSReadOne(ctx, disk, group.Path, member.RawPath, member.Item)
			if err != nil {
				outcomes[i] = FSItemOutcome{Status: FSStatusFailed, Error: err.Error()}
				continue
			}
			outcomes[i] = FSItemOutcome{Status: FSStatusOK, Block: block}
			anyOK = true
		}
		if anyOK {
			if sessionID := toolcore.GetSessionFromContext(ctx); sessionID != "" {
				tracker.RecordRead(ctx, sessionID, group.Path)
			}
		}
		return outcomes, nil
	}
}

// FSReadOne reads one window of one file and renders it as a <file>
// block in view.go's shape, extended with path, lines and status
// attributes. absPath is the resolved path from the execution group;
// rawPath is echoed exactly as the model sent it.
func FSReadOne(ctx context.Context, disk DiskProvider, absPath string, rawPath string, item FSReadItem) (string, error) {
	win, err := FSReadWindowOf(item) // validated by preflight; recompute defensively
	if err != nil {
		return "", err
	}
	window, err := ReadTextFileWindow(ctx, disk, absPath, win.offset, win.limit, MaxViewSize)
	if err != nil {
		var tooLarge ContentTooLargeError
		if errors.As(err, &tooLarge) {
			return "", fmt.Errorf("file section is too large (%d bytes, maximum %d); use start_line/end_line to read a range", tooLarge.Size, tooLarge.Max)
		}
		return "", fmt.Errorf("error reading file: %w", err)
	}
	content := window.Content
	if !utf8.ValidString(content) {
		return "", fmt.Errorf("file content is not valid UTF-8")
	}

	var lastLine int
	firstLine := win.firstLine
	if window.LineCount > 0 {
		lastLine = win.firstLine + window.LineCount - 1
	} else {
		firstLine, lastLine = 0, 0
	}

	var b strings.Builder
	fmt.Fprintf(&b, "<file path=%q lines=%q status=\"ok\">\n", rawPath, fmt.Sprintf("%d-%d", firstLine, lastLine))
	b.WriteString(addLineNumbersForWindow(content, win.firstLine, window.LineCount))
	if window.HasMore {
		fmt.Fprintf(&b, "\n\n(File has more lines. Use start_line/end_line to read beyond line %d)", lastLine)
	}
	b.WriteString("\n</file>\n")
	return b.String(), nil
}

// ReadTextFile keeps its exact signature for the legacy view tool: it
// always reads through the real disk. fs_read routes through
// ReadTextFileFrom instead, so it can honour an injected DiskProvider.
// ReadTextFile reads a bounded line window from the real disk.
func ReadTextFile(filePath string, offset, limit, maxContentSize int) (string, bool, error) {
	return ReadTextFileFrom(context.Background(), OSDisk(), filePath, offset, limit, maxContentSize)
}

// ReadTextFileFromAnchor reads a bounded line window through an opened root.
func ReadTextFileFromAnchor(ctx context.Context, anchor *toolcore.ReadAnchor, offset, limit, maxContentSize int) (string, bool, error) {
	window, err := ReadTextFileWindowFromAnchor(ctx, anchor, offset, limit, maxContentSize)
	if err != nil {
		return "", false, err
	}
	return window.Content, window.HasMore, nil
}

// ReadFileFromAnchor reads a bounded file through an opened root.
func ReadFileFromAnchor(anchor *toolcore.ReadAnchor) ([]byte, error) {
	file, err := OpenOwnedRegularAnchorFile(context.Background(), anchor)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return ReadBoundedBytes(context.Background(), file, MaxViewSize)
}

// ReadTextFileFrom is ReadTextFile's provider-aware core: identical
// bounded line-window logic, its one real disk call (Open) routed
// through disk instead of os.Open directly.
// ReadTextFileFrom reads a bounded line window from a DiskProvider.
func ReadTextFileFrom(ctx context.Context, disk DiskProvider, filePath string, offset, limit, maxContentSize int) (string, bool, error) {
	window, err := ReadTextFileWindow(ctx, disk, filePath, offset, limit, maxContentSize)
	if err != nil {
		return "", false, err
	}
	return window.Content, window.HasMore, nil
}

type TextReadWindow struct {
	Content   string
	HasMore   bool
	LineCount int
}

// ReadTextFileWindow reads a line window from a DiskProvider.
func ReadTextFileWindow(ctx context.Context, disk DiskProvider, filePath string, offset, limit, maxContentSize int) (TextReadWindow, error) {
	if err := validateReadWindow(offset, limit, maxContentSize); err != nil {
		return TextReadWindow{}, err
	}
	disk = DiskOrOS(disk)
	var file io.ReadCloser
	var err error
	if IsOSDisk(disk) {
		file, err = openOwnedRegularOSFile(ctx, filePath)
	} else {
		if err = ctx.Err(); err == nil {
			file, err = disk.Open(ctx, filePath)
			if err == nil {
				file = ownReadCloser(ctx, file)
			}
		}
	}
	if err != nil {
		return TextReadWindow{}, err
	}
	defer file.Close()
	if err := ctx.Err(); err != nil {
		return TextReadWindow{}, err
	}
	return ReadTextFileWindowFromReader(ctx, file, offset, limit, maxContentSize)
}

// ReadTextFileWindowFromAnchor reads a line window through an opened root.
func ReadTextFileWindowFromAnchor(ctx context.Context, anchor *toolcore.ReadAnchor, offset, limit, maxContentSize int) (TextReadWindow, error) {
	if err := validateReadWindow(offset, limit, maxContentSize); err != nil {
		return TextReadWindow{}, err
	}
	file, err := OpenOwnedRegularAnchorFile(ctx, anchor)
	if err != nil {
		return TextReadWindow{}, err
	}
	defer file.Close()
	return ReadTextFileWindowFromReader(ctx, file, offset, limit, maxContentSize)
}

// ReadTextFileWindowFromReader reads a line window from an open reader.
func ReadTextFileWindowFromReader(ctx context.Context, file io.Reader, offset, limit, maxContentSize int) (TextReadWindow, error) {
	if err := validateReadWindow(offset, limit, maxContentSize); err != nil {
		return TextReadWindow{}, err
	}

	reader := bufio.NewReaderSize(contextReader{ctx: ctx, reader: file}, ViewReaderBuffer)
	skipped := 0
	for skipped < offset {
		line, err := readViewBoundedLine(ctx, reader, false)
		if err != nil {
			if err == io.EOF {
				return TextReadWindow{}, nil
			}
			return TextReadWindow{}, err
		}
		if !line.terminated {
			return TextReadWindow{}, nil
		}
		skipped++
	}

	lines := make([]string, 0, min(limit, DefaultReadLimit))
	contentSize := 0

	for len(lines) < limit {
		line, err := readViewBoundedLine(ctx, reader, true)
		if err != nil {
			if err == io.EOF {
				break
			}
			return TextReadWindow{}, err
		}
		if !line.present {
			break
		}
		lineText := line.text
		projectedSize := contentSize + len(lineText)
		if len(lines) > 0 {
			projectedSize++
		}
		if maxContentSize > 0 && projectedSize > maxContentSize {
			return TextReadWindow{}, ContentTooLargeError{Size: projectedSize, Max: maxContentSize}
		}
		contentSize = projectedSize
		lines = append(lines, lineText)
		if !line.terminated {
			break
		}
	}

	// Peek one more line only when we filled the limit.
	hasMore := false
	if len(lines) == limit {
		var err error
		hasMore, err = peekViewLine(ctx, reader)
		if err != nil {
			return TextReadWindow{}, err
		}
	}

	return TextReadWindow{Content: strings.Join(lines, "\n"), HasMore: hasMore, LineCount: len(lines)}, nil
}

func validateReadWindow(offset, limit, maxContentSize int) error {
	if offset < 0 {
		return fmt.Errorf("offset must be 0 or greater")
	}
	if offset > MaxReadLines {
		return fmt.Errorf("offset must be no greater than %d", MaxReadLines)
	}
	if limit < 0 {
		return fmt.Errorf("limit must be 0 or greater")
	}
	if limit > MaxReadLines {
		return fmt.Errorf("limit must be no greater than %d", MaxReadLines)
	}
	if maxContentSize < 0 || maxContentSize > MaxViewSize {
		return fmt.Errorf("maximum content size must be between 0 and %d", MaxViewSize)
	}
	return nil
}

type boundedLine struct {
	text       string
	present    bool
	terminated bool
}

// readViewBoundedLine consumes one line while retaining only its bounded prefix.
func readViewBoundedLine(ctx context.Context, reader *bufio.Reader, retain bool) (boundedLine, error) {
	const retainedLimit = MaxLineLength + 1

	var retained []byte
	tooLong := false
	sawContent := false
	if retain {
		retained = make([]byte, 0, retainedLimit)
	}

	for {
		if err := ctx.Err(); err != nil {
			return boundedLine{present: sawContent}, err
		}
		fragment, err := reader.ReadSlice('\n')
		if ctxErr := ctx.Err(); ctxErr != nil {
			return boundedLine{present: sawContent}, ctxErr
		}
		if len(fragment) > 0 {
			sawContent = true
		}
		terminated := len(fragment) > 0 && fragment[len(fragment)-1] == '\n'
		if terminated {
			fragment = fragment[:len(fragment)-1]
		}

		if retain {
			if remaining := retainedLimit - len(retained); remaining > 0 {
				keep := min(len(fragment), remaining)
				retained = append(retained, fragment[:keep]...)
				if keep < len(fragment) {
					tooLong = true
				}
			} else if len(fragment) > 0 {
				tooLong = true
			}
		}

		if err != nil && err != io.EOF && err != bufio.ErrBufferFull {
			return boundedLine{present: sawContent}, err
		}
		if terminated {
			return boundedLine{
				text:       finishBoundedLine(retained, tooLong),
				present:    true,
				terminated: true,
			}, nil
		}
		if err == io.EOF {
			if !sawContent {
				return boundedLine{}, io.EOF
			}
			return boundedLine{
				text:    finishBoundedLine(retained, tooLong),
				present: true,
			}, nil
		}
	}
}

func finishBoundedLine(retained []byte, tooLong bool) string {
	if !tooLong && len(retained) == MaxLineLength+1 && retained[len(retained)-1] != '\r' {
		tooLong = true
	}
	if !tooLong {
		if len(retained) > 0 && retained[len(retained)-1] == '\r' {
			retained = retained[:len(retained)-1]
		}
		return string(retained)
	}

	return stringext.Truncate(string(retained), MaxLineLength) + "..."
}

// peekViewLine reads only the first available fragment of the next line.
func peekViewLine(ctx context.Context, reader *bufio.Reader) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	fragment, err := reader.ReadSlice('\n')
	if ctxErr := ctx.Err(); ctxErr != nil {
		return len(fragment) > 0, ctxErr
	}
	if err == io.EOF {
		return len(fragment) > 0, nil
	}
	if err == bufio.ErrBufferFull {
		return true, nil
	}
	return len(fragment) > 0 || err == nil, err
}

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

// ownedReadCloser closes an opened reader when ctx is canceled and exactly
// once when normal cleanup races that cancellation. A malicious Close method
// can still block its caller; ordinary close-unblocks readers are covered.
type ownedReadCloser struct {
	reader io.ReadCloser
	stop   func() bool
	once   sync.Once
	err    error
}

func ownReadCloser(ctx context.Context, reader io.ReadCloser) *ownedReadCloser {
	owned := &ownedReadCloser{reader: reader}
	owned.stop = context.AfterFunc(ctx, func() {
		_ = owned.closeUnderlying()
	})
	return owned
}

func (r *ownedReadCloser) Read(p []byte) (int, error) {
	return r.reader.Read(p)
}

func (r *ownedReadCloser) ReadContext(ctx context.Context, p []byte) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	var n int
	var err error
	if reader, ok := r.reader.(contextRead); ok {
		n, err = reader.ReadContext(ctx, p)
	} else {
		n, err = r.reader.Read(p)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return n, ctxErr
	}
	return n, err
}

func (r *ownedReadCloser) closeUnderlying() error {
	r.once.Do(func() { r.err = r.reader.Close() })
	return r.err
}

func (r *ownedReadCloser) Close() error {
	if r.stop != nil {
		r.stop()
	}
	return r.closeUnderlying()
}

func openOwnedRegularOSFile(ctx context.Context, path string) (io.ReadCloser, error) {
	file, err := regularopen.OpenRegularOSFile(ctx, path)
	if err != nil {
		return nil, err
	}
	return ownReadCloser(ctx, file), nil
}

// OpenOwnedRegularAnchorFile opens the regular file owned by an anchor.
func OpenOwnedRegularAnchorFile(ctx context.Context, anchor *toolcore.ReadAnchor) (io.ReadCloser, error) {
	file, err := regularopen.OpenRegularAnchorFile(ctx, anchor.Root(), anchor.RootPath())
	if err != nil {
		return nil, err
	}
	return ownReadCloser(ctx, file), nil
}

type contextRead interface {
	ReadContext(context.Context, []byte) (int, error)
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	var n int
	var err error
	if reader, ok := r.reader.(contextRead); ok {
		n, err = reader.ReadContext(r.ctx, p)
	} else {
		n, err = r.reader.Read(p)
	}
	if ctxErr := r.ctx.Err(); ctxErr != nil {
		return n, ctxErr
	}
	return n, err
}

// ReadBoundedBytes reads at most max bytes from reader. It appends each
// read into a buffer capped at max+1 so the one byte past max needed to
// detect overflow is the only overhead: as soon as len(data) exceeds max
// it returns a ContentTooLargeError reporting the overrun size, and a
// reader of exactly max bytes is returned in full.
func ReadBoundedBytes(ctx context.Context, reader io.Reader, max int) ([]byte, error) {
	if max < 0 || max >= int(^uint(0)>>1) {
		return nil, fmt.Errorf("maximum byte size is invalid: %d", max)
	}
	data := make([]byte, 0, min(max+1, ViewReaderBuffer))
	buf := make([]byte, ViewReaderBuffer)
	for len(data) <= max {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		remaining := max + 1 - len(data)
		if remaining < len(buf) {
			buf = buf[:remaining]
		}
		n, err := contextReader{ctx: ctx, reader: reader}.Read(buf)
		if n > 0 {
			data = append(data, buf[:n]...)
			if len(data) > max {
				return nil, ContentTooLargeError{Size: len(data), Max: max}
			}
		}
		if err != nil {
			if err == io.EOF {
				return data, nil
			}
			return nil, err
		}
	}
	return data, nil
}
