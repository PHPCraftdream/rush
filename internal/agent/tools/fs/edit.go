package fs

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/PHPCraftdream/rush/internal/agent/tools/regularopen"
	"github.com/PHPCraftdream/rush/internal/agent/tools/toolcore"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/safety/permission"
	"github.com/PHPCraftdream/rush/internal/kit/fs/filepathext"
	"github.com/PHPCraftdream/rush/internal/kit/fs/fsext"
	"github.com/PHPCraftdream/rush/internal/kit/text/diff"
	"github.com/PHPCraftdream/rush/internal/store/filetracker"
	"github.com/PHPCraftdream/rush/internal/store/history"
)

// Fork patch (concurrency): the three file writes in this file
// (CreateNewFile, DeleteContent, ReplaceContent) all use
// fsext.AtomicWriteFile (write-to-tmp + rename) instead of
// os.WriteFile so a kill -9 / OOM mid-write cannot leave the user's
// file half-truncated. See CHANGELOG.fork.md (Section 4.I).

type EditParams struct {
	FilePath   string `json:"file_path" description:"The absolute path to the file to modify"`
	OldString  string `json:"old_string" description:"The text to replace"`
	NewString  string `json:"new_string" description:"The text to replace it with"`
	ReplaceAll bool   `json:"replace_all,omitempty" description:"Replace all occurrences of old_string (default false)"`
}

type EditPermissionsParams struct {
	FilePath   string `json:"file_path"`
	OldContent string `json:"old_content,omitempty"`
	NewContent string `json:"new_content,omitempty"`
}

type EditResponseMetadata struct {
	Additions  int    `json:"additions"`
	Removals   int    `json:"removals"`
	OldContent string `json:"old_content,omitempty"`
	NewContent string `json:"new_content,omitempty"`
}

const EditToolName = "edit"

// EditMaxFileSizeBytes bounds the size of a file the edit tool will read
// into memory. Reading a file means os.ReadFile, which allocates the whole
// file size up front; a single Edit call pointed at a multi-gigabyte file
// (a generated data dump, a log, a scratch file in the working tree) can
// therefore VirtualAlloc its way into a fatal Go out-of-memory error that
// kills the whole Rush process — session, lock lifecycle and pending
// completion reporting included. 256 MiB is far above any source file
// (this repository's largest .go file is ~90 KB), and even with ~2x
// transient overhead during the string replacement that lands well below
// operator memory ceilings.
const EditMaxFileSizeBytes = 256 * 1024 * 1024

// EditMaxFileSize is the mutable form of EditMaxFileSizeBytes so tests can
// shrink the bound instead of allocating hundreds of megabytes. Production
// code only ever reads it; it is assigned exactly once, at initialization.
var EditMaxFileSize int64 = EditMaxFileSizeBytes

// CheckEditFileSize fails fast, before any read or allocation, when an
// existing file is larger than the edit tool's read bound. It returns a
// text-error response (the tool's standard shape for correctable input)
// naming the file, its exact byte size, the limit, and how to proceed.
func CheckEditFileSize(filePath string, size int64) (fantasy.ToolResponse, bool) {
	if size <= EditMaxFileSize {
		return fantasy.ToolResponse{}, false
	}
	return fantasy.NewTextErrorResponse(fmt.Sprintf(
		"file is too large to edit: %s is %d bytes, which exceeds the %d byte limit. Nothing was read or modified. Use a narrower tool (bash with sed or scripted processing) or trim the file before editing.",
		filePath, size, EditMaxFileSize)), true
}

//go:embed templates/edit.md
var editDescription string

type EditContext struct {
	Ctx         context.Context
	Permissions permission.Service
	Files       history.Service
	Filetracker filetracker.Service
	WorkingDir  string
	// disk is the filesystem commitFileChange's final write lands on.
	// The zero value (nil) means the real disk (see DiskOrOS): every
	// legacy caller (edit, write, multiedit) constructs EditContext
	// without ever setting this field, so they are unaffected. Only
	// fs_write/fs_replace/fs_write_lines set it, to an already-
	// normalised non-nil DiskProvider.
	Disk DiskProvider
}

