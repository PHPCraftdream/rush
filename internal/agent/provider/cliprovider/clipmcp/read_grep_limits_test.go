package clipmcp

import (
	"context"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/PHPCraftdream/rush/internal/kit/fs/fsext"
)

func TestReadBridgeFileRejectsOversizedUnrangedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "large.txt")
	if err := os.WriteFile(path, []byte(strings.Repeat("x", maxBridgeReadBytes+1)), 0o600); err != nil {
		t.Fatal(err)
	}
	// "file exceeds" is the refusal before the whole file is in memory.
	if _, err := readBridgeFile(path, path, 0, 0); err == nil || !strings.Contains(err.Error(), "file exceeds") {
		t.Fatalf("expected oversized rejection, got %v", err)
	}
}

func TestReadBridgeFileSkipsHugeUnselectedLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "large.txt")
	if err := os.WriteFile(path, []byte(strings.Repeat("x", maxBridgeReadBytes+1)+"\nselected\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := readBridgeFile(path, path, 2, 2)
	if err != nil || got != "selected" {
		t.Fatalf("got %q, err %v", got, err)
	}
}

func TestReadBridgeFileRejectsOversizedSelectedRange(t *testing.T) {
	path := filepath.Join(t.TempDir(), "large.txt")
	if err := os.WriteFile(path, []byte(strings.Repeat("x", maxBridgeReadBytes+1)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readBridgeFile(path, path, 1, 1); err == nil {
		t.Fatal("expected selected-range rejection")
	}
}

func TestReadBridgeFileFiltersBeforeSlicing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "CLAUDE.md")
	if err := os.WriteFile(path, []byte("first\n<!-- crush-claude-init:v1 -->\nhidden\n<!-- /crush-claude-init -->\nlast\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := readBridgeFile(path, path, 2, 2)
	if err != nil || got != "last" {
		t.Fatalf("got %q, err %v", got, err)
	}
}

func TestCappedBufferBoundsIOCopyAndCancels(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	out := cappedBuffer{cancel: cancel}
	if _, err := io.Copy(&out, strings.NewReader(strings.Repeat("o", maxGrepBytes+1))); err != nil {
		t.Fatal(err)
	}
	if out.Len() != maxGrepBytes || !out.truncated {
		t.Fatalf("len=%d truncated=%v", out.Len(), out.truncated)
	}
	if ctx.Err() != context.Canceled {
		t.Fatalf("cap did not cancel command context: %v", ctx.Err())
	}
}

func TestCappedBufferExactLimitCancels(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := cappedBuffer{cancel: cancel}
	if _, err := io.Copy(&out, strings.NewReader(strings.Repeat("o", maxGrepBytes))); err != nil {
		t.Fatal(err)
	}
	if out.Len() != maxGrepBytes || !out.truncated || ctx.Err() != context.Canceled {
		t.Fatalf("len=%d truncated=%v ctx=%v", out.Len(), out.truncated, ctx.Err())
	}
}

func TestBridgeGrepChild(t *testing.T) {
	mode := os.Getenv("RUSH_TEST_BRIDGE_GREP_CHILD")
	if mode == "" {
		return
	}
	if mode == "cap" {
		_, _ = os.Stdout.WriteString(strings.Repeat("x", maxGrepBytes))
	}
	<-time.After(time.Minute)
}

func TestRunBridgeGrepKeepsOuterContext(t *testing.T) {
	for _, mode := range []string{"cap", "timeout"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("RUSH_TEST_BRIDGE_GREP_CHILD", mode)
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			timeout := 30 * time.Second
			if mode == "timeout" {
				timeout = time.Second
			}
			out, err := runBridgeGrep(ctx, []string{os.Args[0], "-test.run=^TestBridgeGrepChild$"}, timeout)
			if ctx.Err() != nil {
				t.Fatalf("outer context mutated: %v", ctx.Err())
			}
			if mode == "cap" {
				if err != nil || !strings.Contains(out, "...(output truncated)") {
					t.Fatalf("cap mode: output marker/error = %q / %v", out, err)
				}
			} else if err == nil {
				t.Fatal("timeout mode: expected timeout error")
			}
		})
	}
}

func TestGrepTimeoutContextWiring(t *testing.T) {
	ctx, cancel := grepCommandContext(context.Background(), 30*time.Second)
	defer cancel()
	if _, ok := ctx.Deadline(); !ok {
		t.Fatal("grep command context has no timeout deadline")
	}
}

func TestWalkMCPGlobStopsAfterAcceptedContainedMatches(t *testing.T) {
	dir := t.TempDir()
	fsys := fstest.MapFS{"a.txt": &fstest.MapFile{}, "b.txt": &fstest.MapFile{}, "c.txt": &fstest.MapFile{}}
	count := 0
	err := walkMCPGlob(context.Background(), fsys, "*.txt", dir, dir, 2, func(string) error { count++; return nil }, fsext.BoundedWalkLimits{})
	if err != nil {
		t.Fatalf("got %v, want nil (accepted cap is a successful stop)", err)
	}
	if count != 2 {
		t.Fatalf("accepted %d matches, want 2", count)
	}
}

func TestWalkMCPGlobMatchesDirectories(t *testing.T) {
	dir := t.TempDir()
	want := filepath.Join(dir, "sub")
	if err := os.Mkdir(want, 0o700); err != nil {
		t.Fatal(err)
	}
	var matches []string
	err := walkMCPGlob(context.Background(), os.DirFS(dir), "*", dir, dir, 10, func(match string) error {
		matches = append(matches, match)
		return nil
	}, fsext.BoundedWalkLimits{})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(matches, "sub") {
		t.Fatalf("directory match missing: %v", matches)
	}
}

func TestWalkMCPGlobPreservesCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := walkMCPGlob(ctx, fstest.MapFS{"a.txt": &fstest.MapFile{}}, "*.txt", t.TempDir(), t.TempDir(), 2, func(string) error { t.Fatal("accepted after cancellation"); return nil }, fsext.BoundedWalkLimits{})
	if err != context.Canceled {
		t.Fatalf("got %v, want context.Canceled", err)
	}
}

// tickedFS answers Stat only after the clock has moved: Windows clocks are
// coarse, and a walk this small can otherwise end within its starting tick.
type tickedFS struct{ fstest.MapFS }

func (f tickedFS) Stat(name string) (fs.FileInfo, error) {
	for from := time.Now(); !time.Now().After(from); {
		runtime.Gosched()
	}
	return f.MapFS.Stat(name)
}

func TestWalkMCPGlobReportsEntryAndTimeoutLimits(t *testing.T) {
	fsys := tickedFS{fstest.MapFS{"a.txt": &fstest.MapFile{}, "b.txt": &fstest.MapFile{}}}
	for _, limits := range []fsext.BoundedWalkLimits{{MaxEntries: 1}, {Timeout: time.Nanosecond}} {
		err := walkMCPGlob(context.Background(), fsys, "missing*.txt", t.TempDir(), t.TempDir(), 200, func(string) error { t.Fatal("unexpected match"); return nil }, limits)
		if err == nil {
			t.Fatalf("limits %+v: expected bounded-walk error", limits)
		}
	}
}
