//go:build !windows

package datadir

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A git that never answers must not hang startup.
func TestWorktreeRoot_HungGitIsBounded(t *testing.T) {
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\nexec sleep 600\n"), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	old := gitProbeTimeout
	gitProbeTimeout = 200 * time.Millisecond
	dir := t.TempDir()
	t.Cleanup(func() {
		gitProbeTimeout = old
		worktreeRootCache.Delete(dir)
	})

	done := make(chan string, 1)
	go func() { done <- worktreeRoot(dir) }()
	select {
	case root := <-done:
		require.Empty(t, root)
	case <-time.After(2 * time.Minute):
		t.Fatal("worktreeRoot is still waiting for git")
	}
}
