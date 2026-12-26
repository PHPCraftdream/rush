package clipmcp

// Registration of the rush MCP server in external CLI settings files
// (~/.qwen/settings.json and ~/.gemini/settings.json): stable per-project
// IDs and session-scoped registration names, register/deregister pairs, and
// the flock helpers that serialise settings read-modify-write cycles across
// parallel rush runs.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/PHPCraftdream/rush/internal/kit/fs/filelock"
	"github.com/PHPCraftdream/rush/internal/kit/fs/fsext"
	"github.com/google/uuid"
)

// mcpConfigLockTimeout caps how long an MCP id/settings flock will
// wait before failing. Fork patch (concurrency): chosen so a wedged
// sibling rush process (debugger, suspended shell, frozen NFS mount)
// cannot freeze the entire parallel-run fleet on a shared id/settings
// file — see CHANGELOG.fork.md (Section 4.I).
const mcpConfigLockTimeout = 30 * time.Second

// acquireMCPConfigLock is a thin wrapper around
// filelock.AcquireFileLockContext that enforces mcpConfigLockTimeout.
// All MCP id/settings critical sections in this file use it.
func acquireMCPConfigLock(lockPath string) (*filelock.FileLock, error) {
	ctx, cancel := context.WithTimeout(context.Background(), mcpConfigLockTimeout)
	defer cancel()
	return filelock.AcquireFileLockContext(ctx, lockPath)
}

// readCLISettings reads a qwen or gemini settings file. Only a missing or blank
// file is empty; anything else that is not a JSON object is an error, so the
// user's file is never overwritten. mode is the file's own, or 0600 for a new
// one: it holds the bridge token.
func readCLISettings(path string) (map[string]any, os.FileMode, error) {
	settings := map[string]any{}
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return settings, 0o600, nil
	}
	if err != nil {
		return nil, 0, fmt.Errorf("cliprovider: stat %s: %w", path, err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, 0, fmt.Errorf("cliprovider: read %s: %w", path, err)
	}
	// Windows editors may prepend a byte order mark.
	data = bytes.TrimSpace(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")))
	if len(data) == 0 {
		return settings, info.Mode().Perm(), nil
	}
	if err := json.Unmarshal(data, &settings); err != nil {
		return nil, 0, fmt.Errorf("cliprovider: %s is not plain JSON, left untouched: %w", path, err)
	}
	if settings == nil {
		settings = map[string]any{}
	}
	if servers := settings["mcpServers"]; servers != nil {
		if _, ok := servers.(map[string]any); !ok {
			return nil, 0, fmt.Errorf("cliprovider: mcpServers in %s is not an object, left untouched", path)
		}
	}
	return settings, info.Mode().Perm(), nil
}

// rushEntryName matches the names rush registers, per project or per session.
var rushEntryName = regexp.MustCompile(`^rush-[0-9a-f]{8}(-[0-9a-f]{64})?$`)

// dropDeadRushEntries removes entries left by a rush that was stopped before it
// could deregister: ours by name, on loopback, with nothing listening.
func dropDeadRushEntries(servers map[string]any, urlKey string) {
	for name, raw := range servers {
		if !rushEntryName.MatchString(name) {
			continue
		}
		entry, _ := raw.(map[string]any)
		stored, _ := entry[urlKey].(string)
		u, err := url.Parse(stored)
		if err != nil || u.Hostname() != "127.0.0.1" {
			continue
		}
		dialer := net.Dialer{Timeout: 500 * time.Millisecond}
		conn, err := dialer.DialContext(context.Background(), "tcp", u.Host)
		if err == nil {
			_ = conn.Close()
			continue
		}
		delete(servers, name)
	}
}

// ── qwen MCP registration ─────────────────────────────────────────────────────

// sessionMCPName scopes a project's stable MCP name to one CLI session.
func SessionMCPName(projectName, sessionID string) string {
	sum := sha256.Sum256([]byte(sessionID))
	return projectName + "-" + hex.EncodeToString(sum[:])
}

// The stored ID comes from the project and becomes a CLI argument.
var mcpIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// QwenMCPID returns a stable MCP server name for the given workingDir.
// If <workingDir>/.rush/ already exists, the ID is stored there in qwen-mcp-id.
// Otherwise a temp file keyed by workingDir is used so we never create .rush/
// in directories that don't already have a rush project.
//
// Fork patch (concurrency): wrap the read-then-write of the id file with
// a flock (filelock.AcquireFileLock) so two parallel `rush run` processes
// in the same workingDir cannot both miss the file, both generate a UUID,
// and end up with a split-brain MCP server name. See CHANGELOG.fork.md.
func QwenMCPID(workingDir string) (string, error) {
	var idFile string
	rushDir := filepath.Join(workingDir, ".rush")
	if info, err := os.Stat(rushDir); err == nil && info.IsDir() {
		// .rush/ exists — this is a rush project directory, store ID there.
		idFile = filepath.Join(rushDir, "qwen-mcp-id")
	} else {
		// No .rush/ here — use a temp file keyed by a hash of the path so
		// the ID remains stable across rush restarts without polluting the dir.
		h := fmt.Sprintf("%x", []byte(workingDir))
		if len(h) > 16 {
			h = h[:16]
		}
		idFile = filepath.Join(os.TempDir(), "rush-qwen-mcp-"+h)
	}
	// Fork patch: serialise the read-modify-write below across processes.
	lock, err := acquireMCPConfigLock(idFile + ".lock")
	if err != nil {
		return "", fmt.Errorf("cliprovider: lock qwen-mcp-id: %w", err)
	}
	defer lock.Release()
	if data, err := os.ReadFile(idFile); err == nil {
		if id := strings.TrimSpace(string(data)); mcpIDPattern.MatchString(id) {
			return id, nil
		}
	}
	// Generate a short stable ID for this project.
	id := "rush-" + uuid.New().String()[:8]
	if err := fsext.AtomicWriteFile(idFile, []byte(id), 0o644); err != nil {
		return "", fmt.Errorf("cliprovider: write qwen-mcp-id: %w", err)
	}
	slog.Info("cliprovider: created qwen MCP ID", "id", id, "file", idFile)
	return id, nil
}

// qwenSettingsPath returns the path to ~/.qwen/settings.json.
func qwenSettingsPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".qwen", "settings.json"), nil
}

