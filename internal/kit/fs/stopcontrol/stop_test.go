package stopctl

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/kit/sys/platform"
)

func TestParseDuration(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want time.Duration
		bad  bool
	}{
		{"1d", 24 * time.Hour, false}, {"30d", 30 * 24 * time.Hour, false}, {"1.5h", 90 * time.Minute, false}, {"0d", 0, false}, {"1dd", 0, true}, {"+1d", 0, true}, {"1.0d", 0, true}, {"18446744073709551615d", 0, true}, {"bad", 0, true},
	} {
		got, err := ParseDuration(tc.in)
		if (err != nil) != tc.bad || (!tc.bad && got != tc.want) {
			t.Errorf("ParseDuration(%q)=(%v,%v)", tc.in, got, err)
		}
	}
}

func record(scope, reason string, end time.Time) Stop {
	return Stop{End: end.UTC(), Reason: reason, CreatedAt: time.Now().UTC(), Scope: scope}
}

func TestRecordRoundTripPermissionsAndAtomicState(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nested")
	s := record("local", "maintenance", time.Now().Add(time.Hour))
	if err := Write(dir, s); err != nil {
		t.Fatal(err)
	}
	got, ok, err := ReadTarget(dir, "local")
	if err != nil || !ok || got.Reason != s.Reason || !got.End.Equal(s.End) {
		t.Fatalf("ReadTarget=(%+v,%v,%v)", got, ok, err)
	}
	info, err := os.Stat(filepath.Join(dir, FileName))
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("file mode %o, want 600", info.Mode().Perm())
	}
	entries := mustReadDir(t, dir)
	if len(entries) != 2 {
		t.Fatalf("target directory entries = %v, want stop record and persistent lock sidecar", entries)
	}
	wantLock := filepath.Base(lockPathForTest(filepath.Join(dir, FileName)))
	foundRecord, foundLock := false, false
	for _, entry := range entries {
		foundRecord = foundRecord || entry.Name() == FileName
		foundLock = foundLock || entry.Name() == wantLock
		if strings.HasPrefix(entry.Name(), ".stop-") {
			t.Errorf("temporary file remains in target directory: %s", entry.Name())
		}
	}
	if !foundRecord || !foundLock {
		t.Errorf("target directory entries = %v, want %s and %s", entries, FileName, wantLock)
	}
}

func lockPathForTest(path string) string {
	key, err := filepath.Abs(path)
	if err != nil {
		key = filepath.Clean(path)
	}
	digest := sha256.Sum256([]byte(key))
	return key + "." + hex.EncodeToString(digest[:]) + ".lock"
}