func NewEditTool(
	permissions permission.Service,
	files history.Service,
	filetracker filetracker.Service,
	workingDir string,
) fantasy.AgentTool {
	return fantasy.NewAgentTool(
		EditToolName,
		editDescription,
		func(ctx context.Context, params EditParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			if params.FilePath == "" {
				return fantasy.NewTextErrorResponse("file_path is required"), nil
			}

			params.FilePath = filepathext.SmartJoin(workingDir, params.FilePath)

			if err := toolcore.CheckForbiddenWrite(params.FilePath); err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}
			if _, granted, err := toolcore.AuthorizeNetworkPath(ctx, permissions, workingDir, params.FilePath, EditToolName, "write", call.ID,
				EditPermissionsParams{FilePath: params.FilePath}); err != nil {
				return fantasy.ToolResponse{}, err
			} else if !granted {
				return toolcore.NewPermissionDeniedResponse(), nil
			}

			var response fantasy.ToolResponse
			var err error

			editCtx := EditContext{Ctx: ctx, Permissions: permissions, Files: files, Filetracker: filetracker, WorkingDir: workingDir}

			if params.OldString == "" {
				response, err = CreateNewFile(editCtx, params.FilePath, params.NewString, call)
			} else if params.NewString == "" {
				response, err = DeleteContent(editCtx, params.FilePath, params.OldString, params.ReplaceAll, call)
			} else {
				response, err = ReplaceContent(editCtx, params.FilePath, params.OldString, params.NewString, params.ReplaceAll, call)
			}

			if err != nil {
				return response, err
			}
			if response.IsError {
				return response, nil
			}

			response.Content = fmt.Sprintf("<result>\n%s\n</result>\n", response.Content)
			return response, nil
		},
	)
}

// CreateNewFile creates a file through the legacy edit flow.
func CreateNewFile(edit EditContext, filePath, content string, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	fileInfo, err := os.Stat(filePath)
	if err == nil {
		if fileInfo.IsDir() {
			return fantasy.NewTextErrorResponse(fmt.Sprintf("path is a directory, not a file: %s", filePath)), nil
		}
		return fantasy.NewTextErrorResponse(fmt.Sprintf("file already exists: %s", filePath)), nil
	} else if !os.IsNotExist(err) {
		if regularopen.IsFatalOSFailure(err) {
			return fantasy.ToolResponse{}, fmt.Errorf("failed to access file: %w", err)
		}
		return fantasy.NewTextErrorResponse(fmt.Sprintf(
			"Cannot access %s: %v. The OS rejected this path — common causes are no permission somewhere along the path, a path component that is a file rather than a directory, a name too long for the filesystem, or an invalid character in the name. The file was not created and nothing was written. Try a different path or a corrected form of this one.",
			filePath, err)), nil
	}

	dir := filepath.Dir(filePath)

	sessionID := toolcore.GetSessionFromContext(edit.Ctx)
	if sessionID == "" {
		return fantasy.ToolResponse{}, fmt.Errorf("session ID is required for creating a new file")
	}

	_, additions, removals := diff.GenerateDiff(
		"",
		content,
		strings.TrimPrefix(filePath, edit.WorkingDir),
	)
	shown := toolcore.WriteTarget(edit.WorkingDir, filePath)
	p, err := edit.Permissions.Request(
		edit.Ctx,
		permission.CreatePermissionRequest{
			SessionID:   sessionID,
			Path:        fsext.PathOrPrefix(shown, edit.WorkingDir),
			ToolCallID:  call.ID,
			ToolName:    EditToolName,
			Action:      "write",
			Description: fmt.Sprintf("Create file %s", shown),
			Params: EditPermissionsParams{
				FilePath:   shown,
				OldContent: "",
				NewContent: content,
			},
		},
	)
	if err != nil {
		return fantasy.ToolResponse{}, err
	}
	if !p {
		resp := toolcore.NewPermissionDeniedResponse()
		resp = fantasy.WithResponseMetadata(resp, EditResponseMetadata{
			OldContent: "",
			NewContent: content,
			Additions:  additions,
			Removals:   removals,
		})
		return resp, nil
	}

	if err := toolcore.CheckForbiddenWriteResolved(filePath); err != nil {
		return fantasy.NewTextErrorResponse(err.Error()), nil
	}
	if err = os.MkdirAll(dir, 0o755); err != nil {
		if regularopen.IsFatalOSFailure(err) {
			return fantasy.ToolResponse{}, fmt.Errorf("failed to create parent directories: %w", err)
		}
		return fantasy.NewTextErrorResponse(fmt.Sprintf(
			"Cannot create the parent directory for %s: %v. A path component is a file rather than a directory, the target exists with different permissions, or the OS refused to create it. The file was not created and nothing was written. Try a different path or a corrected form of this one.",
			filePath, err)), nil
	}

	if err := toolcore.CheckForbiddenWriteResolved(filePath); err != nil {
		return fantasy.NewTextErrorResponse(err.Error()), nil
	}
	// Resolve the real destination first: if the path is a link, the rename
	// must land on its target, not replace the link.
	writePath, resolveErr := resolveWriteDestination(filePath)
	if resolveErr != nil {
		return fantasy.NewTextErrorResponse(resolveErr.Error()), nil
	}
	if err := toolcore.CheckForbiddenWriteResolved(writePath); err != nil {
		return fantasy.NewTextErrorResponse(err.Error()), nil
	}
	err = fsext.AtomicRewriteFile(writePath, []byte(content), 0o644)
	if err != nil {
		if regularopen.IsFatalOSFailure(err) {
			return fantasy.ToolResponse{}, fmt.Errorf("failed to write file: %w", err)
		}
		return fantasy.NewTextErrorResponse(fmt.Sprintf(
			"Cannot write %s: %v. The OS refused the final write or rename — the file or a directory along its path is read-only, the target is a directory, or another process holds it. Nothing was changed and the temporary file was cleaned up. Try a different path, or fix the permissions and retry.",
			filePath, err)), nil
	}

	// File can't be in the history so we create a new file history
	_, err = edit.Files.Create(edit.Ctx, sessionID, filePath, "")
	if err != nil {
		// Log error but don't fail the operation
		return fantasy.ToolResponse{}, fmt.Errorf("error creating file history: %w", err)
	}

	// Add the new content to the file history
	_, err = edit.Files.CreateVersion(edit.Ctx, sessionID, filePath, content)
	if err != nil {
		// Log error but don't fail the operation
		slog.Error("Error creating file history version", "error", err)
	}

	edit.Filetracker.RecordRead(edit.Ctx, sessionID, filePath)

	return fantasy.WithResponseMetadata(
		fantasy.NewTextResponse("File created: "+filePath),
		EditResponseMetadata{
			OldContent: "",
			NewContent: content,
			Additions:  additions,
			Removals:   removals,
		},
	), nil
}

