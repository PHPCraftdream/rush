package reports

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/PHPCraftdream/rush/internal/app"
	out "github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit/out"
	"github.com/spf13/cobra"
)

type checkedResult struct {
	Report        string   `json:"report"`
	Capture       string   `json:"capture"`
	Mirror        string   `json:"mirror"`
	Freshness     string   `json:"freshness"`
	SessionID     string   `json:"session_id"`
	ExitReason    string   `json:"exit_reason"`
	Error         string   `json:"error"`
	FinalText     string   `json:"final_text"`
	Warnings      []string `json:"warnings"`
	Review        string   `json:"review"`
	ReviewVerdict string   `json:"review_verdict"`
	Details       string   `json:"details"`
}

var mainCheckoutRootForCheckedResult = out.MainCheckoutRoot

func runCheckedResult(cmd *cobra.Command, session, capture string, asJSON bool) error {
	// Invalid arguments are exit 2 before any environment-dependent exit 1.
	if unsafeSessionID(session) || capture == "" {
		return checkedArgumentError{"invalid checked-result arguments"}
	}
	root, err := mainCheckoutRootForCheckedResult()
	if err != nil {
		return checkedEmit(cmd.OutOrStdout(), checkedResult{Report: "unreadable", Capture: "unreadable", Mirror: "unreadable", Freshness: "unverified", Details: "cannot prove capture is distinct from the shared mirror"}, asJSON, 1)
	}
	return runCheckedResultAt(cmd, session, capture, asJSON, filepath.Join(root, ".rush", "stdin", session+".out"), false)
}

