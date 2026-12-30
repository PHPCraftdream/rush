//go:build windows

// Fork patch: batch 24 — Windows Job Objects with JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE.
// Kills all child processes when rush exits (even via kill -9).
package platform

import (
	"fmt"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

var isProcessInJob = windows.NewLazySystemDLL("kernel32.dll").NewProc("IsProcessInJob")

var assignedJob = struct {
	sync.Mutex
	handle           windows.Handle
	externalJob      bool
	externalJobKnown bool
}{}

// AssignToNewJobObject creates a new Windows Job Object with
// JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE, assigns the current process to it,
// and retains the handle so the limit can be cleared when a stuck process
// tree is explicitly released.
//
// On Windows 8+ the current process may already be in a job that allows
// breakaway — the nested AssignProcessToJobObject call will succeed.
// On older Windows the call fails with ERROR_ACCESS_DENIED; we log and
// skip gracefully rather than crashing.
func AssignToNewJobObject() error {
	assignedJob.Lock()
	defer assignedJob.Unlock()
	if assignedJob.handle != 0 {
		return nil
	}

	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return fmt.Errorf("CreateJobObject: %w", err)
	}

	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
			LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE,
		},
	}
	if _, err := windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	); err != nil {
		windows.CloseHandle(job)
		return fmt.Errorf("SetInformationJobObject: %w", err)
	}

	proc := windows.CurrentProcess()
	var inJob int32
	result, _, _ := isProcessInJob.Call(uintptr(proc), 0, uintptr(unsafe.Pointer(&inJob)))
	externalJobKnown := result != 0
	if !externalJobKnown {
		inJob = 0
	}
	if err := windows.AssignProcessToJobObject(job, proc); err != nil {
		windows.CloseHandle(job)
		return fmt.Errorf("AssignProcessToJobObject (nested job?): %w", err)
	}

	assignedJob.handle = job
	assignedJob.externalJobKnown = externalJobKnown
	assignedJob.externalJob = externalJobKnown && inJob != 0
	return nil
}

// ClearKillOnJobClose disables this process's retained job's close action.
// The bools report whether the process was already in an external job and
// whether that membership check succeeded.
func ClearKillOnJobClose() (bool, bool, error) {
	assignedJob.Lock()
	defer assignedJob.Unlock()
	if assignedJob.handle == 0 {
		return assignedJob.externalJob, assignedJob.externalJobKnown, nil
	}

	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	if _, err := windows.SetInformationJobObject(
		assignedJob.handle,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	); err != nil {
		return assignedJob.externalJob, assignedJob.externalJobKnown, fmt.Errorf("clear JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE: %w", err)
	}
	return assignedJob.externalJob, assignedJob.externalJobKnown, nil
}
