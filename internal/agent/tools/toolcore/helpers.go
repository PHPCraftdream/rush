package toolcore

import (
	"bytes"
	"context"
	"fmt"
	"html/template"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/safety/permission"
	"github.com/PHPCraftdream/rush/internal/kit/fs/fsext"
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

// WriteTarget is the path a write question must name: where filePath really
// leads when a link takes a path inside workingDir outside it, else filePath.
func WriteTarget(workingDir, filePath string) string {
	if !fsext.HasPrefix(filePath, workingDir) {
		return filePath
	}
	root, _ := fsext.LinkTarget(workingDir, workingDir)
	target, _ := fsext.LinkTarget(workingDir, filePath)
	if PathWithin(root, target) {
		return filePath
	}
	return target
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

// ForbiddenWritesEnv is the env var orchestrators set to blacklist
// specific paths from the write / edit / multiedit tools. Comma-separated
// list of absolute or working-dir-relative paths. Designed to be set by a
// parent process before exec'ing `rush run`, so a wrapper like
// `rush run --json > /tmp/out.json` can guarantee the model can't
// collide with its own stdout-redirect target — the failure mode where
// the JSON envelope ended up on line 1 and write-tool content on lines
// 2+ in the same file, observed in the shamir-db .tmp-audit-D.json case.
const ForbiddenWritesEnv = "RUSH_FORBID_WRITES"

// CheckForbiddenWrite returns an error if path is on the comma-separated
// RUSH_FORBID_WRITES env-var blacklist. Comparison uses absolute, cleaned
// paths; case-insensitive on Windows. Empty env var means no
// restrictions.
func CheckForbiddenWrite(path string) error {
	return checkForbiddenWrite(path, normalizeForbiddenPath)
}

// CheckForbiddenWriteResolved checks the target and blacklist entries after
// resolving their longest existing path prefix through symlinks. Call this
// immediately before the filesystem mutation.
func CheckForbiddenWriteResolved(path string) error {
	raw := os.Getenv(ForbiddenWritesEnv)
	if raw == "" {
		return nil
	}
	target, err := normalizeResolvedForbiddenPath(path)
	if err != nil {
		return err
	}
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		forbidden, err := normalizeResolvedForbiddenPath(entry)
		if err != nil {
			return fmt.Errorf("cannot resolve forbidden write path %q: %w", entry, err)
		}
		if forbidden == target {
			return forbiddenWriteError(path)
		}
	}
	return nil
}

func checkForbiddenWrite(path string, normalize func(string) string) error {
	raw := os.Getenv(ForbiddenWritesEnv)
	if raw == "" {
		return nil
	}
	target := normalize(path)
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry != "" && normalize(entry) == target {
			return forbiddenWriteError(path)
		}
	}
	return nil
}

func forbiddenWriteError(path string) error {
	return fmt.Errorf(
		"write to %q forbidden by %s (this path is on the orchestrator's blacklist — typically a shell stdout-redirect target). Return the content as your tool output or in final_text, or write to a different path",
		path, ForbiddenWritesEnv,
	)
}

func normalizeResolvedForbiddenPath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	abs = filepath.Clean(abs)
	prefix := abs
	for {
		resolved, resolveErr := fsext.EvalLinks(prefix)
		if resolveErr == nil {
			tail, relErr := filepath.Rel(prefix, abs)
			if relErr != nil {
				return "", relErr
			}
			return normalizeForbiddenPath(filepath.Join(resolved, tail)), nil
		}
		if !os.IsNotExist(resolveErr) {
			return "", resolveErr
		}
		parent := filepath.Dir(prefix)
		if parent == prefix {
			return "", resolveErr
		}
		prefix = parent
	}
}

func normalizeForbiddenPath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		abs = p
	}
	abs = filepath.Clean(abs)
	if runtime.GOOS != "windows" {
		return abs
	}
	// Trailing dots and spaces of a name are dropped, as in write_deny_paths.
	volume := filepath.VolumeName(abs)
	segs := strings.Split(abs[len(volume):], `\`)
	for i, seg := range segs {
		if name := strings.TrimRight(seg, ". "); name != "" {
			segs[i] = name
		}
	}
	return strings.ToLower(volume + strings.Join(segs, `\`))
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
