package reports

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func checkedHarness(t *testing.T, session, capture string, jsonMode bool) (string, error) {
	return checkedHarnessMirror(t, session, capture, jsonMode, "")
}

func checkedHarnessMirror(t *testing.T, session, capture string, jsonMode bool, mirror string) (string, error) {
	t.Helper()
	cmd, out := newResultHarness(t)
	err := runCheckedResultAt(cmd, session, capture, jsonMode, mirror, false)
	return out.String(), err
}

func checkedEnv(id, text string) string {
	return `{"session_id":"` + id + `","exit_reason":"stop","final_text":"` + text + `","error":"","warnings":["warn"],"review":"review","review_verdict":"fail"}`
}

func assertCode(t *testing.T, err error, code int) {
	t.Helper()
	if code == 0 {
		require.NoError(t, err)
		return
	}
	require.Error(t, err)
	var ec interface{ ExitCode() int }
	require.True(t, errors.As(err, &ec))
	require.Equal(t, code, ec.ExitCode())
}

// Revert-check: routing through the legacy resolver or sourcing text from an existing previous mirror defeats capture ownership; first report oracle: absent capture is report=absent.
func TestCheckedCaptureNeverFallsBack(t *testing.T) {
	dir := t.TempDir()
	mirror := filepath.Join(dir, "s1.out")
	stale := []byte(checkedEnv("s1", "yesterday"))
	require.NoError(t, os.WriteFile(mirror, stale, 0o600))
	_, err := os.Stat(mirror)
	require.NoError(t, err, "previous shared-mirror fixture must exist")
	cases := []struct {
		name   string
		data   []byte
		report string
	}{{"absent", nil, "absent"}, {"empty", []byte{}, "absent"}, {"malformed", []byte("{"), "malformed"}, {"wrong-id", []byte(checkedEnv("other", "yesterday")), "wrong_id"}}
	for _, tc := range cases {
		p := filepath.Join(dir, tc.name+".out")
		if tc.name != "absent" {
			require.NoError(t, os.WriteFile(p, tc.data, 0o600))
		}
		out, err := checkedHarnessMirror(t, "s1", p, true, mirror)
		assertCode(t, err, 1)
		var got checkedResult
		require.NoError(t, json.Unmarshal([]byte(out), &got))
		require.Equal(t, tc.report, got.Report)
		wantMirror := "different"
		if tc.name == "absent" || tc.name == "empty" {
			wantMirror = "not_this_output"
		}
		require.Equal(t, wantMirror, got.Mirror, "diagnostic must describe available bytes without supplying text")
		require.NotContains(t, out, "yesterday")
	}
}

// Revert-check: accepting wrong identity, misreporting real mirror states, or missing same-file aliases violates provenance; first assertion: wrong_id.
func TestCheckedCaptureBinding(t *testing.T) {
	dir := t.TempDir()
	capture := filepath.Join(dir, "capture.out")
	content := []byte(checkedEnv("s1", "fresh"))
	require.NoError(t, os.WriteFile(capture, content, 0o600))
	wrongPath := filepath.Join(dir, "wrong.out")
	require.NoError(t, os.WriteFile(wrongPath, []byte(checkedEnv("other", "current")), 0o600))
	output, err := checkedHarnessMirror(t, "s1", wrongPath, true, filepath.Join(dir, "old.out"))
	assertCode(t, err, 1)
	var wrong checkedResult
	require.NoError(t, json.Unmarshal([]byte(output), &wrong))
	require.Equal(t, "wrong_id", wrong.Report)
	for _, tc := range []struct {
		name   string
		data   []byte
		exists bool
		want   string
	}{{"equal", content, true, "equal"}, {"different", []byte("prior"), true, "different"}, {"absent", nil, false, "absent"}} {
		mirror := filepath.Join(dir, tc.name+".mirror")
		if tc.exists {
			require.NoError(t, os.WriteFile(mirror, tc.data, 0o600))
		}
		output, err = checkedHarnessMirror(t, "s1", capture, true, mirror)
		assertCode(t, err, 0)
		var got checkedResult
		require.NoError(t, json.Unmarshal([]byte(output), &got))
		require.Equal(t, tc.want, got.Mirror)
		require.Equal(t, "unverified", got.Freshness)
	}
	unreadable := filepath.Join(dir, "unreadable")
	require.NoError(t, os.Mkdir(unreadable, 0o700))
	output, err = checkedHarnessMirror(t, "s1", capture, true, unreadable)
	assertCode(t, err, 1)
	var unread checkedResult
	require.NoError(t, json.Unmarshal([]byte(output), &unread))
	require.Equal(t, "unreadable", unread.Mirror)
	for _, alias := range []string{capture, filepath.Join(dir, "hardlink.out")} {
		if alias != capture {
			if e := os.Link(capture, alias); e != nil {
				continue
			}
		}
		output, err = checkedHarnessMirror(t, "s1", capture, true, alias)
		assertCode(t, err, 1)
		var got checkedResult
		require.NoError(t, json.Unmarshal([]byte(output), &got))
		require.Equal(t, "alias", got.Report)
		require.Equal(t, "alias", got.Mirror)
	}
}

