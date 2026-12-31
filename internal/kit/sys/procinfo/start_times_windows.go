//go:build windows

package procinfo

import (
	"errors"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// StartTimes returns the creation times of all processes by pid, also of those
// that OpenProcess refuses; nil when the system does not tell.
func StartTimes() map[int]time.Time {
	buf := make([]uint64, 64*1024) // uint64 for the alignment of the records
	for range 5 {
		size := uint32(len(buf) * 8)
		var need uint32
		err := windows.NtQuerySystemInformation(windows.SystemProcessInformation, unsafe.Pointer(&buf[0]), size, &need)
		if errors.Is(err, windows.STATUS_INFO_LENGTH_MISMATCH) {
			buf = make([]uint64, max(int(need)/8, len(buf))*2)
			continue
		}
		if err != nil {
			return nil
		}
		times := map[int]time.Time{}
		for at := uintptr(0); ; {
			p := (*windows.SYSTEM_PROCESS_INFORMATION)(unsafe.Add(unsafe.Pointer(&buf[0]), at))
			if created, ok := filetimeToUnix(uint64(p.CreateTime)); ok {
				times[int(p.UniqueProcessID)] = created
			}
			if p.NextEntryOffset == 0 {
				return times
			}
			at += uintptr(p.NextEntryOffset)
		}
	}
	return nil
}