// findAndReplace performs a find-and-replace on content. When replaceAll is
// false it requires exactly one match. Returns the new content or an error
// describing why the replacement could not be made.
func FindAndReplace(content, old, new string, replaceAll bool) (string, error) {
	if replaceAll {
		if !strings.Contains(content, old) {
			return "", errEditOldStringNotFound
		}
		return strings.ReplaceAll(content, old, new), nil
	}

	index := strings.Index(content, old)
	if index == -1 {
		return "", errEditOldStringNotFound
	}

	lastIndex := strings.LastIndex(content, old)
	if index != lastIndex {
		return "", errEditMultipleMatches
	}

	return content[:index] + new + content[index+len(old):], nil
}

// commitFileChange writes newContent to filePath, updates the file history,
// and records the read in the file tracker. Callers must convert line
// endings before calling this function. It returns a Go error only for
// contract-level-3 failures — media/resource write errors per
// regularopen.IsFatalOSFailure, or a history-service failure; any other write or
// rename refusal comes back as a level-1 text-error response with a nil
// error, so the model can correct the path and retry. Callers must check
// both returns and hand an error response straight back to the model.
//
// Fork patch (concurrency): uses fsext.AtomicWriteFile (write-to-tmp +
// rename) instead of os.WriteFile so a kill -9 / OOM mid-write cannot leave
// the user's file half-truncated. See CHANGELOG.fork.md (Section 4.I).
func commitFileChange(edit EditContext, sessionID, filePath, oldContent, newContent string) (fantasy.ToolResponse, error) {
	if err := checkDiskWrite(edit.Disk, filePath, true); err != nil {
		return fantasy.NewTextErrorResponse(err.Error()), nil
	}
	// Scoped OS commit: the path was approved after link resolution, so
	// never re-follow a link here (WriteFileApprovedOS writes directly on
	// the approved path, refusing if a link now sits at it). Legacy and
	// injected disks keep the resolving WriteFile; custom disks get the
	// path as is and never touch the host FS.
	var writeErr error
	if edit.Disk != nil && IsOSDisk(edit.Disk) {
		writeErr = WriteFileApprovedOS(edit.Ctx, filePath, []byte(newContent), 0o644)
	} else {
		writeErr = DiskOrOS(edit.Disk).WriteFile(edit.Ctx, filePath, []byte(newContent), 0o644)
	}
	if writeErr != nil {
		if regularopen.IsFatalOSFailure(writeErr) {
			return fantasy.ToolResponse{}, fmt.Errorf("failed to write file: %w", writeErr)
		}
		return fantasy.NewTextErrorResponse(fmt.Sprintf(
			"Cannot write %s: %v. The OS refused the final write or rename — the file or a directory along its path is read-only, the target is a directory, or another process holds it. Nothing was changed and the temporary file was cleaned up. Try a different path, or fix the permissions and retry.",
			filePath, writeErr)), nil
	}

	file, err := edit.Files.GetByPathAndSession(edit.Ctx, filePath, sessionID)
	if err != nil {
		_, err = edit.Files.Create(edit.Ctx, sessionID, filePath, oldContent)
		if err != nil {
			return fantasy.ToolResponse{}, fmt.Errorf("error creating file history: %w", err)
		}
	}
	if file.Content != oldContent {
		// User manually changed the content; store an intermediate version.
		if _, err := edit.Files.CreateVersion(edit.Ctx, sessionID, filePath, oldContent); err != nil {
			slog.Error("Error creating file history version", "error", err)
		}
	}
	if _, err := edit.Files.CreateVersion(edit.Ctx, sessionID, filePath, newContent); err != nil {
		slog.Error("Error creating file history version", "error", err)
	}

	edit.Filetracker.RecordRead(edit.Ctx, sessionID, filePath)
	return fantasy.ToolResponse{}, nil
}

