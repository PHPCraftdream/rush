package fs

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/PHPCraftdream/rush/internal/agent/tools/toolcore"

	"github.com/PHPCraftdream/rush/internal/agent/tools/regularopen"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/safety/permission"
	"github.com/PHPCraftdream/rush/internal/kit/fs/filepathext"
	"github.com/PHPCraftdream/rush/internal/kit/fs/fsext"
	"github.com/PHPCraftdream/rush/internal/kit/text/diff"
	"github.com/PHPCraftdream/rush/internal/store/filetracker"
	"github.com/PHPCraftdream/rush/internal/store/history"
)

// Fork patch (concurrency): both file writes in this file
// (ProcessMultiEditWithCreation, ProcessMultiEditExistingFile) use
// fsext.AtomicWriteFile (write-to-tmp + rename) instead of
// os.WriteFile so a kill -9 / OOM mid-write cannot leave the user's
// file half-truncated. See CHANGELOG.fork.md (Section 4.I).

type MultiEditOperation struct {
	OldString  string `json:"old_string" description:"The text to replace"`
	NewString  string `json:"new_string" description:"The text to replace it with"`
	ReplaceAll bool   `json:"replace_all,omitempty" description:"Replace all occurrences of old_string (default false)."`
}

type MultiEditParams struct {
	FilePath string               `json:"file_path" description:"The absolute path to the file to modify"`
	Edits    []MultiEditOperation `json:"edits" description:"Array of edit operations to perform sequentially on the file"`
}

type MultiEditPermissionsParams struct {
	FilePath   string `json:"file_path"`
	OldContent string `json:"old_content,omitempty"`
	NewContent string `json:"new_content,omitempty"`
}

type FailedEdit struct {
	Index int                `json:"index"`
	Error string             `json:"error"`
	Edit  MultiEditOperation `json:"edit"`
}

type MultiEditResponseMetadata struct {
	Additions    int          `json:"additions"`
	Removals     int          `json:"removals"`
	OldContent   string       `json:"old_content,omitempty"`
	NewContent   string       `json:"new_content,omitempty"`
	EditsApplied int          `json:"edits_applied"`
	EditsFailed  []FailedEdit `json:"edits_failed,omitempty"`
}

const MultiEditToolName = "multiedit"

//go:embed templates/multiedit.md
var multieditDescription string

