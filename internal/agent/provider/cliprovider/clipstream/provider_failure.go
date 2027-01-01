package clipstream

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"
)

// cliFailureEvidence is separate from arbitrary JSON and noisy stderr diagnostics.
type cliFailureEvidence struct {
	seen            bool
	unresolved      bool // codex/gemini "error" event not yet followed by a successful end
	text            string
	hard, transient bool
}

// cliFailureName names the CLI's event dialect; "" for an unknown CLI.
func cliFailureName(spec CLISpec) string {
	for _, name := range []string{"codex", "claude", "qwen", "gemini"} {
		if strings.HasPrefix(spec.ModelID, "cli-"+name) || strings.TrimSuffix(strings.TrimSuffix(strings.ToLower(filepath.Base(spec.Binary)), ".exe"), ".cmd") == name {
			return name
		}
	}
	return ""
}

// isTurnEnd reports the CLI's final event. A line that does not parse is matched
// by its start: ConPTY may wrap a long final line.
func isTurnEnd(name string, line []byte) bool {
	types := []string{"result"}
	switch name {
	case "":
		return false
	case "codex":
		types = []string{"turn.completed", "turn.failed"}
	}
	var ev struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(line, &ev) == nil {
		return slices.Contains(types, ev.Type)
	}
	return slices.ContainsFunc(types, func(t string) bool {
		return bytes.HasPrefix(line, []byte(`{"type":"`+t+`"`))
	})
}

// eventFields returns the complete top-level fields of a JSON object. For a cut
// line it also names the field the cut is in and returns what is left of it.
func eventFields(line []byte) (fields map[string]json.RawMessage, cutKey string, cutValue []byte, cut bool) {
	fields = map[string]json.RawMessage{}
	dec := json.NewDecoder(bytes.NewReader(line))
	if start, err := dec.Token(); err != nil || start != json.Delim('{') {
		return fields, "", nil, true
	}
	for dec.More() {
		token, err := dec.Token()
		key, ok := token.(string)
		if err != nil || !ok {
			return fields, "", nil, true
		}
		at := dec.InputOffset()
		var value json.RawMessage
		if dec.Decode(&value) != nil {
			return fields, key, bytes.TrimLeft(line[at:], ": \t"), true
		}
		fields[key] = value
	}
	_, err := dec.Token()
	return fields, "", nil, err != nil
}

// cliFailureText accepts only explicit failure channels, never content events.
// A cut final event is a failure unless its complete part says success.
func cliFailureText(name string, line []byte) (string, bool) {
	fields, cutKey, cutValue, cut := eventFields(line)
	if cut && !isTurnEnd(name, line) {
		return "", false
	}
	str := func(key string) string {
		var text string
		_ = json.Unmarshal(fields[key], &text)
		return text
	}
	errorText := func() string {
		if text := str("error"); text != "" {
			return text
		}
		var obj struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(fields["error"], &obj)
		return obj.Message
	}
	status := str("status")
	known := func(text string) (string, bool) {
		if text == "" && cut {
			text = cutFailureText(cutKey, cutValue)
		}
		if text == "" && status != "" {
			text = "result status " + status
		}
		return text, true
	}
	switch kind := str("type"); name {
	case "codex":
		switch kind {
		case "error":
			return str("message"), true
		case "turn.failed":
			return known(errorText())
		}
	case "gemini":
		if kind == "error" && str("severity") == "error" {
			return str("message"), true
		}
		if kind == "result" && status != "success" && (status != "" || cut) {
			return known(errorText())
		}
	case "claude", "qwen":
		if kind != "result" {
			return "", false
		}
		// The spend cap of --max-budget-usd ends the run with its own subtype.
		if subtype := str("subtype"); subtype == "error_max_budget_usd" {
			return subtype + ": the max-cost cap passed to the CLI is spent", true
		}
		isError := string(fields["is_error"])
		if isError == "true" || status != "" && status != "success" || cut && isError != "false" {
			return known(strings.TrimSpace(strings.Join([]string{str("result"), errorText(), str("message")}, "\n")))
		}
	}
	return "", false
}