// loadExistingFile stats and reads filePath, validating that it has been
// read by the caller before editing.
//
// Fork merge note: upstream returns a hard error when the file's mtime is
// newer than the last recorded read. In orchestrator mode external
// modifications are normal (other tools, CI regenerators), so instead of
// bailing we warn and refresh the tracker so the edit proceeds.
func loadExistingFile(edit EditContext, filePath, sessionError string) (sessionID, oldContent, raw string, resp fantasy.ToolResponse, err error) {
	sessionID, oldContent, raw, _, resp, err = loadExistingFileWithReadRefresh(edit, filePath, sessionError)
	return sessionID, oldContent, raw, resp, err
}

// loadExistingFileWithReadRefresh returns raw (the file's untouched
// bytes as a string) alongside oldContent, its LF-normalized form; raw
// drives provenance-aware ending splicing at write time.
func loadExistingFileWithReadRefresh(edit EditContext, filePath, sessionError string) (sessionID, oldContent, raw string, readRefreshed bool, resp fantasy.ToolResponse, err error) {
	fileInfo, err := os.Stat(filePath)
	if err != nil {
		if os.IsNotExist(err) {
			return "", "", "", false, fantasy.NewTextErrorResponse(fmt.Sprintf("file not found: %s", filePath)), nil
		}
		if regularopen.IsFatalOSFailure(err) {
			return "", "", "", false, fantasy.ToolResponse{}, fmt.Errorf("failed to access file: %w", err)
		}
		return "", "", "", false, fantasy.NewTextErrorResponse(fmt.Sprintf(
			"Cannot access %s: %v. The OS rejected this path — common causes are no permission somewhere along the path, a path component that is a file rather than a directory, or a name too long for the filesystem. Nothing was read or modified. Try a different path or a corrected form of this one.",
			filePath, err)), nil
	}

	if fileInfo.IsDir() {
		return "", "", "", false, fantasy.NewTextErrorResponse(fmt.Sprintf("path is a directory, not a file: %s", filePath)), nil
	}

	// Size guard first: os.ReadFile allocates the entire file size up
	// front, so the stat's size is the only thing standing between an
	// oversized file and a process-wide fatal OOM. The stat is already in
	// hand, so this costs one comparison.
	if resp, tooLarge := CheckEditFileSize(filePath, fileInfo.Size()); tooLarge {
		return "", "", "", false, resp, nil
	}

	sessionID = toolcore.GetSessionFromContext(edit.Ctx)
	if sessionID == "" {
		return "", "", "", false, fantasy.ToolResponse{}, fmt.Errorf("%s", sessionError)
	}

	lastRead := edit.Filetracker.LastReadTime(edit.Ctx, sessionID, filePath)
	if lastRead.IsZero() {
		return "", "", "", false, fantasy.NewTextErrorResponse("you must read the file before editing it. Use the View tool first"), nil
	}

	modTime := fileInfo.ModTime().Truncate(time.Second)
	if modTime.After(lastRead) {
		readRefreshed = true
		slog.Warn("File was modified externally since last read, proceeding with edit", "file", filePath, "mod_time", modTime.Format(time.RFC3339), "last_read", lastRead.Format(time.RFC3339))
		edit.Filetracker.RecordRead(edit.Ctx, sessionID, filePath)
	}

	content, err := os.ReadFile(filePath)
	if err != nil {
		if regularopen.IsFatalOSFailure(err) {
			return "", "", "", false, fantasy.ToolResponse{}, fmt.Errorf("failed to read file: %w", err)
		}
		return "", "", "", false, fantasy.NewTextErrorResponse(fmt.Sprintf(
			"Cannot read %s: %v. The file was found but could not be read — it may have been locked by another process, or the storage failed mid-read. Nothing was modified. Try the edit again or on a different file.",
			filePath, err)), nil
	}

	raw = string(content)
	oldContent = toLF(raw)
	return sessionID, oldContent, raw, readRefreshed, fantasy.ToolResponse{}, nil
}