// Revert-check: using reviewer/child text, dropping metadata, or classifying awaiting_answer as empty violates executor/review distinction; first assertion: report=pause.
func TestCheckedReportAndReview(t *testing.T) {
	for _, tc := range []struct{ reason, text, report string }{{"awaiting_answer", "", "pause"}, {"stop", "   ", "empty"}} {
		p := writeEnv(t, "case.out", `{"session_id":"s1","exit_reason":"`+tc.reason+`","final_text":"`+tc.text+`","error":"question details","warnings":["warn"],"review":"review text","review_verdict":"fail","sub_agent_outputs":[{"final_text":"child substitute"}]}`)
		out, err := checkedHarness(t, "s1", p, false)
		assertCode(t, err, 1)
		require.Contains(t, out, "report="+tc.report)
		require.Contains(t, out, "error: question details")
		require.Contains(t, out, "warning: warn")
		require.Contains(t, out, "review text")
		require.Contains(t, out, "review verdict: fail")
		require.NotContains(t, out, "child substitute")
	}
	p := writeEnv(t, "present.out", checkedEnv("s1", "executor"))
	out, err := checkedHarness(t, "s1", p, true)
	assertCode(t, err, 0)
	var got checkedResult
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	require.Equal(t, "present", got.Report)
	require.Equal(t, "executor", got.FinalText)
	require.Equal(t, []string{"warn"}, got.Warnings)
}

// Revert-check: wrong checked-mode argument count must return typed exit 2; first assertion: errors.As finds ExitCode on missing-session error.
func TestCheckedResultModes(t *testing.T) {
	p := writeEnv(t, "attempt.out", checkedEnv("s1", "ok"))
	for _, mode := range [][]string{{"--review"}, {"--history"}, {"--field", "final_text"}} {
		cmd, _ := newResultHarness(t)
		args := []string{"s1", "--check-capture", p}
		args = append(args, mode...)
		cmd.SetArgs(args)
		assertCode(t, cmd.Execute(), 2)
	}
	for _, args := range [][]string{{"--check-capture", p}, {"s1", "extra", "--check-capture", p}} {
		cmd := NewResultCmd()
		cmd.SilenceUsage = true
		cmd.SetArgs(args)
		assertCode(t, cmd.Execute(), 2)
	}
	cmd := NewResultCmd()
	cmd.SilenceUsage = true
	cmd.SetArgs([]string{"s1", "--check-capture"})
	assertCode(t, cmd.Execute(), 2)
	// Revert-check: trailing-dot IDs can alias after Windows path normalization; first assertion: ExitCode is 2.
	for _, id := range []string{"bad:id", "CON", "con.foo", "PRN.txt", "AUX", "NUL", "COM1", "com9.log", "LPT1", "lpt9.data", "name.", "bad|id", "bad\x00id"} {
		cmd := NewResultCmd()
		cmd.SilenceUsage = true
		cmd.SetArgs([]string{id, "--check-capture", p})
		assertCode(t, cmd.Execute(), 2)
	}
	for _, raw := range []string{`null`, `[]`, `{"session_id":null,"exit_reason":"stop","final_text":"x"}`, `{"session_id":"s1","exit_reason":null,"final_text":"x"}`, `{"session_id":"s1","exit_reason":"stop","final_text":null}`, `{"session_id":"s1","exit_reason":"stop","final_text":"x","warnings":null}`, `{"session_id":"s1","exit_reason":"stop","final_text":"x","review":7}`} {
		p = writeEnv(t, "shape.out", raw)
		out, err := checkedHarness(t, "s1", p, true)
		assertCode(t, err, 1)
		require.NotContains(t, out, "report=present")
	}
}