func NewMultiEditTool(
	permissions permission.Service,
	files history.Service,
	filetracker filetracker.Service,
	workingDir string,
) fantasy.AgentTool {
	return fantasy.NewAgentTool(
		MultiEditToolName,
		multieditDescription,
		func(ctx context.Context, params MultiEditParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			if params.FilePath == "" {
				return fantasy.NewTextErrorResponse("file_path is required"), nil
			}

			if len(params.Edits) == 0 {
				return fantasy.NewTextErrorResponse("at least one edit operation is required"), nil
			}

			params.FilePath = filepathext.SmartJoin(workingDir, params.FilePath)

			if err := toolcore.CheckForbiddenWrite(params.FilePath); err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}

			// Validate all edits before applying any
			if err := validateEdits(params.Edits); err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}
			if _, granted, err := toolcore.AuthorizeNetworkPath(ctx, permissions, workingDir, params.FilePath, MultiEditToolName, "write", call.ID,
				MultiEditPermissionsParams{FilePath: params.FilePath}); err != nil {
				return fantasy.ToolResponse{}, err
			} else if !granted {
				return toolcore.NewPermissionDeniedResponse(), nil
			}

			var response fantasy.ToolResponse
			var err error

			editCtx := EditContext{Ctx: ctx, Permissions: permissions, Files: files, Filetracker: filetracker, WorkingDir: workingDir}
			// Handle file creation case (first edit has empty old_string)
			if len(params.Edits) > 0 && params.Edits[0].OldString == "" {
				response, err = ProcessMultiEditWithCreation(editCtx, params, call)
			} else {
				response, err = ProcessMultiEditExistingFile(editCtx, params, call)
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

func validateEdits(edits []MultiEditOperation) error {
	for i, edit := range edits {
		// Only the first edit can have empty old_string (for file creation)
		if i > 0 && edit.OldString == "" {
			return fmt.Errorf("edit %d: only the first edit can have empty old_string (for file creation)", i+1)
		}
	}
	return nil
}

// applyEditsToRaw applies edits sequentially to raw, the current raw
// (ending-bearing) content: each op is matched against the LF-
// normalized view and spliced back with exact provenance, so untouched
// endings stay byte-exact per op. startIndex is the 0-based index of
// edits[0] within the original params.Edits slice, used to report
// accurate failure indices when only a sub-slice of edits is passed in
// (e.g. file-creation mode skips the first edit, which was already
// consumed to seed the content).
func applyEditsToRaw(raw string, edits []MultiEditOperation, startIndex int) (string, []FailedEdit) {
	var failedEdits []FailedEdit
	current := raw
	for i, edit := range edits {
		newRaw, err := ApplyEditToRaw(current, edit)
		if err != nil {
			failedEdits = append(failedEdits, FailedEdit{
				Index: startIndex + i + 1,
				Error: err.Error(),
				Edit:  edit,
			})
			continue
		}
		current = newRaw
	}
	return current, failedEdits
}

// ProcessMultiEditWithCreation applies edits to a newly created file.
func ProcessMultiEditWithCreation(edit EditContext, params MultiEditParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	// First edit creates the file
	firstEdit := params.Edits[0]
	if firstEdit.OldString != "" {
		return fantasy.NewTextErrorResponse("first edit must have empty old_string for file creation"), nil
	}

	// Check if file already exists
	if _, err := os.Stat(params.FilePath); err == nil {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("file already exists: %s", params.FilePath)), nil
	} else if !os.IsNotExist(err) {
		if regularopen.IsFatalOSFailure(err) {
			return fantasy.ToolResponse{}, fmt.Errorf("failed to access file: %w", err)
		}
		return fantasy.NewTextErrorResponse(fmt.Sprintf(
			"Cannot access %s: %v. The OS rejected this path — common causes are no permission somewhere along the path, a path component that is a file rather than a directory, a name too long for the filesystem, or an invalid character in the name. The file was not created and nothing was written. Try a different path or a corrected form of this one.",
			params.FilePath, err)), nil
	}

	dir := filepath.Dir(params.FilePath)
	if err := toolcore.CheckProtectedWrite(dir); err != nil {
		return fantasy.NewTextErrorResponse(err.Error()), nil
	}

	// Start with the seed content from the first edit and apply the
	// remaining edits per op in the raw domain, so the seed's own line
	// endings are normalized only for matching and restored exactly.
	currentContent, failedEdits := applyEditsToRaw(firstEdit.NewString, params.Edits[1:], 1)

	// Get session and message IDs
	sessionID := toolcore.GetSessionFromContext(edit.Ctx)
	if sessionID == "" {
		return fantasy.ToolResponse{}, fmt.Errorf("session ID is required for creating a new file")
	}

	// Check permissions
	_, additions, removals := diff.GenerateDiff("", currentContent, strings.TrimPrefix(params.FilePath, edit.WorkingDir))

	editsApplied := len(params.Edits) - len(failedEdits)
	shown := toolcore.WriteTarget(edit.WorkingDir, params.FilePath)
	var description string
	if len(failedEdits) > 0 {
		description = fmt.Sprintf("Create file %s with %d of %d edits (%d failed)", shown, editsApplied, len(params.Edits), len(failedEdits))
	} else {
		description = fmt.Sprintf("Create file %s with %d edits", shown, editsApplied)
	}
	p, err := edit.Permissions.Request(edit.Ctx, permission.CreatePermissionRequest{
		SessionID:   sessionID,
		Path:        fsext.PathOrPrefix(shown, edit.WorkingDir),
		ToolCallID:  call.ID,
		ToolName:    MultiEditToolName,
		Action:      "write",
		Description: description,
		Params: MultiEditPermissionsParams{
			FilePath:   shown,
			OldContent: "",
			NewContent: currentContent,
		},
	})
	if err != nil {
		return fantasy.ToolResponse{}, err
	}
	if !p {
		resp := toolcore.NewPermissionDeniedResponse()
		resp = fantasy.WithResponseMetadata(resp, MultiEditResponseMetadata{
			OldContent:   "",
			NewContent:   currentContent,
			Additions:    additions,
			Removals:     removals,
			EditsApplied: editsApplied,
			EditsFailed:  failedEdits,
		})
		return resp, nil
	}

	if err := os.MkdirAll(dir, 0o755); err != nil {
		if regularopen.IsFatalOSFailure(err) {
			return fantasy.ToolResponse{}, fmt.Errorf("failed to create parent directories: %w", err)
		}
		return fantasy.NewTextErrorResponse(fmt.Sprintf(
			"Cannot create the parent directory for %s: %v. A path component is a file rather than a directory, the target exists with different permissions, or the OS refused to create it. The file was not created and nothing was written. Try a different path or a corrected form of this one.",
			params.FilePath, err)), nil
	}

	// Write the file. Resolve the real destination first: if the path is a
	// link, the rename must land on its target, not replace the link.
	if err := toolcore.CheckForbiddenWriteResolved(params.FilePath); err != nil {
		return fantasy.NewTextErrorResponse(err.Error()), nil
	}
	writePath, resolveErr := resolveWriteDestination(params.FilePath)
	if resolveErr != nil {
		return fantasy.NewTextErrorResponse(resolveErr.Error()), nil
	}
	if err := toolcore.CheckForbiddenWriteResolved(writePath); err != nil {
		return fantasy.NewTextErrorResponse(err.Error()), nil
	}
	err = fsext.AtomicCreateFile(writePath, []byte(currentContent), 0o644)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return staleCreateRefusal(params.FilePath), nil
		}
		if regularopen.IsFatalOSFailure(err) {
			return fantasy.ToolResponse{}, fmt.Errorf("failed to write file: %w", err)
		}
		return fantasy.NewTextErrorResponse(fmt.Sprintf(
			"Cannot write %s: %v. The OS refused the final write or rename — the file or a directory along its path is read-only, the target is a directory, or another process holds it. Nothing was changed and the temporary file was cleaned up. Try a different path, or fix the permissions and retry.",
			params.FilePath, err)), nil
	}

	if resp := recordFileChangeHistory(edit.Ctx, edit.Files, edit.Filetracker, sessionID, params.FilePath, "", currentContent); resp.IsError {
		return resp, nil
	}

	var message string
	if len(failedEdits) > 0 {
		message = fmt.Sprintf("File created with %d of %d edits: %s (%d edit(s) failed)", editsApplied, len(params.Edits), params.FilePath, len(failedEdits))
	} else {
		message = fmt.Sprintf("File created with %d edits: %s", len(params.Edits), params.FilePath)
	}

	return fantasy.WithResponseMetadata(
		fantasy.NewTextResponse(message),
		MultiEditResponseMetadata{
			OldContent:   "",
			NewContent:   currentContent,
			Additions:    additions,
			Removals:     removals,
			EditsApplied: editsApplied,
			EditsFailed:  failedEdits,
		},
	), nil
}