// toLF normalizes a model-supplied edit string to LF line endings so
// matching and splicing happen in the normalized domain; raw splicing
// restores the file's own endings when the result is written back.
func toLF(s string) string {
	normalized, _ := fsext.ToUnixLineEndings(s)
	return normalized
}

// DeleteContent removes matching content through the legacy edit flow.
func DeleteContent(edit EditContext, filePath, oldString string, replaceAll bool, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	sessionID, oldContent, raw, readRefreshed, resp, err := loadExistingFileWithReadRefresh(edit, filePath, "session ID is required for deleting content")
	if err != nil {
		return fantasy.ToolResponse{}, err
	}
	if resp.Content != "" || resp.IsError {
		return resp, nil
	}

	writeContent, err := replaceEOLInRaw(raw, toLF(oldString), "", replaceAll)
	if err != nil {
		return editReplacementErrorResponse(err, readRefreshed), nil
	}
	newContent := toLF(writeContent)

	_, additions, removals := diff.GenerateDiff(
		oldContent,
		newContent,
		strings.TrimPrefix(filePath, edit.WorkingDir),
	)

	shown := toolcore.WriteTarget(edit.WorkingDir, filePath)
	p, err := edit.Permissions.Request(
		edit.Ctx,
		permission.CreatePermissionRequest{
			SessionID:   sessionID,
			Path:        fsext.PathOrPrefix(shown, edit.WorkingDir),
			ToolCallID:  call.ID,
			ToolName:    EditToolName,
			Action:      "write",
			Description: fmt.Sprintf("Delete content from file %s", shown),
			Params: EditPermissionsParams{
				FilePath:   shown,
				OldContent: oldContent,
				NewContent: newContent,
			},
		},
	)
	if err != nil {
		return fantasy.ToolResponse{}, err
	}
	if !p {
		resp := toolcore.NewPermissionDeniedResponse()
		resp = fantasy.WithResponseMetadata(resp, EditResponseMetadata{
			OldContent: oldContent,
			NewContent: newContent,
			Additions:  additions,
			Removals:   removals,
		})
		return resp, nil
	}

	if resp, err := commitFileChange(edit, sessionID, filePath, oldContent, writeContent); err != nil {
		return fantasy.ToolResponse{}, err
	} else if resp.IsError {
		return resp, nil
	}

	return fantasy.WithResponseMetadata(
		fantasy.NewTextResponse("Content deleted from file: "+filePath),
		EditResponseMetadata{
			OldContent: oldContent,
			NewContent: writeContent,
			Additions:  additions,
			Removals:   removals,
		},
	), nil
}