// Revert-check: re-marshalling old --json results changes exact bytes; first assertion: output bytes equal source bytes.
func TestLegacyResultJSONByteIdentical(t *testing.T) {
	cmd, out := newResultHarness(t)
	p := writeEnv(t, "legacy.out", checkedEnv("s1", "ok"))
	raw, err := os.ReadFile(p)
	require.NoError(t, err)
	cmd.SetArgs([]string{p, "--json"})
	require.NoError(t, cmd.Execute())
	require.True(t, bytes.Equal(raw, out.Bytes()))
}

// Revert-check: restoring NoOptDefVal, dropping parser error typing, or bypassing real Cobra parsing fails the first typed exit-2 assertion.
func TestCheckedResultPublicFlagParsing(t *testing.T) {
	p := writeEnv(t, "parser.out", checkedEnv("s1", "ok"))
	invoke := func(args ...string) (string, error) {
		t.Helper()
		cmd := NewResultCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SilenceUsage = true
		cmd.SetArgs(args)
		err := cmd.Execute()
		return out.String(), err
	}
	var spacedResult checkedResult
	for i, args := range [][]string{{"s1", "--check-capture", p, "--json"}, {"s1", "--check-capture=" + p, "--json"}} {
		out, err := invoke(args...)
		assertCode(t, err, 0)
		var got checkedResult
		require.NoError(t, json.Unmarshal([]byte(out), &got))
		require.Equal(t, "present", got.Report)
		if i == 0 {
			spacedResult = got
		} else {
			require.Equal(t, spacedResult, got)
		}
	}
	for _, args := range [][]string{{"s1", "--check-capture"}, {"s1", "--unknown-result-flag"}, {"s1", "--check-capture", p, "--json=perhaps"}} {
		_, err := invoke(args...)
		assertCode(t, err, 2)
	}
	_, err := invoke("bad:id", "--check-capture", p)
	require.Error(t, err)
	var ec interface{ ExitCode() int }
	require.True(t, errors.As(err, &ec))
	require.Equal(t, 2, ec.ExitCode())
	require.Contains(t, err.Error(), "invalid checked-result arguments")
	_, err = invoke("s1", "extra", "--check-capture", p)
	require.Error(t, err)
	require.True(t, errors.As(err, &ec))
	require.Equal(t, 2, ec.ExitCode())
	require.Contains(t, err.Error(), "--check-capture requires exactly one full session ID")
	for _, args := range [][]string{{"s1", "--check-capture", p, "--review"}, {"s1", "--check-capture", p, "--history"}, {"s1", "--check-capture", p, "--field", "final_text"}} {
		_, err := invoke(args...)
		require.Error(t, err)
		require.Contains(t, err.Error(), "incompatible")
	}
}

// Revert-check: treating valid scalar/array JSON as malformed or accepting a null warning element/invalid UTF-8 fails first report assertion.
func TestCheckedResultStrictJSONValidation(t *testing.T) {
	for _, tc := range []struct{ name, raw, report string }{{"array", `[]`, "non_object"}, {"scalar", `42`, "non_object"}, {"null-warning", `{"session_id":"s1","exit_reason":"stop","final_text":"ok","warnings":[null]}`, "wrong_shape"}} {
		p := writeEnv(t, tc.name+".out", tc.raw)
		out, err := checkedHarness(t, "s1", p, true)
		assertCode(t, err, 1)
		var got checkedResult
		require.NoError(t, json.Unmarshal([]byte(out), &got))
		require.Equal(t, tc.report, got.Report)
	}
	p := filepath.Join(t.TempDir(), "invalid-utf8.out")
	raw := []byte(`{"session_id":"s1","exit_reason":"stop","final_text":"` + "\xff" + `"}`)
	require.NoError(t, os.WriteFile(p, raw, 0o600))
	out, err := checkedHarness(t, "s1", p, true)
	assertCode(t, err, 1)
	var got checkedResult
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	require.Equal(t, "malformed", got.Report)
}

// Revert-check: treating unresolved main-checkout identity or stat failures as distinct could certify the shared mirror; first assertion requires exit 1 and an explicit uncertainty message.
func TestCheckedResultMainMirrorResolutionFailsClosed(t *testing.T) {
	p := writeEnv(t, "attempt.out", checkedEnv("s1", "owned"))
	captureBefore, err := os.ReadFile(p)
	require.NoError(t, err)
	oldResolver := mainCheckoutRootForCheckedResult
	mainCheckoutRootForCheckedResult = func() (string, error) { return "", errors.New("identity unavailable") }
	t.Cleanup(func() { mainCheckoutRootForCheckedResult = oldResolver })
	cmd, out := newResultHarness(t)
	cmd.SetArgs([]string{"s1", "--check-capture", p, "--json"})
	err = cmd.Execute()
	assertCode(t, err, 1)
	require.Contains(t, out.String(), "cannot prove capture is distinct from the shared mirror")
	after, err := os.ReadFile(p)
	require.NoError(t, err)
	require.Equal(t, captureBefore, after)
}

