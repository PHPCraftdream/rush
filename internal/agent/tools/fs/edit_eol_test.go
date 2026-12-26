package fs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/safety/permission"
	"github.com/PHPCraftdream/rush/internal/agent/tools/toolcore"
	"github.com/PHPCraftdream/rush/internal/kit/sync/pubsub"
	"github.com/PHPCraftdream/rush/internal/store/history"
	"github.com/stretchr/testify/require"
)

// Test fakes for the fs package (scoped here so they do not collide
// with the parent tools package mocks).

type eolTestHistory struct {
	created  bool
	versions []string
}

func (h *eolTestHistory) Create(context.Context, string, string, string) (history.File, error) {
	h.created = true
	return history.File{}, nil
}

func (h *eolTestHistory) CreateVersion(_ context.Context, _, _, content string) (history.File, error) {
	h.versions = append(h.versions, content)
	return history.File{}, nil
}

func (h *eolTestHistory) Get(context.Context, string) (history.File, error) {
	return history.File{}, errors.New("not found")
}

func (h *eolTestHistory) GetByPathAndSession(context.Context, string, string) (history.File, error) {
	return history.File{}, errors.New("not found")
}

func (h *eolTestHistory) ListBySession(context.Context, string) ([]history.File, error) {
	return nil, nil
}

func (h *eolTestHistory) ListLatestSessionFiles(context.Context, string) ([]history.File, error) {
	return nil, nil
}
func (h *eolTestHistory) Delete(context.Context, string) error             { return nil }
func (h *eolTestHistory) DeleteSessionFiles(context.Context, string) error { return nil }
func (h *eolTestHistory) Subscribe(context.Context) <-chan pubsub.Event[history.File] {
	return nil
}

type eolTestTracker struct{ lastRead time.Time }

func (t *eolTestTracker) RecordRead(context.Context, string, string) { t.lastRead = time.Now() }
func (t *eolTestTracker) LastReadTime(context.Context, string, string) time.Time {
	return t.lastRead
}

func (t *eolTestTracker) ListReadFiles(context.Context, string) ([]string, error) {
	return nil, nil
}

// Regression: model-supplied edit strings carrying CRLF (common on
// Windows) must be normalized to LF before matching, and the written
// result must restore the file's own local line endings instead of the
// whole-file CRLF conversion.
func TestApplyEditToContentNormalizesIncomingCRLF(t *testing.T) {
	content := "alpha\nbeta\ngamma\n"

	// CRLF in old_string must still match LF content.
	got, err := ApplyEditToContent(content, MultiEditOperation{
		OldString: "beta\r\ngamma",
		NewString: "beta2\r\ngamma2",
	})
	require.NoError(t, err)
	require.Equal(t, "alpha\nbeta2\ngamma2\n", got)

	// A CRLF-only old_string that does not exist must still be reported
	// as missing, not silently rewritten.
	_, err = ApplyEditToContent(content, MultiEditOperation{
		OldString: "delta\r\nepsilon",
		NewString: "x",
	})
	require.Error(t, err)
}

// Regression: the raw-domain edit flow applies each op with exact
// provenance — untouched lines stay byte-exact and changed lines take
// the local style — where the historical isCRLF-then-whole-file-
// conversion behavior mangled lone-LF lines.
func TestEditFlowApplyEditToRawMixedFile(t *testing.T) {
	raw := "keepLF\nvictimCRLF\r\nkeepTail\n"

	got, err := ApplyEditToRaw(raw, MultiEditOperation{
		OldString: "victimCRLF",
		NewString: "replaced",
	})
	require.NoError(t, err)
	// The changed boundary (index 1) was CRLF in raw, so "replaced"
	// keeps CRLF; the untouched LF lines stay byte-exact.
	require.Equal(t, "keepLF\nreplaced\r\nkeepTail\n", got)
}

// Regression: in a uniform-CRLF file a CRLF-bearing new_string does not
// corrupt the result; the whole file stays CRLF.
func TestEditFlowApplyEditToRawUniformCRLFFile(t *testing.T) {
	got, err := ApplyEditToRaw("one\r\ntwo\r\n", MultiEditOperation{
		OldString: "two",
		NewString: "dos\r\nmore",
	})
	require.NoError(t, err)
	require.Equal(t, "one\r\ndos\r\nmore\r\n", got)
}

// Regression: the multiedit creation path must normalize the seed's
// CRLF for matching, apply the remaining op, and restore the seed's
// own endings in the file it actually creates.
func TestProcessMultiEditWithCreationRestoresSeedEndings(t *testing.T) {
	dir := longTempDir(t)
	path := filepath.Join(dir, "created.txt")

	editCtx := EditContext{
		Ctx:         context.WithValue(context.Background(), toolcore.SessionIDContextKey, "eol-creation"),
		Permissions: &deleteFilesAllowService{},
		Files:       &eolTestHistory{},
		Filetracker: &eolTestTracker{},
		WorkingDir:  dir,
	}
	resp, err := ProcessMultiEditWithCreation(editCtx, MultiEditParams{
		FilePath: path,
		Edits: []MultiEditOperation{
			{NewString: "a\r\nb\r\n"},
			{OldString: "a\r\nb", NewString: "A\r\nB"},
		},
	}, fantasy.ToolCall{ID: "eol-creation"})
	require.NoError(t, err)
	require.False(t, resp.IsError)

	content, err := os.ReadFile(path)
	require.NoError(t, err)
	// The op matched the normalized seed ("a\nb"), and the created file
	// restores the seed's CRLF endings, not LF and not new_string's
	// raw form blindly.
	require.Equal(t, "A\r\nB\r\n", string(content))
}

