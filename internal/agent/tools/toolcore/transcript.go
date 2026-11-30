package toolcore

import "strings"

// collapseWhitespace flattens runs of whitespace (including newlines) into
// single spaces so a multiline tool input renders on one preview line.
func collapseWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// firstLine returns the first non-empty, trimmed line of s, or "" when s is
// blank. Used to collapse a multi-line thinking block into a one-line preview.
func firstLine(s string) string {
	for _, line := range strings.Split(strings.TrimSpace(s), "\n") {
		if l := strings.TrimSpace(line); l != "" {
			return l
		}
	}
	return ""
}

// truncatePreview shortens s to max runes, appending an ellipsis when
// truncation actually happened. Counts runes (not bytes) so multibyte
// characters are never cut mid-encoding.
func truncatePreview(s string, max int) string {
	if max <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	if max == 1 {
		return string(runes[:1])
	}
	return string(runes[:max-1]) + "…"
}