// Revert-check: sourcing an earlier shared mirror instead of the current invocation capture fails the first report assertion.
func TestCheckedResultPublicStaleMirrorDoesNotReplaceCapture(t *testing.T) {
	dir := t.TempDir()
	mirrorDir := filepath.Join(dir, ".rush", "stdin")
	require.NoError(t, os.MkdirAll(mirrorDir, 0o700))
	mirror := filepath.Join(mirrorDir, "s1.out")
	stale := []byte(`{"session_id":"s1","exit_reason":"stop","final_text":"old mirror answer","error":"","warnings":[],"review":"old review","review_verdict":"pass"}`)
	require.NoError(t, os.WriteFile(mirror, stale, 0o600))
	capture := filepath.Join(dir, "attempt.out")
	current := []byte(`{"session_id":"s1","exit_reason":"error","final_text":"current failure answer","error":"current capture error","warnings":[],"review":"current review","review_verdict":"fail"}`)
	require.NoError(t, os.WriteFile(capture, current, 0o600))
	beforeMirror, err := os.ReadFile(mirror)
	require.NoError(t, err)
	beforeCapture, err := os.ReadFile(capture)
	require.NoError(t, err)
	oldResolver := mainCheckoutRootForCheckedResult
	mainCheckoutRootForCheckedResult = func() (string, error) { return dir, nil }
	t.Cleanup(func() { mainCheckoutRootForCheckedResult = oldResolver })
	cmd := NewResultCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SilenceUsage = true
	cmd.SetArgs([]string{"s1", "--check-capture", capture})
	require.NoError(t, cmd.Execute())
	require.Contains(t, out.String(), "report=present")
	require.Contains(t, out.String(), "current failure answer")
	require.Contains(t, out.String(), "current capture error")
	require.Contains(t, out.String(), "review verdict: fail")
	require.NotContains(t, out.String(), "old mirror answer")
	require.NotContains(t, out.String(), "review verdict: pass")
	afterMirror, err := os.ReadFile(mirror)
	require.NoError(t, err)
	afterCapture, err := os.ReadFile(capture)
	require.NoError(t, err)
	require.Equal(t, beforeMirror, afterMirror)
	require.Equal(t, beforeCapture, afterCapture)
}

// Revert-check: skipping the actual mirror identity comparison could inspect shared output as capture; first assertion requires alias and byte preservation.
func TestCheckedResultActualMirrorAliasFailsClosed(t *testing.T) {
	dir := t.TempDir()
	mirrorDir := filepath.Join(dir, ".rush", "stdin")
	require.NoError(t, os.MkdirAll(mirrorDir, 0o700))
	capture := filepath.Join(dir, "capture.out")
	mirror := filepath.Join(mirrorDir, "s1.out")
	raw := []byte(checkedEnv("s1", "shared"))
	require.NoError(t, os.WriteFile(capture, raw, 0o600))
	require.NoError(t, os.Link(capture, mirror))
	beforeCapture, err := os.ReadFile(capture)
	require.NoError(t, err)
	beforeMirror, err := os.ReadFile(mirror)
	require.NoError(t, err)
	oldResolver := mainCheckoutRootForCheckedResult
	mainCheckoutRootForCheckedResult = func() (string, error) { return dir, nil }
	t.Cleanup(func() { mainCheckoutRootForCheckedResult = oldResolver })
	cmd, out := newResultHarness(t)
	cmd.SetArgs([]string{"s1", "--check-capture", capture, "--json"})
	err = cmd.Execute()
	assertCode(t, err, 1)
	var got checkedResult
	require.NoError(t, json.Unmarshal(out.Bytes(), &got))
	require.Equal(t, "alias", got.Report)
	afterCapture, err := os.ReadFile(capture)
	require.NoError(t, err)
	afterMirror, err := os.ReadFile(mirror)
	require.NoError(t, err)
	require.Equal(t, beforeCapture, afterCapture)
	require.Equal(t, beforeMirror, afterMirror)
}