func mustReadDir(t *testing.T, dir string) []os.DirEntry {
	t.Helper()
	e, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestExpiryLazyDeletion(t *testing.T) {
	dir := t.TempDir()
	expired := record("local", "expired", time.Now().Add(-time.Hour))
	if err := Write(dir, expired); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := ReadTarget(dir, "local"); err != nil || ok {
		t.Fatalf("expired read ok=%v err=%v", ok, err)
	}
	if _, err := os.Stat(filepath.Join(dir, FileName)); !os.IsNotExist(err) {
		t.Fatalf("expired file not removed: %v", err)
	}
}

func TestGlobalPrecedence(t *testing.T) {
	root := t.TempDir()
	t.Setenv("RUSH_GLOBAL_DIR", root)
	t.Setenv("RUSH_GLOBAL_DATA", "")
	t.Setenv("RUSH_GLOBAL_CONFIG", t.TempDir())
	global := filepath.Join(root, "data")
	local := t.TempDir()
	if err := Write(global, record("global", "global", time.Now().Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	if err := Write(local, record("local", "local", time.Now().Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	s, ok, err := Check(local)
	if err != nil || !ok || s.Scope != "global" {
		t.Fatalf("Check=(%+v,%v,%v)", s, ok, err)
	}
}

func TestCheckWithoutRecordCreatesNothing(t *testing.T) {
	root := t.TempDir()
	t.Setenv("RUSH_GLOBAL_DIR", filepath.Join(root, "global"))
	t.Setenv("RUSH_GLOBAL_DATA", "")
	t.Setenv("RUSH_GLOBAL_CONFIG", t.TempDir())
	local := filepath.Join(root, "workspace", ".rush")
	if s, active, err := Check(local); err != nil || active {
		t.Fatalf("Check without records=(%+v,%v,%v)", s, active, err)
	}
	// Production-only revert check: taking the record lock before the existence
	// test creates both directories and a sidecar, which fails this assertion.
	for _, dir := range []string{local, filepath.Join(root, "global")} {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("Check created %s (stat err %v)", filepath.Base(dir), err)
		}
	}
}

func TestMalformedCheckFailsClosed(t *testing.T) {
	root := t.TempDir()
	t.Setenv("RUSH_GLOBAL_DIR", root)
	t.Setenv("RUSH_GLOBAL_DATA", "")
	t.Setenv("RUSH_GLOBAL_CONFIG", t.TempDir())
	data := filepath.Join(root, "data")
	if err := os.MkdirAll(data, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(data, FileName), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	// This asserts production Check behavior; replacing its fail-closed result with
	// an absent stop makes this assertion fail (not merely fail compilation).
	s, active, err := Check("")
	if err != nil || !active || s.Reason != "unreadable" {
		t.Fatalf("Check must fail closed: (%+v,%v,%v)", s, active, err)
	}
	if _, _, err := ReadTarget(data, "global"); err == nil {
		t.Fatal("ReadTarget must preserve malformed-record error")
	}
}

func TestMalformedLocalCheckFailsClosed(t *testing.T) {
	root := t.TempDir()
	t.Setenv("RUSH_GLOBAL_DIR", filepath.Join(root, "global"))
	t.Setenv("RUSH_GLOBAL_DATA", "")
	t.Setenv("RUSH_GLOBAL_CONFIG", t.TempDir())
	local := filepath.Join(root, "workspace", ".rush")
	if err := os.MkdirAll(local, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(local, FileName), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Production-only revert check: returning an absent stop for a local
	// read error makes this assertion fail.
	s, active, err := Check(local)
	if err != nil || !active || s.Reason != "unreadable" || s.Scope != "local" {
		t.Fatalf("Check must fail closed for a malformed local record: (%+v,%v,%v)", s, active, err)
	}
}

func TestCacheNoticesExternalChange(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, FileName)
	now := time.Now().UTC()
	SetClockForTest(func() time.Time { return now })
	defer SetClockForTest(nil)
	if err := Write(dir, record("local", "first", now.Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	first, ok, err := read(path, "local")
	if err != nil || !ok || first.Reason != "first" {
		t.Fatalf("first read: %+v %v %v", first, ok, err)
	}
	second := record("local", "second", now.Add(time.Hour))
	b, _ := json.Marshal(second)
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(path, future, future); err != nil {
		t.Fatal(err)
	}
	got, ok, err := read(path, "local")
	if err != nil || !ok || got.Reason != "second" {
		t.Fatalf("changed read: %+v %v %v", got, ok, err)
	}
}

func TestCacheExpiresWithinCadence(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, FileName)
	now := time.Now().UTC()
	SetClockForTest(func() time.Time { return now })
	defer SetClockForTest(nil)
	if err := Write(dir, record("local", "brief", now.Add(500*time.Millisecond))); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := read(path, "local"); err != nil || !ok {
		t.Fatalf("initial read active=%v err=%v", ok, err)
	}
	now = now.Add(500 * time.Millisecond)
	if _, ok, err := read(path, "local"); err != nil || ok {
		t.Fatalf("expired cached read active=%v err=%v", ok, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("expired cache file not removed: %v", err)
	}
}

func TestWindowsLocalDataFallback(t *testing.T) {
	got := windowsLocalDataDir("", filepath.Join("C:", "Users", "tester"))
	want := filepath.Join("C:", "Users", "tester", "AppData", "Local")
	if got != want {
		t.Fatalf("windows fallback=%q, want %q", got, want)
	}
	if got := windowsLocalDataDir("custom", "profile"); got != "custom" {
		t.Fatalf("LOCALAPPDATA precedence=%q", got)
	}
}

func TestFileLockSubprocessHelper(t *testing.T) {
	if os.Getenv("STOPCONTROL_LOCK_HELPER") != "1" {
		return
	}
	path := os.Getenv("STOPCONTROL_LOCK_PATH")
	if path == "" {
		path = filepath.Join(os.Getenv("STOPCONTROL_LOCK_DIR"), FileName)
	}
	if os.Getenv("STOPCONTROL_LOCK_ROLE") != "" {
		if _, err := fmt.Fprintln(os.Stdout, os.TempDir()); err != nil {
			t.Fatal(err)
		}
	}
	if os.Getenv("STOPCONTROL_LOCK_ROLE") == "hold" {
		unlock, err := lockPath(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stdout.WriteString("ready\n"); err != nil {
			unlock()
			t.Fatal(err)
		}
		_, err = bufio.NewReader(os.Stdin).ReadString('\n')
		unlock()
		if err != nil {
			t.Fatal(err)
		}
		return
	}
	if _, err := os.Stdout.WriteString("ready\n"); err != nil {
		t.Fatal(err)
	}
	if err := Write(filepath.Dir(path), record("local", "subprocess", time.Now().Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
}

func TestCrossProcessFileLockSerializesWriter(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, FileName)
	unlock, err := lockPath(path)
	if err != nil {
		t.Fatal(err)
	}
	cmd := platform.Command(t.Context(), os.Args[0], "-test.run=^TestFileLockSubprocessHelper$")
	cmd.Env = append(os.Environ(), "STOPCONTROL_LOCK_HELPER=1", "STOPCONTROL_LOCK_DIR="+dir, "STOPCONTROL_LOCK_PATH="+path)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		unlock()
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		unlock()
		t.Fatal(err)
	}
	ready := make(chan error, 1)
	go func() {
		line, readErr := bufio.NewReader(stdout).ReadString('\n')
		if readErr == nil && strings.TrimSpace(line) != "ready" {
			readErr = fmt.Errorf("unexpected helper readiness %q", line)
		}
		ready <- readErr
	}()
	select {
	case err := <-ready:
		if err != nil {
			unlock()
			_ = cmd.Wait()
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		unlock()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatal("subprocess did not become ready")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		unlock()
		_ = cmd.Wait()
		t.Fatalf("subprocess wrote record while parent held lock: %v", err)
	}
	unlock()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("subprocess writer failed: %v", err)
	}
	got, exists, err := ReadTarget(dir, "local")
	if err != nil || !exists || got.Reason != "subprocess" {
		t.Fatalf("subprocess record=%+v exists=%v err=%v", got, exists, err)
	}
}

func TestDifferentTempRootsShareRecordSidecarAcrossProcesses(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, FileName)
	rootA, rootB := filepath.Join(t.TempDir(), "tmp-a"), filepath.Join(t.TempDir(), "tmp-b")
	for _, root := range []string{rootA, rootB} {
		if err := os.MkdirAll(root, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := Write(dir, record("local", "before", time.Now().Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	start := func(role, root string, withInput bool) (*exec.Cmd, *bufio.Reader, *os.File) {
		t.Helper()
		cmd := platform.Command(t.Context(), os.Args[0], "-test.run=^TestFileLockSubprocessHelper$")
		cmd.Env = append(os.Environ(), "STOPCONTROL_LOCK_HELPER=1", "STOPCONTROL_LOCK_ROLE="+role,
			"STOPCONTROL_LOCK_PATH="+path, "TMPDIR="+root, "TMP="+root, "TEMP="+root)
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		var stdin *os.File
		if withInput {
			pipe, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			stdin = pipe.(*os.File)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		return cmd, bufio.NewReader(stdout), stdin
	}
	holder, holderOut, holderIn := start("hold", rootA, true)
	if line, err := holderOut.ReadString('\n'); err != nil || strings.TrimSpace(line) != rootA {
		t.Fatalf("holder temp root %q: %v", line, err)
	}
	if line, err := holderOut.ReadString('\n'); err != nil || strings.TrimSpace(line) != "ready" {
		t.Fatalf("holder readiness %q: %v", line, err)
	}
	writer, writerOut, _ := start("write", rootB, false)
	if line, err := writerOut.ReadString('\n'); err != nil || strings.TrimSpace(line) != rootB {
		t.Fatalf("writer temp root %q: %v", line, err)
	}
	if line, err := writerOut.ReadString('\n'); err != nil || strings.TrimSpace(line) != "ready" {
		t.Fatalf("writer readiness %q: %v", line, err)
	}
	writerDone := make(chan error, 1)
	go func() { writerDone <- writer.Wait() }()
	select {
	case err := <-writerDone:
		t.Fatalf("writer completed while different-temp-root process held sidecar: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var heldRecord Stop
	if err := json.Unmarshal(b, &heldRecord); err != nil || heldRecord.Reason != "before" {
		t.Fatalf("writer bypassed held sidecar: record=%+v err=%v", heldRecord, err)
	}
	if _, err := holderIn.WriteString("release\n"); err != nil {
		t.Fatal(err)
	}
	if err := holder.Wait(); err != nil {
		t.Fatalf("holder failed: %v", err)
	}
	if err := <-writerDone; err != nil {
		t.Fatalf("writer failed after sidecar release: %v", err)
	}
	got, exists, err := ReadTarget(dir, "local")
	if err != nil || !exists || got.Reason != "subprocess" {
		t.Fatalf("writer did not proceed after sidecar release: %+v exists=%v err=%v", got, exists, err)
	}
}

func TestCrossProcessLockInterleavingUsesHook(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, FileName)
	entered, release := make(chan struct{}), make(chan struct{})
	firstDone := make(chan struct{})
	go func() {
		unlock, err := lockPathHook(path, func() {
			lockPath := lockPathForTest(path)
			if _, err := os.Stat(lockPath); err != nil {
				t.Errorf("persistent lock file missing before hook: %v", err)
			}
			close(entered)
			<-release
		})
		if err != nil {
			t.Errorf("acquire lock: %v", err)
			close(firstDone)
			return
		}
		unlock()
		close(firstDone)
	}()
	<-entered
	secondDone := make(chan error, 1)
	go func() {
		secondDone <- Write(dir, record("local", "replacement", time.Now().Add(time.Hour)))
	}()
	select {
	case err := <-secondDone:
		t.Fatalf("writer bypassed held file lock: %v", err)
	default:
	}
	close(release)
	<-firstDone
	if err := <-secondDone; err != nil {
		t.Fatal(err)
	}
	lockPath := lockPathForTest(path)
	if _, err := os.Stat(lockPath); err != nil {
		t.Fatalf("persistent lock file missing after release: %v", err)
	}
}

func TestExpiredRecordMutationSerializesReplacement(t *testing.T) {
	dir := t.TempDir()
	if err := Write(dir, record("local", "expired", time.Now().Add(-time.Hour))); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	mutateDone := make(chan error, 1)
	go func() {
		mutateDone <- Mutate(dir, "local", func(current Stop, exists bool) (Stop, bool, error) {
			if exists {
				t.Errorf("expired record still active in mutation: %+v", current)
			}
			close(entered)
			<-release
			return record("local", "mutated", time.Now().Add(time.Hour)), false, nil
		})
	}()
	<-entered
	writeDone := make(chan error, 1)
	go func() {
		writeDone <- Write(dir, record("local", "replacement", time.Now().Add(2*time.Hour)))
	}()
	select {
	case err := <-writeDone:
		t.Fatalf("replacement bypassed mutation lock: %v", err)
	default:
	}
	close(release)
	if err := <-mutateDone; err != nil {
		t.Fatal(err)
	}
	if err := <-writeDone; err != nil {
		t.Fatal(err)
	}
	got, active, err := ReadTarget(dir, "local")
	if err != nil || !active || got.Reason != "replacement" {
		t.Fatalf("concurrent replacement=%+v active=%v err=%v", got, active, err)
	}
}

func TestMutateSeesLockedRecordBeforeRemoval(t *testing.T) {
	dir := t.TempDir()
	if err := Write(dir, record("local", "unlocked", time.Now().Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	mutationDone := make(chan error, 1)
	go func() {
		mutationDone <- Mutate(dir, "local", func(current Stop, exists bool) (Stop, bool, error) {
			if !exists || current.Salt != "" {
				t.Errorf("unexpected initial record: %+v exists=%v", current, exists)
			}
			close(entered)
			<-release
			current.Salt = strings.Repeat("0", 32)
			current.Hash = strings.Repeat("0", 64)
			current.Iterations = Iterations
			return current, false, nil
		})
	}()
	<-entered
	removeDone := make(chan error, 1)
	go func() {
		removeDone <- Mutate(dir, "local", func(current Stop, exists bool) (Stop, bool, error) {
			if !exists || current.Salt == "" {
				t.Errorf("removal callback did not observe newly locked record: %+v exists=%v", current, exists)
				return current, false, nil
			}
			// A failed authorization leaves the newly locked record intact.
			return current, false, nil
		})
	}()
	select {
	case err := <-removeDone:
		t.Fatalf("removal mutation bypassed lock: %v", err)
	default:
	}
	close(release)
	if err := <-mutationDone; err != nil {
		t.Fatal(err)
	}
	if err := <-removeDone; err != nil {
		t.Fatal(err)
	}
	if got, exists, err := ReadTarget(dir, "local"); err != nil || !exists || got.Salt == "" {
		t.Fatalf("unauthorized removal changed locked record: %+v exists=%v err=%v", got, exists, err)
	}
}

func TestLiftMutationSerializesLockedInstall(t *testing.T) {
	dir := t.TempDir()
	if err := Write(dir, record("local", "unlocked", time.Now().Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	liftDone := make(chan error, 1)
	go func() {
		liftDone <- Mutate(dir, "local", func(current Stop, exists bool) (Stop, bool, error) {
			if !exists || current.Hash != "" {
				t.Errorf("lift observed unexpected record: %+v exists=%v", current, exists)
			}
			close(entered)
			<-release
			return Stop{}, true, nil
		})
	}()
	<-entered

	installed := record("local", "locked replacement", time.Now().Add(2*time.Hour))
	installed.Salt, installed.Hash, installed.Iterations = strings.Repeat("0", 32), strings.Repeat("0", 64), Iterations
	contended := make(chan struct{})
	installDone := make(chan error, 1)
	go func() {
		installDone <- writeWithLockHook(dir, installed, func() { close(contended) })
	}()
	select {
	case <-contended:
	case err := <-installDone:
		close(release)
		t.Fatalf("locked install did not reach file-lock contention: %v", err)
	case <-time.After(10 * time.Second):
		close(release)
		t.Fatal("locked install did not reach file-lock contention")
	}
	close(release)
	if err := <-liftDone; err != nil {
		t.Fatal(err)
	}
	if err := <-installDone; err != nil {
		t.Fatal(err)
	}
	got, active, err := ReadTarget(dir, "local")
	if err != nil || !active || got.Reason != installed.Reason || got.Hash != installed.Hash {
		t.Fatalf("locked install did not survive lift: %+v active=%v err=%v", got, active, err)
	}
}

func TestExpiryMutationSerializesLockedReplacement(t *testing.T) {
	// Production-only revert check: bypassing Mutate's serialization lets the
	// replacement race expiry deletion, and the final locked-record assertion fails.
	dir := t.TempDir()
	if err := Write(dir, record("local", "expired", time.Now().Add(-time.Hour))); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	mutateDone := make(chan error, 1)
	go func() {
		mutateDone <- Mutate(dir, "local", func(current Stop, exists bool) (Stop, bool, error) {
			if exists {
				t.Errorf("expired record remained active in mutation: %+v", current)
			}
			close(entered)
			<-release
			return Stop{}, true, nil
		})
	}()
	<-entered

	replacement := record("local", "locked replacement", time.Now().Add(2*time.Hour))
	replacement.Salt, replacement.Hash, replacement.Iterations = strings.Repeat("0", 32), strings.Repeat("0", 64), Iterations
	contended := make(chan struct{})
	writeDone := make(chan error, 1)
	go func() {
		writeDone <- writeWithLockHook(dir, replacement, func() { close(contended) })
	}()
	select {
	case <-contended:
	case err := <-writeDone:
		close(release)
		t.Fatalf("replacement did not reach file-lock contention: %v", err)
	case <-time.After(10 * time.Second):
		close(release)
		t.Fatal("replacement did not reach file-lock contention")
	}
	close(release)
	if err := <-mutateDone; err != nil {
		t.Fatal(err)
	}
	if err := <-writeDone; err != nil {
		t.Fatal(err)
	}
	got, active, err := ReadTarget(dir, "local")
	if err != nil || !active || got.Reason != replacement.Reason || got.Hash != replacement.Hash {
		t.Fatalf("locked replacement did not survive expiry mutation: %+v active=%v err=%v", got, active, err)
	}
}

func TestPBKDF2KnownVector(t *testing.T) {
	got, err := deriveKey("password", []byte("salt"), 1)
	if err != nil {
		t.Fatal(err)
	}
	const want = "120fb6cffcf8b32c43e7225256c4f837a86548c92ccc35480805987cb70be17b"
	if hex.EncodeToString(got) != want {
		t.Fatalf("PBKDF2 vector=%x, want %s", got, want)
	}
}

func TestPasswordHashing(t *testing.T) {
	if Iterations != 600000 {
		t.Fatalf("production PBKDF2 work factor=%d, want 600000", Iterations)
	}
	salt1, hash1, err := HashPassword("secret")
	if err != nil {
		t.Fatal(err)
	}
	salt2, hash2, err := HashPassword("secret")
	if err != nil {
		t.Fatal(err)
	}
	if salt1 == salt2 || hash1 == hash2 {
		t.Fatal("password hashes did not use independent salts")
	}
	if !VerifyPassword("secret", salt1, hash1, Iterations) {
		t.Fatal("correct password rejected")
	}
	if VerifyPassword("wrong", salt1, hash1, Iterations) {
		t.Fatal("wrong password accepted")
	}
	if VerifyPassword("secret", salt1, hash1, Iterations-1) || VerifyPassword("secret", salt1, hash1, MaxIterations+1) {
		t.Fatal("invalid iteration count accepted")
	}
	invalid := record("local", "locked", time.Now().Add(time.Hour))
	invalid.Salt, invalid.Hash, invalid.Iterations = salt1, hash1, MaxIterations+1
	if err := validate(invalid, "local"); err == nil {
		t.Fatal("excessive iteration metadata validated")
	}
	s := record("local", "locked", time.Now().Add(time.Hour))
	s.Salt, s.Hash, s.Iterations = salt1, hash1, Iterations
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "secret") {
		t.Fatalf("serialized record contains plaintext password: %s", b)
	}
}
