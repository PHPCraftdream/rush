package fs

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWriteWouldShrinkFileBoundaries(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		oldN, newN   int
		wantRefusing bool
	}{
		{"small old file is never guarded", writeShrinkMinOldBytes - 1, 0, false},
		{"at the minimum, emptied", writeShrinkMinOldBytes, 0, true},
		{"just under a quarter", 2048, 511, true},
		{"exactly a quarter passes", 2048, 512, false},
		{"large file cut to one row", 100_000, 400, true},
		{"large file halved passes", 100_000, 50_000, false},
		{"growth passes", 3000, 9000, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.wantRefusing, WriteWouldShrinkFile(tc.oldN, tc.newN))
		})
	}
}