// Regression: inserting at the top of a uniform-CRLF file must use
// the file's first style, not a stray LF at the start.
func TestSpliceLineEndingsTopInsertionTakesFirstStyle(t *testing.T) {
	got := spliceLineEndings([]bool{true, true}, 0, 0, 1)
	require.Equal(t, []bool{true, true, true}, got)
}

// Regression: fs_write_lines must splice a parallel ending-slice at the
// known ranges, so deleting each duplicate line from
// "same\r\nsame\ntail\n" independently keeps every untouched byte —
// including the surviving duplicate's own original ending.
func TestFSWriteLinesDeleteDuplicateLinesIndependently(t *testing.T) {
	const raw = "same\r\nsame\ntail\n"
	for _, tc := range []struct {
		name     string
		line     int
		expected string
	}{
		// Deleting the CRLF-terminated first duplicate leaves the LF
		// duplicate and tail byte-exact.
		{"first", 1, "same\ntail\n"},
		// Deleting the LF-terminated second duplicate leaves the CRLF
		// duplicate byte-exact.
		{"second", 2, "same\r\ntail\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := longTempDir(t)
			path := filepath.Join(dir, "dups.txt")
			require.NoError(t, os.WriteFile(path, []byte(raw), 0o600))

			scope, err := permission.BuildFolderScope(permission.FolderScopeSpec{
				WorkingDir: dir,
				Entries: []permission.FolderScopeEntry{{
					Dir: dir,
					Ops: []permission.FileOp{permission.FileOpRead, permission.FileOpWriteLines},
				}},
			})
			require.NoError(t, err)

			ctx := context.WithValue(context.Background(), toolcore.SessionIDContextKey, "eol-wl")
			tracker := &eolTestTracker{lastRead: time.Now().Add(time.Second)}
			group := FSBatchGroup[FSWriteLinesItem]{
				Path: path,
				Items: []FSGroupItem[FSWriteLinesItem]{{
					Index: 0,
					Item:  FSWriteLinesItem{StartLine: tc.line, EndLine: tc.line},
				}},
			}
			outcomes, err := FSWriteLinesExecuteGroup(ctx, scope, &eolTestHistory{}, tracker, dir, nil, group)
			require.NoError(t, err)
			require.Len(t, outcomes, 1)
			require.Equal(t, FSStatusOK, outcomes[0].Status)

			content, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, tc.expected, string(content))
		})
	}
}

// Deleting both duplicates in one batch (non-overlapping ranges) keeps
// the tail's LF and emits no stray endings.
func TestFSWriteLinesDeleteBothDuplicatesOneWrite(t *testing.T) {
	dir := longTempDir(t)
	path := filepath.Join(dir, "dups.txt")
	require.NoError(t, os.WriteFile(path, []byte("same\r\nsame\ntail\n"), 0o600))

	scope, err := permission.BuildFolderScope(permission.FolderScopeSpec{
		WorkingDir: dir,
		Entries: []permission.FolderScopeEntry{{
			Dir: dir,
			Ops: []permission.FileOp{permission.FileOpRead, permission.FileOpWriteLines},
		}},
	})
	require.NoError(t, err)

	ctx := context.WithValue(context.Background(), toolcore.SessionIDContextKey, "eol-wl2")
	tracker := &eolTestTracker{lastRead: time.Now().Add(time.Second)}
	group := FSBatchGroup[FSWriteLinesItem]{
		Path: path,
		Items: []FSGroupItem[FSWriteLinesItem]{
			{Index: 0, Item: FSWriteLinesItem{StartLine: 1, EndLine: 1}},
			{Index: 1, Item: FSWriteLinesItem{StartLine: 2, EndLine: 2}},
		},
	}
	outcomes, err := FSWriteLinesExecuteGroup(ctx, scope, &eolTestHistory{}, tracker, dir, nil, group)
	require.NoError(t, err)
	require.Len(t, outcomes, 2)
	for i, outcome := range outcomes {
		require.Equal(t, FSStatusOK, outcome.Status, "item %d", i)
	}

	content, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "tail\n", string(content))
}

// Deleting one duplicate and inserting it again elsewhere changes only line
// endings; it must still reach the disk.
func TestFSWriteLinesWritesAnEndingOnlyChange(t *testing.T) {
	dir := longTempDir(t)
	path := filepath.Join(dir, "endings.txt")
	require.NoError(t, os.WriteFile(path, []byte("same\r\nsame\ntail\n"), 0o600))
	scope, err := permission.BuildFolderScope(permission.FolderScopeSpec{
		WorkingDir: dir,
		Entries: []permission.FolderScopeEntry{{
			Dir: dir,
			Ops: []permission.FileOp{permission.FileOpRead, permission.FileOpWriteLines},
		}},
	})
	require.NoError(t, err)
	ctx := context.WithValue(context.Background(), toolcore.SessionIDContextKey, "eol-only")
	group := FSBatchGroup[FSWriteLinesItem]{
		Path: path,
		Items: []FSGroupItem[FSWriteLinesItem]{
			{Index: 0, Item: FSWriteLinesItem{StartLine: 1, EndLine: 1}},
			{Index: 1, Item: FSWriteLinesItem{StartLine: 3, EndLine: 2, Content: "same"}},
		},
	}

	tracker := &eolTestTracker{lastRead: time.Now().Add(time.Second)}
	_, err = FSWriteLinesExecuteGroup(ctx, scope, &eolTestHistory{}, tracker, dir, nil, group)
	require.NoError(t, err)

	content, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "same\nsame\ntail\n", string(content))
}
