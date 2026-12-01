package stopctl

import (
	"context"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/PHPCraftdream/rush/internal/kit/fs/filelock"
)

const (
	FileName      = "stop.json"
	Iterations    = 600000
	MaxIterations = 10000000
)

type Stop struct {
	End        time.Time `json:"end"`
	Reason     string    `json:"reason"`
	CreatedAt  time.Time `json:"created_at"`
	Scope      string    `json:"scope"`
	Salt       string    `json:"salt,omitempty"`
	Hash       string    `json:"hash,omitempty"`
	Iterations int       `json:"iterations,omitempty"`
}

// Format preserves the refusal wording and local-time timestamp used by the CLI.
func Format(s Stop) string {
	return fmt.Sprintf("rush is stopped until %s: %s", s.End.Local().Format(time.RFC3339), s.Reason)
}

type ErrStopped struct{ Stop Stop }

func (e *ErrStopped) Error() string { return Format(e.Stop) }

type Checker struct{ DataDirectory string }

func (c *Checker) Check() (Stop, bool) {
	if c == nil {
		return Stop{}, false
	}
	s, active, _ := Check(c.DataDirectory)
	return s, active
}

type contextKey struct{}

func WithChecker(ctx context.Context, checker *Checker) context.Context {
	return context.WithValue(ctx, contextKey{}, checker)
}

func CheckerFrom(ctx context.Context) *Checker {
	if ctx == nil {
		return nil
	}
	c, _ := ctx.Value(contextKey{}).(*Checker)
	return c
}

type cached struct {
	mod     time.Time
	size    int64
	checked time.Time
	stop    Stop
	exists  bool
	err     error
}

const lockAcquireTimeout = 30 * time.Second

// sidecarLockPath is the single source of truth for the persistent sidecar
// lock file path derived from a stop-file path: abs path -> sha256 digest ->
// "<base>.<hex-digest>.lock" next to the stop file. Production acquisition
// and tests must read through this same function so the on-disk layout
// cannot drift between them.
func sidecarLockPath(path string) string {
	key, err := filepath.Abs(path)
	if err != nil {
		key = filepath.Clean(path)
	}
	digest := sha256.Sum256([]byte(key))
	return filepath.Join(filepath.Dir(key), filepath.Base(key)+"."+hex.EncodeToString(digest[:])+".lock")
}

func lockPath(path string) (func(), error) {
	return lockPathObservedContention(path, nil)
}

func lockPathObservedContention(path string, onContended func()) (func(), error) {
	lockPath := sidecarLockPath(path)
	lockDir := filepath.Dir(lockPath)
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		return nil, fmt.Errorf("create stop lock directory %s: %w", lockDir, err)
	}
	lock, err := filelock.TryAcquireFileLock(lockPath)
	if err != nil {
		if !filelock.IsContentionError(err) {
			return nil, fmt.Errorf("acquire stop lock %s: %w", lockPath, err)
		}
		if onContended != nil {
			onContended()
		}
		ctx, cancel := context.WithTimeout(context.Background(), lockAcquireTimeout)
		defer cancel()
		lock, err = filelock.AcquireFileLockContext(ctx, lockPath)
		if err != nil {
			return nil, fmt.Errorf("acquire stop lock %s: %w", lockPath, err)
		}
	}
	return func() { _ = lock.Release() }, nil
}

func lockPathHook(path string, hook func()) (func(), error) {
	lockPath := sidecarLockPath(path)
	lockDir := filepath.Dir(lockPath)
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		return nil, fmt.Errorf("create stop lock directory %s: %w", lockDir, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), lockAcquireTimeout)
	defer cancel()
	lock, err := filelock.AcquireFileLockContext(ctx, lockPath)
	if err != nil {
		return nil, fmt.Errorf("acquire stop lock %s: %w", lockPath, err)
	}
	if hook != nil {
		hook()
	}
	return func() { _ = lock.Release() }, nil
}

func Mutate(dataDir, scope string, fn func(Stop, bool) (Stop, bool, error)) error {
	unlock, err := lockPath(pathFor(dataDir))
	if err != nil {
		return err
	}
	defer unlock()
	current, exists, err := readUncached(pathFor(dataDir), scope)
	if errors.Is(err, os.ErrNotExist) {
		current, exists, err = Stop{}, false, nil
	}
	if err != nil {
		return err
	}
	next, remove, err := fn(current, exists)
	if err != nil {
		return err
	}
	if remove {
		return removeUnlocked(dataDir)
	}
	return writeUnlocked(dataDir, next)
}

