//go:build !windows

package machinelock

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/PHPCraftdream/rush/internal/kit/sys/platform"
)

func releaseProcessJob(_ *os.File) error { return nil }

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || err == syscall.EPERM
}

func ownedByOtherUser(path string, uid int) bool {
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) != uid
}

func configureProcess(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

func processCounters(pid int) uint64 { return treeCounter(pid) }

func ProcessTreeCPU(pid int) uint64 { value, _, _ := ProcessTreeCPUSample(pid); return value }

// ProcessTreeCPUSample is the public CPU-only tree sampler: accumulated
// process CPU time in whole seconds (ps "time" resolution). It is
// deliberately independent of the lock-progress counter, which on Linux
// also includes procfs I/O bytes.
func ProcessTreeCPUSample(pid int) (uint64, []int, bool) { return treeCPUSample(pid) }

// treeCPUSample runs the portable ps pass and selects the tree via the
// shared descendant walk. The returned total is whole CPU seconds, matching
// the pre-regression public API resolution on Linux and macOS.
func treeCPUSample(pid int) (uint64, []int, bool) {
	if !processAlive(pid) {
		return 0, nil, false
	}
	out, err := platform.Command(context.Background(), "ps", "-eo", "pid=,ppid=,time=").Output()
	if err != nil {
		return 0, nil, false
	}
	return treeCPUSampleFrom(pid, out)
}

// treeCPUSampleFrom parses a ps "pid=,ppid=,time=" listing into a CPU-only
// sample. ps cannot report I/O counters, so this value never moves on pure
// I/O; the fixture separation test relies on exactly that.
func treeCPUSampleFrom(pid int, out []byte) (uint64, []int, bool) {
	selected := descendantPIDs(pid, out)
	var total uint64
	pids := make([]int, 0, len(selected))
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		p, _ := strconv.Atoi(fields[0])
		if selected[p] {
			total += parsePSCPU(fields[2]) / 100
			pids = append(pids, p)
		}
	}
	return total, pids, len(pids) > 0
}

func ProcessAlive(pid int) bool { return processAlive(pid) }

func ForgetProcessTree(pids []int) {}

func rootCounterValue(pid int) uint64 { return processCounters(pid) }

func processSnapshot(pid int, record Record, started time.Time) string {
	out, err := platform.Command(context.Background(), "ps", "-eo", "pid=,ppid=,stat=,etime=,time=,args=").Output()
	if err != nil {
		return fmt.Sprintf("PID %d state=unknown age=%s command=%q checkout=%q; CPU/I/O counters unavailable, using conservative wall-clock fallback.", pid, time.Since(started).Round(time.Second), record.Command, record.Checkout)
	}
	selected := descendantPIDs(pid, out)
	var lines []string
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		p, _ := strconv.Atoi(fields[0])
		if selected[p] {
			lines = append(lines, fmt.Sprintf("PID %s state=%s age=%s cpu=%s command=%s", fields[0], fields[2], fields[3], fields[4], strings.TrimSpace(line)))
		}
	}
	return fmt.Sprintf("Tree (exit codes are lost once anything is killed; portable ps cannot recover exited-child codes):\n%s\nHolder command=%q checkout=%q; CPU/I/O counters unavailable, using conservative wall-clock fallback.", strings.Join(lines, "\n"), record.Command, record.Checkout)
}

// descendantPIDs selects the root pid plus every descendant found in the
// ps "pid ppid" listing. The fixpoint walk keeps the original behavior:
// repeated passes until no new pid joins the tree, so parents discovered
// in any order still pull in their children.
func descendantPIDs(root int, out []byte) map[int]bool {
	parents := map[int]int{}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		pid, e1 := strconv.Atoi(fields[0])
		parent, e2 := strconv.Atoi(fields[1])
		if e1 == nil && e2 == nil {
			parents[pid] = parent
		}
	}
	selected, changed := map[int]bool{root: true}, true
	for changed {
		changed = false
		for pid, parent := range parents {
			if selected[parent] && !selected[pid] {
				selected[pid], changed = true, true
			}
		}
	}
	return selected
}

func gracefulStop(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	}
}

func forceStop(cmd *exec.Cmd) {
	if cmd.Process != nil {
		forceStopPID(cmd.Process.Pid)
	}
}

// cancelStop ends the whole group: SIGTERM, up to grace, then SIGKILL.
func cancelStop(cmd *exec.Cmd, grace time.Duration) {
	if cmd.Process == nil {
		return
	}
	gracefulStop(cmd)
	for deadline := time.Now().Add(grace); syscall.Kill(-cmd.Process.Pid, 0) == nil && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
	}
	forceStop(cmd)
}

// forceStopPID kills the process group of pid (also used by tests to clean up a holder).
func forceStopPID(pid int) { _ = syscall.Kill(-pid, syscall.SIGKILL) }

// groupMember returns a live process of leader's group, 0 when there is none. A
// zombie does not count: in a container nobody may ever reap it.
func groupMember(leader int) int {
	out, err := platform.Command(context.Background(), "ps", "-eo", "pid=,pgid=,stat=").Output()
	if err != nil {
		if syscall.Kill(-leader, 0) == nil {
			return leader
		}
		return 0
	}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 || fields[1] != strconv.Itoa(leader) || strings.HasPrefix(fields[2], "Z") {
			continue
		}
		if pid, err := strconv.Atoi(fields[0]); err == nil {
			return pid
		}
	}
	return 0
}