// cutFailureText saves the readable start of the field a cut event ends in.
func cutFailureText(key string, value []byte) string {
	const unknown = "the final event of the CLI is cut"
	if !slices.Contains([]string{"error", "message", "result"}, key) || len(value) == 0 {
		return unknown
	}
	if value[0] == '{' {
		fields, innerKey, innerValue, _ := eventFields(value)
		var text string
		if json.Unmarshal(fields["message"], &text) == nil && text != "" {
			return text
		}
		if innerKey != "message" {
			return unknown
		}
		value = innerValue
	}
	// The cut may split an escape; a surrogate pair takes 12 bytes.
	for drop := 0; drop <= 12 && drop < len(value); drop++ {
		var text string
		if json.Unmarshal(append(slices.Clone(value[:len(value)-drop]), '"'), &text) == nil && strings.TrimSpace(text) != "" {
			return strings.TrimSpace(text)
		}
	}
	return unknown
}

// failed: codex and gemini also emit "error" for troubles they recover from, so
// such an event is terminal only when the turn does not complete after it.
func (e *cliFailureEvidence) failed() bool { return e.seen || e.unresolved }

func (e *cliFailureEvidence) add(name string, line []byte) {
	text, failed := cliFailureText(name, line)
	recovers := name == "codex" || name == "gemini"
	ended := isTurnEnd(name, line)
	if !failed {
		if recovers && ended && !e.seen {
			*e = cliFailureEvidence{}
		}
		return
	}
	if recovers && !ended {
		e.unresolved = true
	} else {
		e.seen = true
	}
	hard, transient := cliLimitText(text)
	e.transient = e.transient || transient
	// Classify before bounding, and reserve failure evidence independently of stderr.
	if e.text == "" || hard || transient {
		e.text = boundedFailureText(strings.TrimSpace(e.text + "\n" + text))
	}
	e.hard = e.hard || hard
}

func lowerASCII(text string) string {
	lower := []byte(text)
	for i, b := range lower {
		if b >= 'A' && b <= 'Z' {
			lower[i] += 'a' - 'A'
		}
	}
	return string(lower)
}

// boundedFailureText reserves keyword/reset contexts before clipping noisy text.
func boundedFailureText(text string) string {
	if len(text) <= maxExitDiagnostics {
		return text
	}
	lower := lowerASCII(text)
	prefixEnd := 1024
	for prefixEnd > 0 && !utf8.RuneStart(text[prefixEnd]) {
		prefixEnd--
	}
	out := text[:prefixEnd]
	for _, word := range []string{"usage limit", "hit your limit", "hit your usage limit", "limit reached", "limit will reset", "reset at", "resets ", "try again at", "quota", "usage_limit_reached", "per minute", "overloaded", "requests"} {
		if i := strings.Index(lower, word); i >= 0 {
			start, end := max(0, i-64), min(len(text), i+320)
			for start > 0 && !utf8.RuneStart(text[start]) {
				start--
			}
			for end < len(text) && !utf8.RuneStart(text[end]) {
				end++
			}
			out += "\n...\n" + text[start:end]
		}
	}
	suffixStart := len(text) - 1024
	for suffixStart < len(text) && !utf8.RuneStart(text[suffixStart]) {
		suffixStart++
	}
	out += "\n...\n" + text[suffixStart:]
	return out
}

// cliExitError describes a failed exit or an explicit failure event.
func cliExitError(binary string, waitErr error, stderr string, diagnostics exitDiagnostics, failure cliFailureEvidence) error {
	var exitErr error
	if waitErr == nil {
		exitErr = fmt.Errorf("%s failed: CLI failure event", binary)
	} else if stderr != "" {
		exitErr = fmt.Errorf("%s failed: %w\nstderr: %s", binary, waitErr, stderr)
	} else if merged := strings.TrimSpace(diagnostics.text); merged != "" {
		// Merged (NoPTY) mode has no separate stderr; the bounded,
		// sanitized non-JSON output is the only explanation of the exit.
		exitErr = fmt.Errorf("%s failed: %w\noutput: %s", binary, waitErr, tailString(merged, 1000))
	} else {
		exitErr = fmt.Errorf("%s failed: %w", binary, waitErr)
	}
	if failure.text != "" {
		exitErr = fmt.Errorf("%w\nfailure: %s", exitErr, failure.text)
	}
	return mapCLIExitError(exitErr, stderr, diagnostics, failure)
}
