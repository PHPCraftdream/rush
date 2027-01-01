package review

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func writeRepoFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
	require.NoError(t, os.WriteFile(full, []byte(content), 0o644))
}

func committedRepo(t *testing.T) string {
	t.Helper()
	dir := initGitRepo(t)
	writeRepoFile(t, dir, "tracked.txt", "x\n")
	gitRun(t, dir, "add", ".")
	gitRun(t, dir, "commit", "-m", "initial")
	return dir
}

func attachedFiles(t *testing.T, baseline ChangedFilesBaseline) []ChangedFile {
	t.Helper()
	r := &RunResult{}
	baseline.AttachTo(context.Background(), r)
	require.NotNil(t, r.ChangedFiles)
	require.Empty(t, r.Warnings)
	return *r.ChangedFiles
}

func touchLater(t *testing.T, path string) {
	t.Helper()
	later := time.Now().Add(time.Hour)
	require.NoError(t, os.Chtimes(path, later, later))
}

func TestChangedFiles_UntrackedOnlyWhatTheRunTouched(t *testing.T) {
	dir := committedRepo(t)
	writeRepoFile(t, dir, "old.txt", "old\n")
	writeRepoFile(t, dir, "old dir/keep.txt", "keep\n")
	writeRepoFile(t, dir, "rewritten.txt", "same\n")
	writeRepoFile(t, dir, "touched.txt", "one\n")
	writeRepoFile(t, dir, "gone.txt", "bye\n")
	baseline := CaptureChangedFilesBaseline(context.Background(), dir, nil)

	writeRepoFile(t, dir, "touched.txt", "two\n")
	writeRepoFile(t, dir, "rewritten.txt", "same\n")
	touchLater(t, filepath.Join(dir, "rewritten.txt"))
	require.NoError(t, os.Remove(filepath.Join(dir, "gone.txt")))
	writeRepoFile(t, dir, "new.txt", "new\n")
	writeRepoFile(t, dir, "old dir/new.txt", "new\n")

	require.Equal(t, []ChangedFile{
		{Path: "gone.txt", Status: "deleted"},
		{Path: "new.txt", Status: "added"},
		{Path: "old dir/new.txt", Status: "added"},
		{Path: "touched.txt", Status: "modified"},
	}, attachedFiles(t, baseline))
}

// Staged files are reported as added; a commit that leaves the content alone is
// not a file change.
func TestChangedFiles_UntrackedLeavingTheSet(t *testing.T) {
	dir := committedRepo(t)
	writeRepoFile(t, dir, "committed.txt", "c\n")
	writeRepoFile(t, dir, "staged.txt", "s\n")
	baseline := CaptureChangedFilesBaseline(context.Background(), dir, nil)

	gitRun(t, dir, "add", "committed.txt")
	gitRun(t, dir, "commit", "-m", "mid-run")
	gitRun(t, dir, "add", "staged.txt")

	require.Equal(t, []ChangedFile{{Path: "staged.txt", Status: "added"}}, attachedFiles(t, baseline))
}

func TestChangedFiles_UntrackedOverHashBound(t *testing.T) {
	dir := committedRepo(t)
	for _, name := range []string{"big-old.bin", "big-touched.bin"} {
		writeRepoFile(t, dir, name, "")
		require.NoError(t, os.Truncate(filepath.Join(dir, name), untrackedFileHashMax+1))
	}
	baseline := CaptureChangedFilesBaseline(context.Background(), dir, nil)
	require.Empty(t, baseline.Before.Untracked["big-old.bin"].Content)

	// Same bytes, new mtime: without a hash the file is reported.
	touchLater(t, filepath.Join(dir, "big-touched.bin"))

	require.Equal(t, []ChangedFile{{Path: "big-touched.bin", Status: "modified"}}, attachedFiles(t, baseline))
}

func TestChangedFiles_UntrackedFromSubdirectory(t *testing.T) {
	dir := committedRepo(t)
	writeRepoFile(t, dir, "sub/old.txt", "o\n")
	writeRepoFile(t, dir, "outside.txt", "one\n")
	sub := filepath.Join(dir, "sub")
	baseline := CaptureChangedFilesBaseline(context.Background(), sub, nil)

	writeRepoFile(t, dir, "outside.txt", "two\n")
	writeRepoFile(t, dir, "sub/new.txt", "n\n")

	require.Equal(t, []ChangedFile{
		{Path: "../outside.txt", Status: "modified"},
		{Path: "new.txt", Status: "added"},
	}, attachedFiles(t, baseline))
}

func TestChangedFiles_UntrackedUnknownReportsAll(t *testing.T) {
	dir := committedRepo(t)
	writeRepoFile(t, dir, "old.txt", "o\n")
	baseline := CaptureChangedFilesBaseline(context.Background(), dir, nil)
	baseline.Before.Untracked = nil

	r := &RunResult{}
	baseline.AttachTo(context.Background(), r)
	require.NotNil(t, r.ChangedFiles)
	require.Equal(t, []ChangedFile{{Path: "old.txt", Status: "added"}}, *r.ChangedFiles)
	require.Len(t, r.Warnings, 1)
	require.Contains(t, r.Warnings[0], "untracked")
}

func TestReviewEvidence_TrackedDirtyContentChangedWithoutNumstatChange(t *testing.T) {
	// Regression: relying on status and numstat alone hides a same-line-count tracked rewrite from reviewer evidence.
	dir := committedRepo(t)
	writeRepoFile(t, dir, "tracked.txt", "one\n")
	basis := CaptureReviewBasis(context.Background(), dir, true, "do it", time.Now())
	writeRepoFile(t, dir, "tracked.txt", "two\n")

	out := BuildReviewEvidence(basis, ReadGitSnapshot(context.Background(), dir), nil, nil)
	_, rest, ok := strings.Cut(out, "changed_during_run:\n")
	require.True(t, ok)
	changed, _, ok := strings.Cut(rest, "dirty_before_run:\n")
	require.True(t, ok)
	require.Equal(t, "   M tracked.txt 1\t1\n", changed)
}

func TestReviewEvidence_UntrackedOnlyWhatTheRunTouched(t *testing.T) {
	dir := committedRepo(t)
	writeRepoFile(t, dir, "olddir/keep.txt", "keep\n")
	writeRepoFile(t, dir, "old.txt", "old\n")
	basis := CaptureReviewBasis(context.Background(), dir, true, "do it", time.Now())
	writeRepoFile(t, dir, "olddir/new.txt", "new\n")

	out := BuildReviewEvidence(basis, ReadGitSnapshot(context.Background(), dir), nil, nil)

	_, rest, ok := strings.Cut(out, "changed_during_run:\n")
	require.True(t, ok)
	changed, dirty, ok := strings.Cut(rest, "dirty_before_run:\n")
	require.True(t, ok)
	require.Equal(t, "  ?? olddir/new.txt 0\t0\n", changed)
	require.Contains(t, dirty, "old.txt")
}