// registerQwenMCP adds the rush MCP server to ~/.qwen/settings.json.
// It removes any stale entry with the same name first, then writes the new URL.
// The Authorization: Bearer header is stored in the settings so Qwen sends it
// with each MCP request.
//
// Fork patch (concurrency): the read-modify-write of settings.json is
// guarded by a sibling .lock file so parallel `rush run` processes (or
// concurrent rush + qwen invocations) cannot stomp each other's
// entries, and the write itself is atomic so a kill mid-write cannot
// leave a half-truncated settings.json. See CHANGELOG.fork.md.
func RegisterQwenMCP(serverName, addr, token string) error {
	path, err := qwenSettingsPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("cliprovider: mkdir qwen settings dir: %w", err)
	}
	lock, err := acquireMCPConfigLock(path + ".lock")
	if err != nil {
		return fmt.Errorf("cliprovider: lock qwen settings: %w", err)
	}
	defer lock.Release()
	settings, mode, err := readCLISettings(path)
	if err != nil {
		return err
	}
	mcpServers, _ := settings["mcpServers"].(map[string]any)
	if mcpServers == nil {
		mcpServers = map[string]any{}
	}
	dropDeadRushEntries(mcpServers, "httpUrl")
	mcpServers[serverName] = map[string]any{
		"httpUrl": "http://" + addr + "/mcp",
		"timeout": mcpToolTimeoutMS,
		"headers": map[string]string{
			"Authorization": "Bearer " + token,
		},
	}
	settings["mcpServers"] = mcpServers
	data, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return err
	}
	slog.Info("cliprovider: registered qwen MCP server", "name", serverName, "addr", addr)
	return fsext.AtomicWriteFile(path, data, mode)
}

// deregisterQwenMCP removes the rush MCP entry from ~/.qwen/settings.json,
// but ONLY if it still points at expectedAddr — the exact addr this specific
// call's own registerQwenMCP wrote.
//
// serverName is session-scoped (see sessionMCPName), so concurrent sessions
// in one project have independent entries and cleanup names. The expected URL
// check also protects against an entry being replaced by another owner.
//
// Fork patch (concurrency): same flock + atomic-write as registerQwenMCP.
func DeregisterQwenMCP(serverName, expectedAddr string) {
	path, err := qwenSettingsPath()
	if err != nil {
		return
	}
	lock, err := acquireMCPConfigLock(path + ".lock")
	if err != nil {
		return
	}
	defer lock.Release()
	settings, mode, err := readCLISettings(path)
	if err != nil {
		return
	}
	mcpServers, _ := settings["mcpServers"].(map[string]any)
	if mcpServers == nil {
		return
	}
	entry, ok := mcpServers[serverName].(map[string]any)
	if !ok {
		return
	}
	if storedURL, _ := entry["httpUrl"].(string); storedURL != "http://"+expectedAddr+"/mcp" {
		slog.Debug("cliprovider: qwen MCP entry no longer ours, leaving it for its current owner", "name", serverName)
		return
	}
	delete(mcpServers, serverName)
	if len(mcpServers) == 0 {
		delete(settings, "mcpServers")
	} else {
		settings["mcpServers"] = mcpServers
	}
	data, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return
	}
	_ = fsext.AtomicWriteFile(path, data, mode)
	slog.Info("cliprovider: deregistered qwen MCP server", "name", serverName)
}

