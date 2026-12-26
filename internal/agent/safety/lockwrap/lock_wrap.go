package lockwrap

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/PHPCraftdream/rush/internal/agent/safety/permission"
	"github.com/PHPCraftdream/rush/internal/kit/sys/machinelock"
	"github.com/PHPCraftdream/rush/internal/kit/sys/shell"
)

var lockWrapPatterns struct {
	sync.RWMutex
	patterns []string
}

// SetLockWrapPatterns configures command patterns from application wiring.
func SetLockWrapPatterns(patterns []string) {
	lockWrapPatterns.Lock()
	lockWrapPatterns.patterns = append([]string(nil), patterns...)
	lockWrapPatterns.Unlock()
}

func CurrentLockWrapPatterns() []string {
	lockWrapPatterns.RLock()
	defer lockWrapPatterns.RUnlock()
	return append([]string(nil), lockWrapPatterns.patterns...)
}

// IdleLimit is the quiet period after which a frozen holder is stopped.
const IdleLimit = 10 * time.Minute

// lockedOptions stops a frozen holder: the model waiting on the command cannot act on a stuck warning.
func lockedOptions() machinelock.Options {
	return machinelock.Options{Wait: 2 * time.Hour, Timeout: 0, Idle: IdleLimit, OnStuck: machinelock.StuckAuto}
}

// Hold waits for the named lock for a caller that supervises its own process.
// The caller retargets the handle to that process and releases it only after
// the process has really exited.
func Hold(ctx context.Context, name, rawCommand string) (*machinelock.Handle, error) {
	return machinelock.Acquire(ctx, name, machinelock.Record{Command: rawCommand}, lockedOptions().Wait)
}

// MaxCaptureBytesPerStream bounds the retained bytes of one output stream,
// matching the shell background job's per-stream cap.
const MaxCaptureBytesPerStream = 3 * 1024 * 1024

// boundedCapture retains the first and last halves of a stream, up to
// MaxCaptureBytesPerStream bytes plus a truncation marker.
type boundedCapture struct {
	head    []byte
	tail    []byte
	written int64
}

func (b *boundedCapture) Write(p []byte) (int, error) {
	total := len(p)
	b.written += int64(total)
	half := (MaxCaptureBytesPerStream - 64) / 2
	if len(b.head) < half {
		n := half - len(b.head)
		if n > len(p) {
			n = len(p)
		}
		b.head = append(b.head, p[:n]...)
		p = p[n:]
	}
	if len(p) == 0 {
		return total, nil
	}
	if len(p) >= half {
		b.tail = append(b.tail[:0], p[len(p)-half:]...)
	} else {
		keep := half - len(p)
		if keep > len(b.tail) {
			keep = len(b.tail)
		}
		copy(b.tail, b.tail[len(b.tail)-keep:])
		b.tail = b.tail[:keep]
		b.tail = append(b.tail, p...)
	}
	return total, nil
}

func (b *boundedCapture) String() string {
	captured := len(b.head) + len(b.tail)
	if captured == 0 {
		return ""
	}
	if int64(captured) == b.written {
		// The whole stream fits: head and tail concatenate in order.
		return string(b.head) + string(b.tail)
	}
	dropped := b.written - int64(captured)
	return string(b.head) + fmt.Sprintf("\n... [%d bytes truncated] ...\n", dropped) + string(b.tail)
}

// drainBounded copies r into cap until EOF or read error, so a chatty child
// can never block on a full pipe and memory stays bounded.
func drainBounded(r *os.File, cap *boundedCapture, done chan<- struct{}) {
	defer close(done)
	buf := make([]byte, 64*1024)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			_, _ = cap.Write(buf[:n])
		}
		if err != nil {
			return
		}
	}
}

// waitDrain returns once the drainer saw EOF; if a descriptor leaked by an
// outliving child keeps the pipe open, the read end is force-closed after a
// grace period so the caller can never hang.
func waitDrain(done <-chan struct{}, r *os.File) {
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		_ = r.Close()
		<-done
	}
}

func runLocked(ctx context.Context, name string, record machinelock.Record, argv []string, stdout, stderr *os.File) (int, error) {
	return machinelock.RunWithOptions(ctx, name, record, lockedOptions(), argv, stdout, stderr)
}

// RunLockedCommand captures the locked command's output through os.Pipe pairs
// drained concurrently into bounded buffers: no temp file can grow without
// limit, and the parent's write ends are closed as soon as the run returns so
// the drainers see EOF (or are force-unblocked after a grace period) instead
// of hanging on an inherited descriptor.
func RunLockedCommand(ctx context.Context, name, rawCommand, checkout string, argv []string) (string, string, int, error) {
	outR, outW, err := os.Pipe()
	if err != nil {
		return "", "", 1, err
	}
	defer outR.Close()
	defer outW.Close()
	errR, errW, err := os.Pipe()
	if err != nil {
		return "", "", 1, err
	}
	defer errR.Close()
	defer errW.Close()
	outCap := &boundedCapture{}
	errCap := &boundedCapture{}
	outDone := make(chan struct{})
	errDone := make(chan struct{})
	go drainBounded(outR, outCap, outDone)
	go drainBounded(errR, errCap, errDone)
	code, runErr := runLocked(ctx, name, machinelock.Record{Command: rawCommand, Checkout: checkout}, argv, outW, errW)
	// The child (and machinelock) hold their own inherited copies; closing the
	// parent's write ends is what delivers EOF to the drainers.
	_ = outW.Close()
	_ = errW.Close()
	waitDrain(outDone, outR)
	waitDrain(errDone, errR)
	return outCap.String(), errCap.String(), code, runErr
}

// lockWrapMatch returns whether an eligible command matches a lock_wrap pattern
// and the stable machine-wide lock name derived from that pattern.
func lockWrapMatch(patterns []string, command string, background bool) (bool, string) {
	if background || strings.TrimSpace(command) == "" || shell.IsCompoundCommand(command) {
		return false, ""
	}
	for _, pattern := range patterns {
		if !permission.MatchBashCommand([]string{pattern}, command) {
			continue
		}
		name := strings.TrimPrefix(strings.TrimPrefix(strings.TrimPrefix(pattern, "exact:"), "glob:"), "regex:")
		name = strings.ToLower(name)
		name = regexp.MustCompile(`[^a-z0-9]+`).ReplaceAllString(name, "-")
		name = strings.Trim(name, "-")
		if name == "" {
			continue
		}
		return true, name
	}
	return false, ""
}

// LockWrapDecision exposes the command matching decision for focused tests.
func Decision(patterns []string, command string, background bool) (bool, string) {
	return lockWrapMatch(patterns, command, background)
}