// ReplaceContent replaces matching content through the legacy edit flow.
func ReplaceContent(edit EditContext, filePath, oldString, newString string, replaceAll bool, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	sessionID, oldContent, raw, readRefreshed, resp, err := loadExistingFileWithReadRefresh(edit, filePath, "session ID is required for editing a file")
	if err != nil {
		return fantasy.ToolResponse{}, err
	}
	if resp.Content != "" || resp.IsError {
		return resp, nil
	}

	writeContent, err := replaceEOLInRaw(raw, toLF(oldString), toLF(newString), replaceAll)
	if err != nil {
		return editReplacementErrorResponse(err, readRefreshed), nil
	}
	result := toLF(writeContent)
	if result == oldContent {
		const text = "new content is the same as old content. No changes made."
		if readRefreshed {
			return fantasy.NewTextErrorResponse(text), nil
		}
		return editNoWriteResponse(text, "equal_content"), nil
	}

	_, additions, removals := diff.GenerateDiff(
		oldContent,
		result,
		strings.TrimPrefix(filePath, edit.WorkingDir),
	)

	shown := toolcore.WriteTarget(edit.WorkingDir, filePath)
	p, err := edit.Permissions.Request(
		edit.Ctx,
		permission.CreatePermissionRequest{
			SessionID:   sessionID,
			Path:        fsext.PathOrPrefix(shown, edit.WorkingDir),
			ToolCallID:  call.ID,
			ToolName:    EditToolName,
			Action:      "write",
			Description: fmt.Sprintf("Replace content in file %s", shown),
			Params: EditPermissionsParams{
				FilePath:   shown,
				OldContent: oldContent,
				NewContent: result,
			},
		},
	)
	if err != nil {
		return fantasy.ToolResponse{}, err
	}
	if !p {
		resp := toolcore.NewPermissionDeniedResponse()
		resp = fantasy.WithResponseMetadata(resp, EditResponseMetadata{
			OldContent: oldContent,
			NewContent: result,
			Additions:  additions,
			Removals:   removals,
		})
		return resp, nil
	}

	if resp, err := commitFileChange(edit, sessionID, filePath, oldContent, writeContent); err != nil {
		return fantasy.ToolResponse{}, err
	} else if resp.IsError {
		return resp, nil
	}

	return fantasy.WithResponseMetadata(
		fantasy.NewTextResponse("Content replaced in file: "+filePath),
		EditResponseMetadata{
			OldContent: oldContent,
			NewContent: writeContent,
			Additions:  additions,
			Removals:   removals,
		},
	), nil
}

var (
	errEditOldStringNotFound = errors.New("old_string not found in file. Make sure it matches exactly, including whitespace and line breaks")
	errEditMultipleMatches   = errors.New("old_string appears multiple times in the file. Please provide more context to ensure a unique match, or set replace_all to true")
)

// Exported aliases for retained root-package effect tests.
var (
	ErrEditOldStringNotFound = errEditOldStringNotFound
	ErrEditMultipleMatches   = errEditMultipleMatches
)

func EditReplacementErrorResponse(err error, readRefreshed bool) fantasy.ToolResponse {
	return editReplacementErrorResponse(err, readRefreshed)
}

// EditEffectMetadata certifies a native edit/multiedit result before any file write.
type EditEffectMetadata struct {
	EditEffect struct {
		NoWrite bool   `json:"no_write"`
		Reason  string `json:"reason"`
	} `json:"edit_effect"`
}

func editNoWriteResponse(text, reason string) fantasy.ToolResponse {
	var metadata EditEffectMetadata
	metadata.EditEffect.NoWrite = true
	metadata.EditEffect.Reason = reason
	return fantasy.WithResponseMetadata(fantasy.NewTextErrorResponse(text), metadata)
}

func editReplacementErrorResponse(err error, readRefreshed bool) fantasy.ToolResponse {
	if !readRefreshed {
		switch {
		case errors.Is(err, errEditOldStringNotFound):
			return editNoWriteResponse(err.Error(), "missing_old")
		case errors.Is(err, errEditMultipleMatches):
			return editNoWriteResponse(err.Error(), "multiple_matches")
		}
	}
	return fantasy.NewTextErrorResponse(err.Error())
}

// fs_replace is the batch-capable member of the scoped fs_* write family:
// N replace operations across multiple files, one permission request per target,
// per-item outcomes via RunFSBatch, and — for items sharing one file —
// in-order in-memory application with a single atomic write. It reuses
// edit.go's findAndReplace and commitFileChange so matching semantics,
// durability, history and read-tracking behave exactly like the
// single-file edit path.

//go:embed templates/fs_replace.md
var fsReplaceDescription string

type FSReplaceItem struct {
	Path       string `json:"path" description:"File path, absolute or relative to the working directory"`
	OldString  string `json:"old_string" description:"The exact text to replace, including whitespace and line breaks"`
	NewString  string `json:"new_string" description:"The replacement text"`
	ReplaceAll bool   `json:"replace_all,omitempty" description:"Replace every occurrence of old_string (default: exactly one match required)"`
}