// ProcessMultiEditExistingFile applies edits to an existing file.
func ProcessMultiEditExistingFile(edit EditContext, params MultiEditParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	sessionID, oldContent, raw, readRefreshed, resp, err := loadExistingFileWithReadRefresh(edit, params.FilePath, "session ID is required for editing a file")
	if err != nil {
		return fantasy.ToolResponse{}, err
	}
	if resp.Content != "" || resp.IsError {
		return resp, nil
	}

	currentContent, failedEdits := applyEditsToRaw(raw, params.Edits, 0)

	// Check if content actually changed (normalized view)
	if toLF(currentContent) == oldContent {
		metadata := struct {
			MultiEditResponseMetadata
			*EditEffectMetadata
		}{
			MultiEditResponseMetadata: MultiEditResponseMetadata{
				EditsApplied: 0,
				EditsFailed:  failedEdits,
			},
		}
		if !readRefreshed {
			metadata.EditEffectMetadata = &EditEffectMetadata{}
			metadata.EditEffect.NoWrite = true
			metadata.EditEffect.Reason = "unchanged_content"
		}
		return fantasy.WithResponseMetadata(
			fantasy.NewTextErrorResponse(fmt.Sprintf("no changes made; %d edit operation(s) failed", len(failedEdits))),
			metadata,
		), nil
	}

	// Generate diff and check permissions
	_, additions, removals := diff.GenerateDiff(oldContent, toLF(currentContent), strings.TrimPrefix(params.FilePath, edit.WorkingDir))

	editsApplied := len(params.Edits) - len(failedEdits)
	shown := toolcore.WriteTarget(edit.WorkingDir, params.FilePath)
	var description string
	if len(failedEdits) > 0 {
		description = fmt.Sprintf("Apply %d of %d edits to file %s (%d failed)", editsApplied, len(params.Edits), shown, len(failedEdits))
	} else {
		description = fmt.Sprintf("Apply %d edits to file %s", editsApplied, shown)
	}
	p, err := edit.Permissions.Request(edit.Ctx, permission.CreatePermissionRequest{
		SessionID:   sessionID,
		Path:        fsext.PathOrPrefix(shown, edit.WorkingDir),
		ToolCallID:  call.ID,
		ToolName:    MultiEditToolName,
		Action:      "write",
		Description: description,
		Params: MultiEditPermissionsParams{
			FilePath:   shown,
			OldContent: oldContent,
			NewContent: currentContent,
		},
	})
	if err != nil {
		return fantasy.ToolResponse{}, err
	}
	if !p {
		resp := toolcore.NewPermissionDeniedResponse()
		resp = fantasy.WithResponseMetadata(resp, MultiEditResponseMetadata{
			OldContent:   oldContent,
			NewContent:   currentContent,
			Additions:    additions,
			Removals:     removals,
			EditsApplied: editsApplied,
			EditsFailed:  failedEdits,
		})
		return resp, nil
	}

	writeContent := currentContent

	if resp, err := commitFileChange(edit, sessionID, params.FilePath, raw, writeContent); err != nil {
		return fantasy.ToolResponse{}, err
	} else if resp.IsError {
		return resp, nil
	}

	var message string
	if len(failedEdits) > 0 {
		message = fmt.Sprintf("Applied %d of %d edits to file: %s (%d edit(s) failed)", editsApplied, len(params.Edits), params.FilePath, len(failedEdits))
	} else {
		message = fmt.Sprintf("Applied %d edits to file: %s", len(params.Edits), params.FilePath)
	}

	return fantasy.WithResponseMetadata(
		fantasy.NewTextResponse(message),
		MultiEditResponseMetadata{
			OldContent:   oldContent,
			NewContent:   writeContent,
			Additions:    additions,
			Removals:     removals,
			EditsApplied: editsApplied,
			EditsFailed:  failedEdits,
		},
	), nil
}