// ── gemini MCP registration ───────────────────────────────────────────────────

// GeminiMCPID returns a stable MCP server name for the given workingDir.
// Mirrors the logic of QwenMCPID but uses a separate ID file (gemini-mcp-id).
//
// Fork patch (concurrency): same flock + atomic-write treatment as
// QwenMCPID — see that function's note.
func GeminiMCPID(workingDir string) (string, error) {
	var idFile string
	rushDir := filepath.Join(workingDir, ".rush")
	if info, err := os.Stat(rushDir); err == nil && info.IsDir() {
		idFile = filepath.Join(rushDir, "gemini-mcp-id")
	} else {
		h := fmt.Sprintf("%x", []byte(workingDir))
		if len(h) > 16 {
			h = h[:16]
		}
		idFile = filepath.Join(os.TempDir(), "rush-gemini-mcp-"+h)
	}
	lock, err := acquireMCPConfigLock(idFile + ".lock")
	if err != nil {
		return "", fmt.Errorf("cliprovider: lock gemini-mcp-id: %w", err)
	}
	defer lock.Release()
	if data, err := os.ReadFile(idFile); err == nil {
		if id := strings.TrimSpace(string(data)); mcpIDPattern.MatchString(id) {
			return id, nil
		}
	}
	id := "rush-" + uuid.New().String()[:8]
	if err := fsext.AtomicWriteFile(idFile, []byte(id), 0o644); err != nil {
		return "", fmt.Errorf("cliprovider: write gemini-mcp-id: %w", err)
	}
	slog.Info("cliprovider: created gemini MCP ID", "id", id, "file", idFile)
	return id, nil
}

// geminiSettingsPath returns the path to ~/.gemini/settings.json.
func geminiSettingsPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".gemini", "settings.json"), nil
}

// registerGeminiMCP adds the rush MCP server to ~/.gemini/settings.json.
// The Authorization: Bearer header is stored in the settings so Gemini sends
// it with each MCP request. trust:true bypasses Gemini's own confirmation
// prompts so tool calls flow directly to rush's permission dialog.
// Fork patch (concurrency): flock + atomic-write — see registerQwenMCP.
func RegisterGeminiMCP(serverName, addr, token string) error {
	path, err := geminiSettingsPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	lock, err := acquireMCPConfigLock(path + ".lock")
	if err != nil {
		return fmt.Errorf("cliprovider: lock gemini settings: %w", err)
	}
	defer lock.Release()
	settings, mode, err := readCLISettings(path)
	if err != nil {
		return err
	}
	mcpServers, _ := settings["mcpServers"].(map[string]any)
	if mcpServers == nil {
		mcpServers = map[string]any{}
	}
	dropDeadRushEntries(mcpServers, "url")
	mcpServers[serverName] = map[string]any{
		"url":     "http://" + addr + "/mcp",
		"type":    "http",
		"timeout": mcpToolTimeoutMS,
		"headers": map[string]string{
			"Authorization": "Bearer " + token,
		},
		"trust": true,
	}
	settings["mcpServers"] = mcpServers
	data, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return err
	}
	slog.Info("cliprovider: registered gemini MCP server", "name", serverName, "addr", addr)
	return fsext.AtomicWriteFile(path, data, mode)
}

// deregisterGeminiMCP removes the rush MCP entry from
// ~/.gemini/settings.json, but ONLY if it still points at expectedAddr —
// the exact addr this specific call's own registerGeminiMCP wrote. See
// deregisterQwenMCP's doc for the expected-URL check that protects against
// deleting a replacement registration (serverName is session-scoped).
//
// Fork patch (concurrency): flock + atomic-write — see registerQwenMCP.
func DeregisterGeminiMCP(serverName, expectedAddr string) {
	path, err := geminiSettingsPath()
	if err != nil {
		return
	}
	lock, err := acquireMCPConfigLock(path + ".lock")
	if err != nil {
		return
	}
	defer lock.Release()
	settings, mode, err := readCLISettings(path)
	if err != nil {
		return
	}
	mcpServers, _ := settings["mcpServers"].(map[string]any)
	if mcpServers == nil {
		return
	}
	entry, ok := mcpServers[serverName].(map[string]any)
	if !ok {
		return
	}
	if storedURL, _ := entry["url"].(string); storedURL != "http://"+expectedAddr+"/mcp" {
		slog.Debug("cliprovider: gemini MCP entry no longer ours, leaving it for its current owner", "name", serverName)
		return
	}
	delete(mcpServers, serverName)
	if len(mcpServers) == 0 {
		delete(settings, "mcpServers")
	} else {
		settings["mcpServers"] = mcpServers
	}
	data, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return
	}
	_ = fsext.AtomicWriteFile(path, data, mode)
	slog.Info("cliprovider: deregistered gemini MCP server", "name", serverName)
}
