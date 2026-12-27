package fsext

import (
	"errors"
	"strings"
)

// Sentinel errors returned by ReplaceEOL so callers (the edit tool
// family) can map them onto their own user-facing messages.
var (
	// ErrOldStringNotFound: the normalized old text does not occur in raw.
	ErrOldStringNotFound = errors.New("old_string not found")
	// ErrMultipleMatches: old occurs more than once and replaceAll is false.
	ErrMultipleMatches = errors.New("old_string appears multiple times")
)

// ReplaceEOL applies one normalized find-and-replace op to raw with
// exact provenance: raw's bytes outside each matched span are copied
// verbatim, so untouched line endings stay byte-exact even in mixed
// files. Inside a replaced span, the k-th newline of the new text
// inherits the ending style of the k-th newline of the matched old
// span; extra newlines inherit the span's last style, or — when the
// old span has no newline — the next line ending after the span, else
// the preceding one, else LF. old and new are
// normalized to LF at entry; an empty old is a no-op guard.
func ReplaceEOL(raw, old, new string, replaceAll bool) (string, error) {
	old = strings.ReplaceAll(old, "\r\n", "\n")
	new = strings.ReplaceAll(new, "\r\n", "\n")
	if !strings.Contains(raw, "\r\n") {
		return replaceExact(raw, old, new, replaceAll)
	}

	norm := strings.ReplaceAll(raw, "\r\n", "\n")
	// rawIdx[k] maps norm[k] into raw. A CRLF pair is consumed in one
	// iteration and mapped to the "\r" that starts it, so every raw
	// byte outside a matched span — including the \r of a boundary
	// right after one — survives verbatim. The extra slot maps the end
	// of norm to the end of raw.
	rawIdx := make([]int, len(norm)+1)
	k := 0
	for i := 0; i < len(raw); i++ {
		rawIdx[k] = i
		if raw[i] == '\r' && i+1 < len(raw) && raw[i+1] == '\n' {
			i++
		}
		k++
	}
	rawIdx[len(norm)] = len(raw)

	spans, err := matchSpans(norm, old, replaceAll)
	if err != nil {
		return "", err
	}

	var b strings.Builder
	b.Grow(len(raw))
	prevRaw := 0
	for j := 0; j+1 < len(spans); j += 2 {
		s, e := spans[j], spans[j+1]
		b.WriteString(raw[prevRaw:rawIdx[s]])
		b.WriteString(renderSpanEOL(new, norm, raw, rawIdx, s, e))
		prevRaw = rawIdx[e]
	}
	b.WriteString(raw[prevRaw:])
	return b.String(), nil
}

// replaceExact is the LF-only fast path.
func replaceExact(content, old, new string, replaceAll bool) (string, error) {
	spans, err := matchSpans(content, old, replaceAll)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	prev := 0
	for j := 0; j+1 < len(spans); j += 2 {
		b.WriteString(content[prev:spans[j]])
		b.WriteString(new)
		prev = spans[j+1]
	}
	b.WriteString(content[prev:])
	return b.String(), nil
}

// matchSpans returns the [start,end) offsets of old in content as a
// flat slice of pairs: every occurrence when replaceAll (non-
// overlapping, left to right), exactly one otherwise. An empty old is
// refused (it would loop forever); errors are the sentinels above.
func matchSpans(content, old string, replaceAll bool) ([]int, error) {
	if old == "" {
		return nil, ErrOldStringNotFound
	}
	if replaceAll {
		if !strings.Contains(content, old) {
			return nil, ErrOldStringNotFound
		}
		var spans []int
		for pos := 0; ; {
			idx := strings.Index(content[pos:], old)
			if idx < 0 {
				break
			}
			s := pos + idx
			spans = append(spans, s, s+len(old))
			pos = s + len(old)
		}
		return spans, nil
	}
	first := strings.Index(content, old)
	if first < 0 {
		return nil, ErrOldStringNotFound
	}
	if strings.LastIndex(content, old) != first {
		return nil, ErrMultipleMatches
	}
	return []int{first, first + len(old)}, nil
}

// renderSpanEOL re-renders newText with the raw file's local ending
// styles, as described on ReplaceEOL.
func renderSpanEOL(newText, norm, raw string, rawIdx []int, s, e int) string {
	if !strings.Contains(newText, "\n") {
		return newText
	}

	spanNewlines := newlineOffsets(norm[s:e])
	fallbackCRLF := false
	if n := len(spanNewlines); n > 0 {
		fallbackCRLF = boundaryCRLF(norm, raw, rawIdx, s+spanNewlines[n-1])
	} else {
		// No newline inside the span: use the next line ending after it
		// (possibly mid-line), else the last one before it.
		if off := strings.IndexByte(norm[e:], '\n'); off >= 0 {
			fallbackCRLF = boundaryCRLF(norm, raw, rawIdx, e+off)
		} else if prev := strings.LastIndexByte(norm[:s], '\n'); prev >= 0 {
			fallbackCRLF = boundaryCRLF(norm, raw, rawIdx, prev)
		}
	}

	var b strings.Builder
	prev := 0
	k := 0
	for m := 0; m < len(newText); m++ {
		if newText[m] != '\n' {
			continue
		}
		b.WriteString(newText[prev:m])
		if k < len(spanNewlines) {
			// Matched newlines keep their own style, LF included.
			if boundaryCRLF(norm, raw, rawIdx, s+spanNewlines[k]) {
				b.WriteString("\r\n")
			} else {
				b.WriteString("\n")
			}
		} else if fallbackCRLF {
			b.WriteString("\r\n")
		} else {
			b.WriteString("\n")
		}
		k++
		prev = m + 1
	}
	b.WriteString(newText[prev:])
	return b.String()
}

// newlineOffsets returns the indexes of every '\n' in s.
func newlineOffsets(s string) []int {
	var out []int
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			out = append(out, i)
		}
	}
	return out
}

// boundaryCRLF reports whether the newline at norm position p was CRLF
// in raw: rawIdx[p] starts the pair ("\r") for CRLF, or is the "\n"
// itself for LF. Works for p == 0.
func boundaryCRLF(norm, raw string, rawIdx []int, p int) bool {
	return p >= 0 && p < len(norm) && norm[p] == '\n' &&
		rawIdx[p] < len(raw) && raw[rawIdx[p]] == '\r'
}