// ApplyEditToContent applies one edit operation to LF-normalized
// content, returning normalized content (matching is ending-blind;
// callers that write files use ApplyEditToRaw instead).
func ApplyEditToContent(content string, edit MultiEditOperation) (string, error) {
	if edit.OldString == "" && edit.NewString == "" {
		return content, nil
	}

	if edit.OldString == "" {
		return "", fmt.Errorf("old_string cannot be empty for content replacement")
	}

	return FindAndReplace(content, toLF(edit.OldString), toLF(edit.NewString), edit.ReplaceAll)
}

// replaceEOLInRaw applies one LF-normalized op to raw, ending-bearing
// content via fsext.ReplaceEOL, mapping its sentinel errors to the
// edit tool's user-facing errors.
func replaceEOLInRaw(raw, old, new string, replaceAll bool) (string, error) {
	out, err := fsext.ReplaceEOL(raw, old, new, replaceAll)
	switch {
	case errors.Is(err, fsext.ErrOldStringNotFound):
		return "", errEditOldStringNotFound
	case errors.Is(err, fsext.ErrMultipleMatches):
		return "", errEditMultipleMatches
	}
	return out, err
}

// ApplyEditToRaw applies one edit operation to raw, ending-bearing
// content and returns raw content: the op is matched against the LF
// view and spliced back with exact provenance, preserving every byte
// outside the matched span and restoring the file's local endings
// inside it.
func ApplyEditToRaw(raw string, edit MultiEditOperation) (string, error) {
	if edit.OldString == "" && edit.NewString == "" {
		return raw, nil
	}

	if edit.OldString == "" {
		return "", fmt.Errorf("old_string cannot be empty for content replacement")
	}

	return replaceEOLInRaw(raw, toLF(edit.OldString), toLF(edit.NewString), edit.ReplaceAll)
}

