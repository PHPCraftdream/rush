package fsext

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReplaceEOLLFOnlyPassthrough(t *testing.T) {
	// A raw file with no CRLF is an exact replacement with CRLF in
	// old/new normalized to LF; lone "\r" is content, never rewritten.
	raw := "alpha\nbeta\ngamma\rdelta\n"
	got, err := ReplaceEOL(raw, "beta", "B\r\nB2", false)
	require.NoError(t, err)
	require.Equal(t, "alpha\nB\nB2\ngamma\rdelta\n", got)
}

func TestReplaceEOLUniformCRLFKeepsWholeFileStyle(t *testing.T) {
	// The matched span has no newline, so the new text's newline
	// inherits the span's current line ending: CRLF.
	raw := "one\r\ntwo\r\n"
	got, err := ReplaceEOL(raw, "two", "dos\nmore", false)
	require.NoError(t, err)
	require.Equal(t, "one\r\ndos\r\nmore\r\n", got)
}

func TestReplaceEOLMixedChangedLineKeepsLocalStyle(t *testing.T) {
	// raw layout: a=LF, b=CRLF, c=LF, d=LF. Only line b's content is
	// replaced; every byte outside the span stays byte-exact.
	raw := "a\nb\r\nc\nd\n"
	got, err := ReplaceEOL(raw, "b", "B", false)
	require.NoError(t, err)
	require.Equal(t, "a\nB\r\nc\nd\n", got)
}

func TestReplaceEOLMultilineSpanMapsNewlineForNewline(t *testing.T) {
	// raw layout: a=CRLF, m1=LF, m2=CRLF, z=CRLF. Matched newlines keep
	// their own style (CRLF then LF); the extra newline falls back to
	// the span's last style (LF); the untouched z boundary stays CRLF.
	raw := "a\r\nm1\nm2\r\nz\r\n"
	got, err := ReplaceEOL(raw, "a\r\nm1\nm2", "X\nY\nW", false)
	require.NoError(t, err)
	require.Equal(t, "X\r\nY\nW\r\nz\r\n", got)
}

func TestReplaceEOLFallbackPrefersCurrentThenPreviousBoundary(t *testing.T) {
	// Span without newlines in a mixed file: LF before, CRLF after.
	// The extra newline takes the next line ending after the span (CRLF).
	raw := "l1\nl2\r\nl3\n"
	got, err := ReplaceEOL(raw, "l2", "X\nY\nW", false)
	require.NoError(t, err)
	require.Equal(t, "l1\nX\r\nY\r\nW\r\nl3\n", got)

	// Span on the unterminated last line: no following boundary, so the
	// previous one (LF) applies.
	got, err = ReplaceEOL(raw, "l3", "Z\nW", false)
	require.NoError(t, err)
	require.Equal(t, "l1\nl2\r\nZ\nW\n", got)

	// Mid-line span: the inserted newline takes the next boundary after
	// the span (CRLF), not just an immediately adjacent one.
	got, err = ReplaceEOL("abcd\r\n", "bc", "B\nC", false)
	require.NoError(t, err)
	require.Equal(t, "aB\r\nCd\r\n", got)
}

func TestReplaceEOLMixedLFThenCRLF(t *testing.T) {
	// Replacing across a LF line and a CRLF line: the new text's
	// newline keeps the matched LF; the untouched CRLF boundary after
	// the span survives verbatim.
	raw := "l1\nl2\r\nl3\n"
	got, err := ReplaceEOL(raw, "l1\nl2", "A\nB", false)
	require.NoError(t, err)
	require.Equal(t, "A\nB\r\nl3\n", got)
}

func TestReplaceEOLLeadingNewlineDeletion(t *testing.T) {
	// Deleting "\nb" consumes the CRLF pair after "a" as part of the
	// span and leaves a's own... the file's remaining tail byte-exact.
	raw := "a\r\nb\r\n"
	got, err := ReplaceEOL(raw, "\nb", "", false)
	require.NoError(t, err)
	require.Equal(t, "a\r\n", got)
}

func TestReplaceEOLDeletionPreservesSuffixBytes(t *testing.T) {
	// Deleting a whole LF line from a mixed file leaves the surrounding
	// bytes — including the CRLF above it — byte-exact.
	raw := "head\r\nvictim\ntail\r\n"
	got, err := ReplaceEOL(raw, "victim\n", "", false)
	require.NoError(t, err)
	require.Equal(t, "head\r\ntail\r\n", got)

	// Deleting the final line's trailing newline keeps the CRLF above.
	got, err = ReplaceEOL(raw, "tail\r\n", "", false)
	require.NoError(t, err)
	require.Equal(t, "head\r\nvictim\n", got)
}

func TestReplaceEOLReplaceAllSplicesEachMatchIndependently(t *testing.T) {
	// Each "same\r\n" occurrence keeps its CRLF; the LF-terminated
	// tail is untouched.
	raw := "same\r\nkeep\nsame\r\ntail\n"
	got, err := ReplaceEOL(raw, "same", "dup", true)
	require.NoError(t, err)
	require.Equal(t, "dup\r\nkeep\ndup\r\ntail\n", got)
}

func TestReplaceEOLCreationSeedRestoresSeedEndings(t *testing.T) {
	// The multiedit creation path: seed "a\r\nb\r\n" normalized to
	// "a\nb\n", then old "a\nb" replaced by "A\nB" must restore the
	// seed's CRLF endings.
	got, err := ReplaceEOL("a\r\nb\r\n", "a\nb", "A\nB", false)
	require.NoError(t, err)
	require.Equal(t, "A\r\nB\r\n", got)
}

func TestReplaceEOLEmptyOldIsRefused(t *testing.T) {
	raw := "a\r\nb\r\na\r\n"
	_, err := ReplaceEOL(raw, "", "x", false)
	require.ErrorIs(t, err, ErrOldStringNotFound)
	_, err = ReplaceEOL(raw, "", "x", true)
	require.ErrorIs(t, err, ErrOldStringNotFound)
}

func TestReplaceEOLErrors(t *testing.T) {
	raw := "a\r\nb\r\na\r\n"
	_, err := ReplaceEOL(raw, "zzz", "x", false)
	require.ErrorIs(t, err, ErrOldStringNotFound)

	_, err = ReplaceEOL(raw, "zzz", "x", true)
	require.ErrorIs(t, err, ErrOldStringNotFound)

	_, err = ReplaceEOL(raw, "a", "x", false)
	require.ErrorIs(t, err, ErrMultipleMatches)

	got, err := ReplaceEOL(raw, "a", "x", true)
	require.NoError(t, err)
	require.Equal(t, "x\r\nb\r\nx\r\n", got)
}

func TestReplaceEOLEmptyInputs(t *testing.T) {
	got, err := ReplaceEOL("", "a", "b", false)
	require.ErrorIs(t, err, ErrOldStringNotFound)
	require.Equal(t, "", got)

	got, err = ReplaceEOL("a\r\nb\r\n", "a\r\nb", "", false)
	require.NoError(t, err)
	require.Equal(t, "\r\n", got)
}