var cache struct {
	sync.Mutex
	files map[string]cached
	now   func() time.Time
}

// SetClockForTest replaces Check's clock and clears its cache. Tests must not run
// this concurrently with Check; pass the previous clock to restore it.
func SetClockForTest(now func() time.Time) {
	cache.Lock()
	defer cache.Unlock()
	cache.now = now
	cache.files = nil
}

func clock() time.Time {
	cache.Lock()
	now := cache.now
	cache.Unlock()
	if now != nil {
		return now()
	}
	return time.Now()
}

func ParseDuration(s string) (time.Duration, error) {
	if strings.HasSuffix(s, "d") {
		n := strings.TrimSuffix(s, "d")
		if n == "" {
			return 0, fmt.Errorf("invalid duration %q", s)
		}
		days, err := strconv.ParseUint(n, 10, 64)
		if err != nil || strconv.FormatUint(days, 10)+"d" != s || days > uint64(math.MaxInt64/int64(24*time.Hour)) {
			return 0, fmt.Errorf("invalid duration %q", s)
		}
		return time.Duration(days) * 24 * time.Hour, nil
	}
	return time.ParseDuration(s)
}

func GlobalPath() string {
	if root := os.Getenv("RUSH_GLOBAL_DIR"); root != "" {
		return filepath.Join(root, "data", FileName)
	}
	if data := os.Getenv("RUSH_GLOBAL_DATA"); data != "" {
		return filepath.Join(data, FileName)
	}
	if data := os.Getenv("XDG_DATA_HOME"); data != "" {
		return filepath.Join(data, "rush", FileName)
	}
	if runtime.GOOS == "windows" {
		return filepath.Join(windowsLocalDataDir(os.Getenv("LOCALAPPDATA"), os.Getenv("USERPROFILE")), "rush", FileName)
	}
	return filepath.Join(os.Getenv("HOME"), ".local", "share", "rush", FileName)
}

func windowsLocalDataDir(localAppData, userProfile string) string {
	if localAppData != "" {
		return localAppData
	}
	return filepath.Join(userProfile, "AppData", "Local")
}

func pathFor(dataDir string) string { return filepath.Join(dataDir, FileName) }

func validate(s Stop, scope string) error {
	if s.End.IsZero() || s.CreatedAt.IsZero() || s.Reason == "" || s.Scope != scope || (scope != "global" && scope != "local") {
		return errors.New("invalid stop record")
	}
	if s.End.Location() != time.UTC || s.CreatedAt.Location() != time.UTC {
		return errors.New("stop timestamps must be UTC")
	}
	lockFields := s.Salt != "" || s.Hash != "" || s.Iterations != 0
	if lockFields {
		salt, err := hex.DecodeString(s.Salt)
		if err != nil || len(salt) != 16 {
			return errors.New("invalid stop lock metadata")
		}
		hash, err := hex.DecodeString(s.Hash)
		if err != nil || len(hash) != sha256.Size || s.Iterations < Iterations || s.Iterations > MaxIterations {
			return errors.New("invalid stop lock metadata")
		}
	} else if s.Salt != "" || s.Hash != "" || s.Iterations != 0 {
		return errors.New("invalid stop lock metadata")
	}
	return nil
}

func readUncached(path, scope string) (Stop, bool, error) {
	return readUncachedNoExpire(path, scope, true)
}

func readUncachedNoExpire(path, scope string, expire bool) (Stop, bool, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Stop{}, false, err
	}
	var s Stop
	if err = json.Unmarshal(b, &s); err != nil {
		return Stop{}, false, err
	}
	if err = validate(s, scope); err != nil {
		return Stop{}, false, err
	}
	if !clock().Before(s.End) {
		if expire {
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return Stop{}, false, err
			}
			invalidateCache(path)
		}
		return s, false, nil
	}
	return s, true, nil
}

func invalidateCache(path string) {
	cache.Lock()
	if cache.files != nil {
		delete(cache.files, path)
	}
	cache.Unlock()
}