// Fork patch (concurrency): the file write at the bottom of NewWriteTool
// uses fsext.AtomicWriteFile (write-to-tmp + rename) instead of
// os.WriteFile so a kill -9 / OOM mid-write cannot leave the user's
// file half-truncated. See CHANGELOG.fork.md (Section 4.I).

//go:embed templates/write.md
var writeDescription string

type WriteParams struct {
	FilePath    string `json:"file_path" description:"The path to the file to write"`
	Content     string `json:"content" description:"The content to write to the file"`
	AllowShrink bool   `json:"allow_shrink,omitempty" description:"Set true only to deliberately replace a large existing file with much smaller content (write is refused otherwise: use edit for partial changes)"`
}

type WritePermissionsParams struct {
	FilePath   string `json:"file_path"`
	OldContent string `json:"old_content,omitempty"`
	NewContent string `json:"new_content,omitempty"`
}

type WriteResponseMetadata struct {
	Diff      string `json:"diff"`
	Additions int    `json:"additions"`
	Removals  int    `json:"removals"`
}

func recordFileChangeHistory(ctx context.Context, files history.Service, tracker filetracker.Service, sessionID, filePath, oldContent, newContent string) fantasy.ToolResponse {
	tracker.RecordRead(ctx, sessionID, filePath)
	file, err := files.GetByPathAndSession(ctx, filePath, sessionID)
	if errors.Is(err, sql.ErrNoRows) {
		file, err = files.Create(ctx, sessionID, filePath, oldContent)
	}
	if err != nil {
		return historyWriteFailure(err)
	}
	if file.Content != oldContent {
		if _, err := files.CreateVersion(ctx, sessionID, filePath, oldContent); err != nil {
			return historyWriteFailure(err)
		}
	}
	if _, err := files.CreateVersion(ctx, sessionID, filePath, newContent); err != nil {
		return historyWriteFailure(err)
	}
	return fantasy.ToolResponse{}
}

func historyWriteFailure(err error) fantasy.ToolResponse {
	slog.Error("File changed on disk, but history was not saved", "error", err)
	return fantasy.NewTextErrorResponse(fmt.Sprintf("File changed on disk, but history was not saved: %v", err))
}

const WriteToolName = "write"

