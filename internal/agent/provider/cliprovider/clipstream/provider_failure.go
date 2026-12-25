package clipstream

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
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

// cliFailureText accepts only explicit failure channels, never content events.
func cliFailureText(name string, line []byte) (string, bool) {
	var ev struct {
		Type     string          `json:"type"`
		IsError  bool            `json:"is_error"`
		Result   string          `json:"result"`
		Message  string          `json:"message"`
		Error    json.RawMessage `json:"error"`
		Status   string          `json:"status"`
		Severity string          `json:"severity"`
		Subtype  string          `json:"subtype"`
	}
	if json.Unmarshal(line, &ev) != nil {
		return "", false
	}
	errorText := func() string {
		var text string
		if json.Unmarshal(ev.Error, &text) == nil {
			return text
		}
		var obj struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(ev.Error, &obj) == nil {
			return obj.Message
		}
		return ""
	}
	switch name {
	case "codex":
		switch ev.Type {
		case "error":
			return ev.Message, true
		case "turn.failed":
			return errorText(), true
		}
	case "gemini":
		switch {
		case ev.Type == "error" && ev.Severity == "error":
			return ev.Message, true
		case ev.Type == "result" && ev.Status == "error":
			return errorText(), true
		}
	case "claude", "qwen":
		// The spend cap of --max-budget-usd ends the run with its own subtype.
		if ev.Type == "result" && ev.Subtype == "error_max_budget_usd" {
			return ev.Subtype + ": the max-cost cap passed to the CLI is spent", true
		}
		if ev.Type == "result" && ev.IsError {
			return strings.TrimSpace(strings.Join([]string{ev.Result, errorText(), ev.Message}, "\n")), true
		}
	}
	return "", false
}

// failed: codex and gemini also emit "error" for troubles they recover from, so
// such an event is terminal only when the turn does not complete after it.
func (e *cliFailureEvidence) failed() bool { return e.seen || e.unresolved }

func (e *cliFailureEvidence) add(name string, line []byte) {
	var ev struct {
		Type   string `json:"type"`
		Status string `json:"status"`
	}
	_ = json.Unmarshal(line, &ev)
	completed := name == "codex" && ev.Type == "turn.completed" ||
		name == "gemini" && ev.Type == "result" && ev.Status != "error"
	if completed && !e.seen {
		*e = cliFailureEvidence{}
		return
	}
	text, ok := cliFailureText(name, line)
	if !ok {
		return
	}
	if (name == "codex" || name == "gemini") && ev.Type == "error" {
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

// boundedFailureText reserves keyword/reset contexts before clipping noisy text.
func boundedFailureText(text string) string {
	if len(text) <= maxExitDiagnostics {
		return text
	}
	lower := strings.ToLower(text)
	out := text[:1024]
	for _, word := range []string{"usage limit", "hit your limit", "hit your usage limit", "limit reached", "limit will reset", "reset at", "resets ", "try again at", "quota", "usage_limit_reached", "per minute", "overloaded", "requests"} {
		if i := strings.Index(lower, word); i >= 0 {
			start, end := max(0, i-64), min(len(text), i+320)
			out += "\n...\n" + text[start:end]
		}
	}
	out += "\n...\n" + text[len(text)-1024:]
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
