package machinelock

import "testing"

func TestParsePSCPU(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in   string
		want uint64
	}{
		{"0:01.23", 123},         // MM:SS.cc with fraction
		{"12:34.56", 75456},      // MM:SS.cc above one minute
		{"1:02:03.45", 372345},   // HH:MM:SS.cc
		{"2-03:04:05", 18384500}, // DD-HH:MM:SS day form
		{"0:01", 100},            // no fraction
		{"0:00.9", 90},           // single fraction digit -> tenths
		{"0:00.123", 12},         // extra precision truncated to centiseconds
		{" 0:10.5 ", 1050},       // surrounding whitespace tolerated
		{"", 0},                  // empty
		{"junk", 0},              // malformed
		{"x-01:02", 0},           // malformed day prefix
		{"1:2:3:4", 0},           // too many fields
		{"1:2:3.4:5", 0},         // fraction in the wrong field
	}
	for _, c := range cases {
		if got := parsePSCPU(c.in); got != c.want {
			t.Errorf("parsePSCPU(%q) = %d, want %d", c.in, got, c.want)
		}
	}
}