func runCheckedResultAt(cmd *cobra.Command, session, capture string, asJSON bool, mirrorPath string, mirrorResolveFailed bool) error {
	if unsafeSessionID(session) || capture == "" {
		return checkedArgumentError{"invalid checked-result arguments"}
	}
	st, err := os.Lstat(capture)
	if err != nil {
		status := "unreadable"
		if os.IsNotExist(err) {
			status = "absent"
		}
		mirror := mirrorStatusWithoutCapture(mirrorPath, mirrorResolveFailed)
		result := checkedResult{Report: status, Capture: status, Mirror: mirror, Freshness: "unverified"}
		if mirrorResolveFailed {
			result.Details = "cannot prove capture is distinct from the shared mirror"
		}
		return checkedEmit(cmd.OutOrStdout(), result, asJSON, 1)
	}
	if !st.Mode().IsRegular() {
		return checkedArgumentError{"capture must be a regular file, not a symlink or directory"}
	}
	f, err := os.Open(capture)
	if err != nil {
		return checkedEmit(cmd.OutOrStdout(), checkedResult{Report: "unreadable", Capture: "unreadable", Mirror: "unreadable", Freshness: "unverified"}, asJSON, 1)
	}
	opened, err := f.Stat()
	if err != nil || !opened.Mode().IsRegular() {
		_ = f.Close()
		return checkedArgumentError{"capture must be a regular file"}
	}
	if mirrorPath != "" {
		ms, statErr := os.Stat(mirrorPath)
		if statErr == nil && os.SameFile(opened, ms) {
			_ = f.Close()
			return checkedEmit(cmd.OutOrStdout(), checkedResult{Report: "alias", Capture: "alias", Mirror: "alias", Freshness: "unverified"}, asJSON, 1)
		}
		if statErr == nil && !ms.Mode().IsRegular() {
			// A FIFO or device at the mirror path must never be read (it can block).
			_ = f.Close()
			return checkedEmit(cmd.OutOrStdout(), checkedResult{Report: "unreadable", Capture: "present", Mirror: "unreadable", Freshness: "unverified", Details: "shared mirror is not a regular file"}, asJSON, 1)
		}
		if statErr != nil && !os.IsNotExist(statErr) {
			_ = f.Close()
			return checkedEmit(cmd.OutOrStdout(), checkedResult{Report: "unreadable", Capture: "present", Mirror: "unreadable", Freshness: "unverified", Details: "cannot prove capture is distinct from the shared mirror"}, asJSON, 1)
		}
	}
	raw, readErr := io.ReadAll(f)
	closeErr := f.Close()
	if readErr != nil || closeErr != nil {
		return checkedEmit(cmd.OutOrStdout(), checkedResult{Report: "unreadable", Capture: "unreadable", Mirror: "unreadable", Freshness: "unverified", Details: "cannot prove capture is distinct from the shared mirror"}, asJSON, 1)
	}
	if mirrorResolveFailed {
		return checkedEmit(cmd.OutOrStdout(), checkedResult{Report: "unreadable", Capture: "present", Mirror: "unreadable", Freshness: "unverified", Details: "cannot prove capture is distinct from the shared mirror"}, asJSON, 1)
	}
	result := checkedResult{Report: "malformed", Capture: "present", Mirror: "absent", Freshness: "unverified"}
	if mirrorPath != "" {
		mb, e := os.ReadFile(mirrorPath)
		result.Mirror = compareMirror(raw, mb, e)
		if e != nil && !os.IsNotExist(e) {
			result.Report = "unreadable"
			result.Details = "cannot prove capture is distinct from the shared mirror"
			return checkedEmit(cmd.OutOrStdout(), result, asJSON, 1)
		}
	}
	if len(raw) == 0 {
		result.Report = "absent"
		result.Capture = "empty"
		if result.Mirror == "equal" || result.Mirror == "different" {
			result.Mirror = "not_this_output"
		}
		return checkedEmit(cmd.OutOrStdout(), result, asJSON, 1)
	}
	if !utf8.Valid(raw) {
		return checkedEmit(cmd.OutOrStdout(), result, asJSON, 1)
	}
	var fields map[string]json.RawMessage
	if e := json.Unmarshal(raw, &fields); e != nil {
		trimmed := bytes.TrimSpace(raw)
		if json.Valid(trimmed) && len(trimmed) > 0 && trimmed[0] != '{' {
			result.Report = "non_object"
		}
		return checkedEmit(cmd.OutOrStdout(), result, asJSON, 1)
	}
	if fields == nil {
		result.Report = "non_object"
		return checkedEmit(cmd.OutOrStdout(), result, asJSON, 1)
	}
	getString := func(key string) (string, bool) {
		v, ok := fields[key]
		if !ok || bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
			return "", false
		}
		var s string
		if json.Unmarshal(v, &s) != nil {
			return "", false
		}
		return s, true
	}
	id, idOK := getString("session_id")
	reason, reasonOK := getString("exit_reason")
	text, textOK := getString("final_text")
	if !idOK || !reasonOK || !textOK {
		result.Report = "wrong_shape"
		return checkedEmit(cmd.OutOrStdout(), result, asJSON, 1)
	}
	if id != session {
		result.Report = "wrong_id"
		return checkedEmit(cmd.OutOrStdout(), result, asJSON, 1)
	}
	var env app.RunResult
	if json.Unmarshal(raw, &env) != nil {
		result.Report = "wrong_shape"
		return checkedEmit(cmd.OutOrStdout(), result, asJSON, 1)
	}
	if w, ok := fields["warnings"]; ok {
		var warningValues []json.RawMessage
		if bytes.Equal(bytes.TrimSpace(w), []byte("null")) || json.Unmarshal(w, &warningValues) != nil {
			result.Report = "wrong_shape"
			return checkedEmit(cmd.OutOrStdout(), result, asJSON, 1)
		}
		// json.Unmarshal above populated the field already; rebuild it only after
		// validating each element so warnings are not duplicated.
		env.Warnings = nil
		for _, value := range warningValues {
			var warning string
			if bytes.Equal(bytes.TrimSpace(value), []byte("null")) || json.Unmarshal(value, &warning) != nil {
				result.Report = "wrong_shape"
				return checkedEmit(cmd.OutOrStdout(), result, asJSON, 1)
			}
			env.Warnings = append(env.Warnings, warning)
		}
	}
	for _, k := range []string{"error", "review", "review_verdict"} {
		if _, present := fields[k]; present {
			if _, valid := getString(k); !valid {
				result.Report = "wrong_shape"
				return checkedEmit(cmd.OutOrStdout(), result, asJSON, 1)
			}
		}
	}
	result.SessionID = id
	result.ExitReason = reason
	result.Error = env.Error
	result.FinalText = text
	result.Warnings = env.Warnings
	result.Review = env.Review
	result.ReviewVerdict = env.ReviewVerdict
	if reason == "awaiting_answer" {
		result.Report = "pause"
		result.Details = env.Error
	} else if strings.TrimSpace(text) == "" {
		result.Report = "empty"
	} else {
		result.Report = "present"
	}
	code := 0
	if result.Report != "present" {
		code = 1
	}
	return checkedEmit(cmd.OutOrStdout(), result, asJSON, code)
}