func read(path, scope string) (Stop, bool, error) {
	// A missing record needs no lock: a check must not create the data
	// directory or a sidecar file just to learn that nothing is stopped.
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		invalidateCache(path)
		return Stop{}, false, nil
	}
	unlock, err := lockPath(path)
	if err != nil {
		return Stop{}, false, err
	}
	defer unlock()
	cache.Lock()
	defer cache.Unlock()
	if cache.files == nil {
		cache.files = make(map[string]cached)
	}
	now := time.Now()
	if cache.now != nil {
		now = cache.now()
	}
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		delete(cache.files, path)
		return Stop{}, false, nil
	}
	if err != nil {
		return Stop{Reason: "unreadable", Scope: scope}, true, err
	}
	old, ok := cache.files[path]
	if ok && old.mod.Equal(info.ModTime()) && old.size == info.Size() && now.Sub(old.checked) >= 0 && now.Sub(old.checked) < time.Second {
		if old.exists && old.err == nil && !now.Before(old.stop.End) {
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return Stop{Reason: "unreadable", Scope: scope}, true, err
			}
			delete(cache.files, path)
			return old.stop, false, nil
		}
		return old.stop, old.exists, old.err
	}
	b, err := os.ReadFile(path)
	var s Stop
	if err == nil {
		err = json.Unmarshal(b, &s)
	}
	if err == nil {
		err = validate(s, scope)
	}
	if err != nil {
		entry := cached{mod: info.ModTime(), size: info.Size(), checked: now, stop: Stop{Reason: "unreadable", Scope: scope}, exists: true, err: err}
		cache.files[path] = entry
		return entry.stop, true, err
	}
	entry := cached{mod: info.ModTime(), size: info.Size(), checked: now, stop: s}
	if now.Before(s.End) {
		entry.exists = true
	} else if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		entry.stop = Stop{Reason: "unreadable", Scope: scope}
		entry.exists = true
		entry.err = err
	}
	cache.files[path] = entry
	return entry.stop, entry.exists, entry.err
}

// ReadTarget reads a target without consulting or updating the Check cache.
func ReadTarget(dataDir, scope string) (Stop, bool, error) {
	unlock, err := lockPath(pathFor(dataDir))
	if err != nil {
		return Stop{}, false, err
	}
	defer unlock()
	return readUncached(pathFor(dataDir), scope)
}

// Check checks the global stop first, then the workspace-local stop.
func Check(workspaceDataDir string) (Stop, bool, error) {
	if s, ok, err := read(GlobalPath(), "global"); err != nil {
		return s, true, nil
	} else if ok {
		return s, true, nil
	}
	if workspaceDataDir == "" {
		return Stop{}, false, nil
	}
	s, ok, err := read(pathFor(workspaceDataDir), "local")
	if err != nil {
		return s, true, nil
	}
	return s, ok, nil
}

func Write(dataDir string, s Stop) error {
	return writeWithLockHook(dataDir, s, nil)
}

func writeWithLockHook(dataDir string, s Stop, onContended func()) error {
	unlock, err := lockPathObservedContention(pathFor(dataDir), onContended)
	if err != nil {
		return err
	}
	defer unlock()
	return writeUnlocked(dataDir, s)
}

func writeUnlocked(dataDir string, s Stop) error {
	if err := validate(s, s.Scope); err != nil {
		return err
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(dataDir, 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dataDir, ".stop-*.tmp")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	if err = f.Chmod(0o600); err == nil {
		_, err = f.Write(b)
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(name, pathFor(dataDir)); err != nil {
		return err
	}
	cache.Lock()
	if cache.files != nil {
		delete(cache.files, pathFor(dataDir))
	}
	cache.Unlock()
	return nil
}

func Remove(dataDir string) error {
	unlock, err := lockPath(pathFor(dataDir))
	if err != nil {
		return err
	}
	defer unlock()
	return removeUnlocked(dataDir)
}

func removeUnlocked(dataDir string) error {
	err := os.Remove(pathFor(dataDir))
	if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	cache.Lock()
	if cache.files != nil {
		delete(cache.files, pathFor(dataDir))
	}
	cache.Unlock()
	return err
}

func deriveKey(password string, salt []byte, iterations int) ([]byte, error) {
	return pbkdf2.Key(sha256.New, password, salt, iterations, sha256.Size)
}

func HashPassword(password string) (salt, hash string, err error) {
	s := make([]byte, 16)
	if _, err = rand.Read(s); err != nil {
		return "", "", err
	}
	key, err := deriveKey(password, s, Iterations)
	if err != nil {
		return "", "", err
	}
	return hex.EncodeToString(s), hex.EncodeToString(key), nil
}

func VerifyPassword(password, salt, expected string, iterations int) bool {
	if iterations < Iterations || iterations > MaxIterations {
		return false
	}
	s, err := hex.DecodeString(salt)
	if err != nil || len(s) != 16 {
		return false
	}
	want, err := hex.DecodeString(expected)
	if err != nil || len(want) != sha256.Size {
		return false
	}
	got, err := deriveKey(password, s, iterations)
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(got, want) == 1
}