func NewWriteTool(
	permissions permission.Service,
	files history.Service,
	filetracker filetracker.Service,
	workingDir string,
) fantasy.AgentTool {
	return fantasy.NewAgentTool(
		WriteToolName,
		writeDescription,
		func(ctx context.Context, params WriteParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			if params.FilePath == "" {
				return fantasy.NewTextErrorResponse("file_path is required"), nil
			}

			sessionID := toolcore.GetSessionFromContext(ctx)
			if sessionID == "" {
				return fantasy.ToolResponse{}, fmt.Errorf("session_id is required")
			}

			filePath := filepathext.SmartJoin(workingDir, params.FilePath)

			if err := toolcore.CheckForbiddenWrite(filePath); err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}
			if _, granted, err := toolcore.AuthorizeNetworkPath(ctx, permissions, workingDir, filePath, WriteToolName, "write", call.ID,
				WritePermissionsParams{FilePath: filePath}); err != nil {
				return fantasy.ToolResponse{}, err
			} else if !granted {
				return toolcore.NewPermissionDeniedResponse(), nil
			}

			fileInfo, err := os.Stat(filePath)
			oldContent := ""
			fileExisted := err == nil
			if err == nil {
				if fileInfo.IsDir() {
					return fantasy.NewTextErrorResponse(fmt.Sprintf("Path is a directory, not a file: %s", filePath)), nil
				}
				if resp, tooLarge := CheckEditFileSize(filePath, fileInfo.Size()); tooLarge {
					return resp, nil
				}
				oldBytes, readErr := os.ReadFile(filePath)
				if readErr != nil {
					if regularopen.IsFatalOSFailure(readErr) {
						return fantasy.ToolResponse{}, fmt.Errorf("error reading file: %w", readErr)
					}
					return fantasy.NewTextErrorResponse(fmt.Sprintf(
						"Cannot read %s: %v. Nothing was written. Try again or use a different file.", filePath, readErr)), nil
				}
				oldContent = string(oldBytes)
				if oldContent == params.Content {
					return fantasy.NewTextErrorResponse(fmt.Sprintf("File %s already contains the exact content. No changes made.", filePath)), nil
				}
				if !params.AllowShrink && WriteWouldShrinkFile(len(oldBytes), len(params.Content)) {
					return fantasy.NewTextErrorResponse(WriteShrinkRefusal(WriteToolName, "edit or multiedit", filePath, len(oldBytes), len(params.Content))), nil
				}
				modTime := fileInfo.ModTime().Truncate(time.Second)
				lastRead := filetracker.LastReadTime(ctx, sessionID, filePath)
				if modTime.After(lastRead) {
					slog.Warn("File was modified externally since last read, proceeding with write", "file", filePath, "mod_time", modTime.Format(time.RFC3339), "last_read", lastRead.Format(time.RFC3339))
					filetracker.RecordRead(ctx, sessionID, filePath)
				}
			} else if !os.IsNotExist(err) {
				if regularopen.IsFatalOSFailure(err) {
					return fantasy.ToolResponse{}, fmt.Errorf("error checking file: %w", err)
				}
				return fantasy.NewTextErrorResponse(fmt.Sprintf(
					"Cannot access %s: %v. The OS rejected this path — common causes are no permission somewhere along the path, a path component that is a file rather than a directory, or an invalid character in the name. Nothing was written. Try a different path or a corrected form of this one.",
					filePath, err)), nil
			}

			dir := filepath.Dir(filePath)
			diff, additions, removals := diff.GenerateDiff(
				oldContent,
				params.Content,
				strings.TrimPrefix(filePath, workingDir),
			)

			shown := toolcore.WriteTarget(workingDir, filePath)
			p, err := permissions.Request(
				ctx,
				permission.CreatePermissionRequest{
					SessionID:   sessionID,
					Path:        fsext.PathOrPrefix(shown, workingDir),
					ToolCallID:  call.ID,
					ToolName:    WriteToolName,
					Action:      "write",
					Description: fmt.Sprintf("Create file %s", shown),
					Params: WritePermissionsParams{
						FilePath:   shown,
						OldContent: oldContent,
						NewContent: params.Content,
					},
				},
			)
			if err != nil {
				return fantasy.ToolResponse{}, err
			}
			if !p {
				resp := toolcore.NewPermissionDeniedResponse()
				resp = fantasy.WithResponseMetadata(resp, WriteResponseMetadata{
					Diff:      diff,
					Additions: additions,
					Removals:  removals,
				})
				return resp, nil
			}

			if err := toolcore.CheckProtectedWrite(dir); err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}
			if err = os.MkdirAll(dir, 0o755); err != nil {
				if regularopen.IsFatalOSFailure(err) {
					return fantasy.ToolResponse{}, fmt.Errorf("error creating directory: %w", err)
				}
				return fantasy.NewTextErrorResponse(fmt.Sprintf(
					"Cannot create the parent directory for %s: %v. A path component is a file rather than a directory, the target exists with different permissions, or the OS refused to create it. Nothing was written. Try a different path or a corrected form of this one.",
					filePath, err)), nil
			}

			// Re-resolve links after permission so the atomic commit targets the approved real destination.
			if err := toolcore.CheckForbiddenWriteResolved(filePath); err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}
			writePath, resolveErr := resolveWriteDestination(filePath)
			if resolveErr != nil {
				return fantasy.NewTextErrorResponse(resolveErr.Error()), nil
			}
			if err = toolcore.CheckForbiddenWriteResolved(writePath); err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}
			if fileExisted {
				if !holdsContent(writePath, oldContent) {
					return fantasy.NewTextErrorResponse(fmt.Sprintf("Cannot write %s: the file changed after permission was requested. Read the current file and retry.", filePath)), nil
				}
				err = fsext.AtomicRewriteFile(writePath, []byte(params.Content), 0o644)
			} else {
				err = fsext.AtomicCreateFile(writePath, []byte(params.Content), 0o644)
				if errors.Is(err, fs.ErrExist) {
					return staleCreateRefusal(filePath), nil
				}
			}
			if err != nil {
				if regularopen.IsFatalOSFailure(err) {
					return fantasy.ToolResponse{}, fmt.Errorf("error writing file: %w", err)
				}
				return fantasy.NewTextErrorResponse(fmt.Sprintf(
					"Cannot write %s: %v. The OS refused the final write or rename — the file or a directory along its path is read-only, the target is a directory, or another process holds it. Nothing was changed and the temporary file was cleaned up. Try a different path, or fix the permissions and retry.",
					filePath, err)), nil
			}

			if resp := recordFileChangeHistory(ctx, files, filetracker, sessionID, filePath, oldContent, params.Content); resp.IsError {
				return resp, nil
			}

			result := fmt.Sprintf("File successfully written: %s", filePath)
			result = fmt.Sprintf("<result>\n%s\n</result>", result)
			return fantasy.WithResponseMetadata(
				fantasy.NewTextResponse(result),
				WriteResponseMetadata{
					Diff:      diff,
					Additions: additions,
					Removals:  removals,
				},
			), nil
		},
	)
}

