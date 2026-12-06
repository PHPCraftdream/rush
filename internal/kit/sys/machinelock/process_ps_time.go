package machinelock

import (
	"strconv"
	"strings"
)

// parsePSCPU parses the portable `ps -o time=` CPU-time formats into
// centiseconds so fractional CPU time is observed:
//
//	MM:SS.cc      e.g. "0:01.23", "12:34.56"
//	HH:MM:SS.cc   e.g. "1:02:03.45"
//	DD-HH:MM:SS   e.g. "2-03:04:05" (day form; no fraction reported there)
//
// A missing fraction contributes zero; a malformed field makes the whole
// value zero so a surprising format never turns into a huge counter.
// Note: ps cannot report I/O counters, so only CPU time comes from this path.
func parsePSCPU(s string) uint64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	days := uint64(0)
	if i := strings.IndexByte(s, '-'); i >= 0 {
		d, err := strconv.ParseUint(s[:i], 10, 64)
		if err != nil {
			return 0
		}
		days = d
		s = s[i+1:]
	}
	parts := strings.Split(s, ":")
	const maxParts = 3 // HH:MM:SS
	if len(parts) < 2 || len(parts) > maxParts {
		return 0
	}
	frac := ""
	var seconds uint64
	for i, part := range parts {
		last := i == len(parts)-1
		if last {
			if j := strings.IndexByte(part, '.'); j >= 0 {
				part, frac = part[:j], part[j+1:]
			}
		}
		n, err := strconv.ParseUint(part, 10, 64)
		if err != nil {
			return 0
		}
		seconds = seconds*60 + n
	}
	cs := uint64(0)
	if frac != "" {
		if len(frac) > 2 {
			frac = frac[:2]
		}
		if len(frac) == 1 {
			frac += "0"
		}
		v, err := strconv.ParseUint(frac, 10, 64)
		if err != nil {
			return 0
		}
		cs = v
	}
	return (days*24*3600+seconds)*100 + cs
}