type FSReplaceParams struct {
	Items []FSReplaceItem `json:"items" description:"Replace operations. Items sharing one file are applied in order against the same in-memory content and the file is written once"`
}

type FSReplacePermissionsParams struct {
	Paths []string `json:"paths"`
}

const FSReplaceToolName = "fs_replace"

func NewFSReplaceTool(scope permission.FolderScope, permissions permission.Service, files history.Service, filetracker filetracker.Service, workingDir string, disk DiskProvider) fantasy.AgentTool {
	disk = DiskOrOS(disk)
	return fantasy.NewAgentTool(
		FSReplaceToolName,
		fsReplaceDescription,
		func(ctx context.Context, params FSReplaceParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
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
				joined := filepathext.SmartJoin(workingDir, item.Path)
				if err := checkDiskWrite(disk, joined, false); err != nil {
					return fantasy.NewTextErrorResponse(err.Error()), nil
				}
				joinedPaths[i] = joined
			}

			// Every target path is authorized before any batch work, so a denial
			// ends the turn before the runner touches the filesystem.
			p, err := requestFSBatchPermissions(ctx, disk, permissions, sessionID, call.ID, FSReplaceToolName, "write", fmt.Sprintf("replace content in %d files", len(params.Items)), joinedPaths, workingDir, FSReplacePermissionsParams{Paths: joinedPaths})
			if err != nil {
				return fantasy.ToolResponse{}, err
			}
			if !p {
				return toolcore.NewPermissionDeniedResponse(), nil
			}

			resp, err := RunFSBatch(ctx, FSBatch[FSReplaceItem]{
				Tool:       FSReplaceToolName,
				WorkingDir: workingDir,
				Scope:      scope,
				Items:      params.Items,
				Disk:       disk,
				PathOf: func(i FSReplaceItem) string {
					return i.Path
				},
				Preflight: fsReplacePreflight,
				Execute: func(ctx context.Context, group FSBatchGroup[FSReplaceItem]) ([]FSItemOutcome, error) {
					return FSReplaceExecuteGroup(ctx, scope, files, filetracker, workingDir, disk, group)
				},
			})
			return resp, err
		},
	)
}

// fsReplacePreflight resolves each item's operation without touching the
// filesystem: replacing requires an existing file, so the op is always
// replace and existence is checked (as "file not found") during
// execution, which reads the file anyway.
func fsReplacePreflight(_ context.Context, item FSReplaceItem, _ int, _ string) (permission.FileOp, error) {
	return permission.FileOpReplace, nil
}