func mirrorStatusWithoutCapture(path string, resolveFailed bool) string {
	if resolveFailed {
		return "unreadable"
	}
	if path == "" {
		return "absent"
	}
	_, err := os.Stat(path)
	if err == nil {
		return "not_this_output"
	}
	if os.IsNotExist(err) {
		return "absent"
	}
	return "unreadable"
}

func compareMirror(raw, mirror []byte, err error) string {
	if err == nil {
		if bytes.Equal(raw, mirror) {
			return "equal"
		}
		return "different"
	}
	if os.IsNotExist(err) {
		return "absent"
	}
	return "unreadable"
}

func unsafeSessionID(s string) bool {
	if s == "" || s == "." || s == ".." || strings.HasSuffix(s, ".") || filepath.Base(s) != s || windowsReservedDeviceID(s) {
		return true
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z') && !(r >= 'A' && r <= 'Z') && !(r >= '0' && r <= '9') && r != '-' && r != '_' && r != '.' {
			return true
		}
	}
	return false
}

func windowsReservedDeviceID(s string) bool {
	base := strings.ToUpper(strings.SplitN(s, ".", 2)[0])
	switch base {
	case "CON", "PRN", "AUX", "NUL":
		return true
	}
	if len(base) == 4 && (strings.HasPrefix(base, "COM") || strings.HasPrefix(base, "LPT")) && base[3] >= '1' && base[3] <= '9' {
		return true
	}
	return false
}

func checkedEmit(w io.Writer, r checkedResult, asJSON bool, code int) error {
	if asJSON {
		b, _ := json.Marshal(r)
		if _, e := fmt.Fprintln(w, string(b)); e != nil {
			return e
		}
	} else {
		fmt.Fprintf(w, "report=%s\ncapture=%s\nmirror=%s\nfreshness=%s\n", r.Report, r.Capture, r.Mirror, r.Freshness)
		if r.SessionID != "" {
			fmt.Fprintf(w, "session: %s\nexit reason: %s\n", r.SessionID, r.ExitReason)
		}
		if r.Error != "" {
			fmt.Fprintf(w, "error: %s\n", r.Error)
		}
		if r.FinalText != "" {
			fmt.Fprintf(w, "final text:\n%s\n", r.FinalText)
		}
		for _, x := range r.Warnings {
			fmt.Fprintf(w, "warning: %s\n", x)
		}
		if r.Review != "" {
			fmt.Fprintf(w, "review:\n%s\n", r.Review)
		}
		if r.ReviewVerdict != "" {
			fmt.Fprintf(w, "review verdict: %s\n", r.ReviewVerdict)
		}
		if r.Details != "" {
			fmt.Fprintf(w, "details: %s\n", r.Details)
		}
	}
	if code != 0 {
		return checkedExitError{code}
	}
	return nil
}

type checkedExitError struct{ code int }

func (e checkedExitError) Error() string { return fmt.Sprintf("checked result status %d", e.code) }
func (e checkedExitError) ExitCode() int { return e.code }

type checkedArgumentError struct{ message string }

func (e checkedArgumentError) Error() string { return e.message }
func (e checkedArgumentError) ExitCode() int { return 2 }
