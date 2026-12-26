package toolcore

import (
	"bytes"
	"context"
	"fmt"
	"html/template"
	"io/fs"
	"time"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/safety/permission"
	"github.com/PHPCraftdream/rush/internal/kit/fs/fsext"
	"github.com/PHPCraftdream/rush/internal/kit/fs/writescope"
)

// AuthorizeNetworkPath asks before anything opens a network path outside
// workingDir, which sends the operator's credentials to that host. asked
// reports that path leads to such a place.
func AuthorizeNetworkPath(
	ctx context.Context,
	permissions permission.Service,
	workingDir, path, toolName, action, callID string,
	params any,
) (asked, granted bool, err error) {
	target, network := fsext.LinkTarget(workingDir, path)
	if !network {
		return false, true, nil
	}
	if permissions == nil {
		return true, false, nil
	}
	sessionID := GetSessionFromContext(ctx)
	if sessionID == "" {
		return true, false, fmt.Errorf("session ID is required for accessing paths outside working directory")
	}
	granted, err = permissions.Request(ctx, permission.CreatePermissionRequest{
		SessionID:   sessionID,
		ToolCallID:  callID,
		ToolName:    toolName,
		Action:      action,
		Description: fmt.Sprintf("Open network path outside working directory: %s", target),
		Params:      params,
		Path:        target,
	})
	return true, granted, err
}

type (
	SessionIDContextKeyType      string
	MessageIDContextKeyType      string
	SupportsImagesContextKeyType string
	ModelNameContextKeyType      string
)

const (
	// SessionIDContextKey is the key for the session ID in the context.
	SessionIDContextKey SessionIDContextKeyType = "session_id"
	// MessageIDContextKey is the key for the message ID in the context.
	MessageIDContextKey MessageIDContextKeyType = "message_id"
	// SupportsImagesContextKey is the key for the model's image support capability.
	SupportsImagesContextKey SupportsImagesContextKeyType = "supports_images"
	// ModelNameContextKey is the key for the model name in the context.
	ModelNameContextKey ModelNameContextKeyType = "model_name"
)

// getContextValue is a generic helper that retrieves a typed value from context.
// If the value is not found or has the wrong type, it returns the default value.
func getContextValue[T any](ctx context.Context, key any, defaultValue T) T {
	value := ctx.Value(key)
	if value == nil {
		return defaultValue
	}
	if typedValue, ok := value.(T); ok {
		return typedValue
	}
	return defaultValue
}

// GetSessionFromContext retrieves the session ID from the context.
func GetSessionFromContext(ctx context.Context) string {
	return getContextValue(ctx, SessionIDContextKey, "")
}

// GetMessageFromContext retrieves the message ID from the context.
func GetMessageFromContext(ctx context.Context) string {
	return getContextValue(ctx, MessageIDContextKey, "")
}

// GetSupportsImagesFromContext retrieves whether the model supports images from the context.
func GetSupportsImagesFromContext(ctx context.Context) bool {
	return getContextValue(ctx, SupportsImagesContextKey, false)
}

// GetModelNameFromContext retrieves the model name from the context.
func GetModelNameFromContext(ctx context.Context) string {
	return getContextValue(ctx, ModelNameContextKey, "")
}

// NewPermissionDeniedResponse returns a tool response indicating the user
// denied permission, with StopTurn set so the agent loop does not retry.
func NewPermissionDeniedResponse() fantasy.ToolResponse {
	resp := fantasy.NewTextErrorResponse("User denied permission")
	resp.StopTurn = true
	return resp
}

// The path checks live in writescope, which the CLI bridge can import
// without pulling in the config package.
const ForbiddenWritesEnv = writescope.ForbiddenWritesEnv

// WriteTarget: see writescope.WriteTarget.
func WriteTarget(workingDir, filePath string) string {
	return writescope.WriteTarget(workingDir, filePath)
}

func CheckProtectedWrite(path string) error {
	if deny, _ := permission.ProtectedWrite("", path); deny {
		return fmt.Errorf("write to %q refused: protected path", path)
	}
	return nil
}

// CheckForbiddenWrite: see writescope.CheckForbiddenWrite.
func CheckForbiddenWrite(path string) error {
	if err := CheckProtectedWrite(path); err != nil {
		return err
	}
	return writescope.CheckForbiddenWrite(path)
}

// CheckForbiddenWriteResolved: see writescope.CheckForbiddenWriteResolved.
func CheckForbiddenWriteResolved(path string) error {
	if err := CheckProtectedWrite(path); err != nil {
		return err
	}
	return writescope.CheckForbiddenWriteResolved(path)
}

// RenderTemplate renders a Go template with the given data.
func RenderTemplate(tmpl *template.Template, data any) string {
	var out bytes.Buffer
	if err := tmpl.Execute(&out, data); err != nil {
		panic("failed to execute tool description template: " + err.Error())
	}
	return out.String()
}

// AnchoredSuggestionMaxEntries caps how many directory entries are inspected
// when offering "did you mean" suggestions for a missing file.
const AnchoredSuggestionMaxEntries = 2000

// SuggestionClockContextKey is a test seam for bounded suggestion reads.
type SuggestionClockContextKey struct{}

// BoundedReadDirNames reads up to maxEntries entries from dir in batches,
// checking ctx between batches. It returns nil if the directory cannot be
// opened or is not readable as a directory. Entries are NOT sorted; callers
// only scan them for fuzzy name matches.
func BoundedReadDirNames(ctx context.Context, fsys fs.FS, dir string, maxEntries int) []fs.DirEntry {
	now := time.Now
	if override, ok := ctx.Value(SuggestionClockContextKey{}).(func() time.Time); ok {
		now = override
	}
	return BoundedReadDirNamesWithClock(ctx, fsys, dir, maxEntries, now)
}

// BoundedReadDirNamesWithClock reads entries using now for the deadline clock.
func BoundedReadDirNamesWithClock(ctx context.Context, fsys fs.FS, dir string, maxEntries int, now func() time.Time) []fs.DirEntry {
	deadline := now().Add(100 * time.Millisecond)
	f, err := fsys.Open(dir)
	if err != nil {
		return nil
	}
	defer f.Close()
	rdf, ok := f.(fs.ReadDirFile)
	if !ok {
		return nil
	}
	var entries []fs.DirEntry
	for len(entries) < maxEntries {
		if ctx.Err() != nil || now().After(deadline) {
			return entries
		}
		n := 256
		if remaining := maxEntries - len(entries); remaining < n {
			n = remaining
		}
		batch, err := rdf.ReadDir(n)
		entries = append(entries, batch...)
		if err != nil {
			// io.EOF is the normal end of the directory; any other error is
			// still best-effort for suggestions, so return what we have.
			return entries
		}
		if len(batch) == 0 {
			return entries
		}
	}
	return entries
}