// FSReplaceExecuteGroup applies every item of one same-path group in
// memory, in order, and writes the file once, so a group is one atomic
// write and one history version regardless of item count.
func FSReplaceExecuteGroup(ctx context.Context, scope permission.FolderScope, files history.Service, filetracker filetracker.Service, workingDir string, disk DiskProvider, group FSBatchGroup[FSReplaceItem]) ([]FSItemOutcome, error) {
	disk = DiskOrOS(disk)
	sessionID := toolcore.GetSessionFromContext(ctx)
	if sessionID == "" {
		return nil, &FSBatchAbortError{Err: errors.New("session_id is required")}
	}

	outcomes := make([]FSItemOutcome, len(group.Items))

	info, statErr := disk.Stat(ctx, group.Path)
	isDir := statErr == nil && info.IsDir()
	switch {
	case errors.Is(statErr, fs.ErrNotExist):
		for i := range outcomes {
			outcomes[i] = FSItemOutcome{
				Status: FSStatusFailed,
				Error:  fmt.Sprintf("file not found: %s", group.Path),
			}
		}
		return outcomes, nil
	case isDir:
		for i := range outcomes {
			outcomes[i] = FSItemOutcome{
				Status: FSStatusFailed,
				Error:  fmt.Sprintf("path is a directory, not a file: %s", group.Path),
			}
		}
		return outcomes, nil
	case statErr != nil:
		if regularopen.IsFatalOSFailure(statErr) {
			return nil, &FSBatchAbortError{Err: fmt.Errorf("failed to access file: %w", statErr)}
		}
		for i := range outcomes {
			outcomes[i] = FSItemOutcome{
				Status: FSStatusFailed,
				Error: fmt.Sprintf("Cannot access %s: %v. The OS rejected this path — common causes are no permission somewhere along the path, a path component that is a file rather than a directory, or a name too long for the filesystem. Nothing was read or modified. Try a different path or a corrected form of this one.",
					group.Path, statErr),
			}
		}
		return outcomes, nil
	}

	if resp, tooLarge := CheckEditFileSize(group.Path, info.Size()); tooLarge {
		for i := range outcomes {
			outcomes[i] = FSItemOutcome{Status: FSStatusFailed, Error: resp.Content}
		}
		return outcomes, nil
	}

	lastRead := filetracker.LastReadTime(ctx, sessionID, group.Path)
	if lastRead.IsZero() {
		notRead := "you must read the file before replacing content in it. Use the fs_read tool first"
		// When the scope for this call lacks the read op, the generic
		// read-before-write advice is impossible to follow, so the
		// error must say the scope itself makes it unachievable.
		if scope.Check(group.Path, permission.FileOpRead) != nil {
			notRead = "the folder scope for this call grants replace but not read, so the file can never be read first — this item can never succeed under the current scope"
		}
		for i := range outcomes {
			outcomes[i] = FSItemOutcome{Status: FSStatusFailed, Error: notRead}
		}
		return outcomes, nil
	}

	modTime := info.ModTime().Truncate(time.Second)
	if modTime.After(lastRead) {
		slog.Warn("File was modified externally since last read, proceeding with replace", "file", group.Path, "mod_time", modTime.Format(time.RFC3339), "last_read", lastRead.Format(time.RFC3339))
		filetracker.RecordRead(ctx, sessionID, group.Path)
	}

	content, readErr := disk.ReadFile(ctx, group.Path)
	if readErr != nil {
		if regularopen.IsFatalOSFailure(readErr) {
			return nil, &FSBatchAbortError{Err: fmt.Errorf("failed to read file: %w", readErr)}
		}
		for i := range outcomes {
			outcomes[i] = FSItemOutcome{
				Status: FSStatusFailed,
				Error: fmt.Sprintf("Cannot read %s: %v. The file was found but could not be read — it may have been locked by another process, or the storage failed mid-read. Nothing was modified. Try the replace again or on a different file.",
					group.Path, readErr),
			}
		}
		return outcomes, nil
	}
	raw := string(content)
	oldContent := toLF(raw)

	current := raw
	for i, member := range group.Items {
		if member.Item.OldString == "" {
			outcomes[i] = FSItemOutcome{
				Status: FSStatusFailed,
				Error:  "old_string cannot be empty for content replacement",
			}
			continue
		}
		before := toLF(current)
		newRaw, err := replaceEOLInRaw(current, toLF(member.Item.OldString), toLF(member.Item.NewString), member.Item.ReplaceAll)
		if err != nil {
			outcomes[i] = FSItemOutcome{Status: FSStatusFailed, Error: err.Error()}
			continue
		}
		after := toLF(newRaw)
		if after == before {
			outcomes[i] = FSItemOutcome{
				Status: FSStatusFailed,
				Error:  "new content is the same as old content. No changes made.",
			}
			continue
		}
		diffText, additions, removals := diff.GenerateDiff(
			before, after, strings.TrimPrefix(group.Path, workingDir))
		outcomes[i] = FSItemOutcome{
			Status:    FSStatusOK,
			Additions: additions,
			Removals:  removals,
			Diff:      capFSDiff(diffText),
		}
		current = newRaw
	}

	// Nothing changed: every item already failed, so the disk must
	// stay untouched and no write is issued.
	if toLF(current) == oldContent {
		return outcomes, nil
	}

	writeContent := current

	editCtx := EditContext{
		Ctx:         ctx,
		Permissions: nil,
		Files:       files,
		Filetracker: filetracker,
		WorkingDir:  workingDir,
		Disk:        disk,
	}
	resp, err := commitFileChange(editCtx, sessionID, group.Path, oldContent, writeContent)
	if err != nil {
		// commitFileChange only returns an error for level-3
		// failures: a fatal write error or a history-service
		// failure.
		return nil, &FSBatchAbortError{Err: err}
	}
	if resp.IsError {
		// One atomic write per group: a refusal to write fails the
		// whole group, so every ok item is downgraded.
		for i := range outcomes {
			if outcomes[i].Status == FSStatusOK {
				outcomes[i] = FSItemOutcome{Status: FSStatusFailed, Error: resp.Content}
			}
		}
	}
	return outcomes, nil
}