// A worker replaced a 100-line registry document with one table row through
// write, silently (session wbgfix1, 2026-10-05): write has no "partial" mode, so
// a model that means a surgical change but sends only the changed part destroys
// the file. A write that would shrink an existing non-trivial file to a
// fraction of its size is refused unless the caller says it is deliberate.
const (
	// writeShrinkMinOldBytes: smaller files are cheap to recreate, never guarded.
	writeShrinkMinOldBytes = 2048
	// writeShrinkRatio: the new content must be at least 1/writeShrinkRatio of the
	// old size (a 75% reduction trips the guard).
	writeShrinkRatio = 4
)

// maxWriteDestinationHops bounds the LINK follows in resolveWriteDestination;
// ordinary path components are unbounded.
const maxWriteDestinationHops = 40

// splitAfterVolume splits s into the components after its volume prefix
// ("" on Unix), dropping the leading separator.
func splitAfterVolume(s string) []string {
	vol := filepath.VolumeName(s)
	return strings.Split(strings.TrimPrefix(s[len(vol):], string(filepath.Separator)), string(filepath.Separator))
}

// resolveWriteDestination resolves the real file an atomic write must land on.
// A path through a link resolves to the link's target, even when the target
// does not exist yet (dangling link), so the rename cannot replace the link.
// On failure it returns an error instead of a path: renaming over the caller's
// path would silently replace a link with a regular file. A relative link
// target is joined against the RESOLVED directory that physically contains
// the link (kernel semantics: alias -> real/sub, then real/sub/link -> ../x
// lands on real/x, never workspace/x), and internal ".." of a target stay
// components until they are processed physically, one step at a time. The
// caller must run toolcore.CheckForbiddenWriteResolved on the result.
func resolveWriteDestination(path string) (string, error) {
	abs, absErr := filepath.Abs(filepath.Clean(path))
	if absErr != nil {
		return "", fmt.Errorf("cannot resolve write destination %q: %w", path, absErr)
	}
	path = abs
	if resolved, err := fsext.EvalLinks(path); err == nil {
		return filepath.Clean(resolved), nil
	}
	// Some element is missing (or a chain could not be evaluated): follow
	// links element by element. physical is the longest prefix whose every
	// element has been resolved to its real location; remaining holds the
	// components not yet examined.
	sep := string(filepath.Separator)
	remaining := splitAfterVolume(path)
	physical := filepath.VolumeName(path) + sep
	links := 0
	for len(remaining) > 0 {
		if remaining[0] == ".." {
			// Process ".." physically: the parent of the resolved prefix.
			physical = filepath.Dir(physical)
			remaining = remaining[1:]
			continue
		}
		next := filepath.Join(physical, remaining[0])
		info, err := os.Lstat(next)
		if err != nil {
			if os.IsNotExist(err) {
				// Refuse when a ".." still follows a missing component: the
				// kernel would fail the path, and Clean here would cancel
				// the miss lexically.
				dots := false
				for _, r := range remaining[1:] {
					if r == ".." {
						dots = true
						break
					}
				}
				if !dots {
					// Nothing left to examine is a link or "..": the path
					// itself is the destination.
					// Scope rules compare names: expand Windows 8.3
					// aliases in the part that exists.
					if long, err := filepath.EvalSymlinks(physical); err == nil {
						physical = long
					}
					return filepath.Clean(
						filepath.Join(append([]string{physical}, remaining...)...)), nil
				}
			}
			break
		}
		if info.Mode()&(os.ModeSymlink|os.ModeIrregular) == 0 {
			if !info.IsDir() && len(remaining) > 1 {
				break
			}
			physical = next
			remaining = remaining[1:]
			continue
		}
		links++
		if links > maxWriteDestinationHops {
			break
		}
		link, err := os.Readlink(next)
		if err != nil {
			break
		}
		link = filepath.FromSlash(link)
		if !filepath.IsAbs(link) && strings.HasPrefix(link, sep) {
			// Windows drive-relative (\x): root on the current volume.
			link = filepath.VolumeName(physical) + link
		}
		if !filepath.IsAbs(link) {
			// Relative to the RESOLVED parent of the link. Concatenate
			// WITHOUT Clean so internal ".." stay components until each is
			// processed physically.
			link = physical + sep + link
		}
		// An absolute target restarts resolution from its own volume root,
		// never from the prefix reached through the link.
		remaining = append(splitAfterVolume(link), remaining[1:]...)
		physical = filepath.VolumeName(link) + sep
	}
	return "", fmt.Errorf("cannot resolve write destination %q; refusing to write so the rename cannot replace a symbolic link", path)
}

func WriteWouldShrinkFile(oldBytes, newBytes int) bool {
	return oldBytes >= writeShrinkMinOldBytes && newBytes*writeShrinkRatio < oldBytes
}

// WriteShrinkRefusal is the refusal text; partialTools names the partial-edit
// tools of the toolset the caller is in (write's differ from fs_write's).
func WriteShrinkRefusal(tool, partialTools, path string, oldBytes, newBytes int) string {
	return fmt.Sprintf(
		"Refusing to replace %s (%d bytes) with %d bytes of content: %s overwrites the WHOLE file, so sending only the changed part would delete the rest. "+
			"For a partial change use %s; if you really mean to replace the file with this much smaller content, repeat the call with allow_shrink=true. Nothing was written.",
		path, oldBytes, newBytes, tool, partialTools)
}

// holdsContent reports whether path still is the regular file with content. The
// size is compared first: a changed file may be huge, or a pipe that blocks.
func holdsContent(path, content string) bool {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() != int64(len(content)) {
		return false
	}
	current, err := os.ReadFile(path)
	return err == nil && string(current) == content
}
