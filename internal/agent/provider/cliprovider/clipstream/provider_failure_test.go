package clipstream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/provider/cliprovider/clipspec"
)

// External Codex sample, not reproduced locally: docs/research/2026-10-08-provider-limit-errors.md, agent-grounds/rhei #471, zhupanov/larch #3380.
const codexLimitLines = `{"type":"error","message":"You've hit your usage limit. Visit https://chatgpt.com/codex/settings/usage to purchase more credits or try again at Oct 9th, 2026 11:19 PM."}
{"type":"turn.failed","error":{"message":"You've hit your usage limit. Visit https://chatgpt.com/codex/settings/usage to purchase more credits or try again at Oct 9th, 2026 11:19 PM."}}`

func failureEvent(kind, text string) string {
	fields := map[string]any{"type": "result", "subtype": "success", "is_error": true, "result": text}
	if kind == "codex" {
		fields = map[string]any{"type": "turn.failed", "error": map[string]any{"message": text}}
	}
	b, _ := json.Marshal(fields)
	return string(b)
}

func runFailureScript(t *testing.T, name, lines, stderr string, code int, merged bool) (error, bool) {
	t.Helper()
	shell, err := resolveBinary("bash")
	if err != nil {
		t.Fatal(err)
	}
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }
	script := "printf '%s\\n' " + quote(lines) + "; printf '%s\\n' " + quote(stderr) + " >&2; exit " + fmt.Sprint(code)
	parser := clipspec.ClaudePartParser
	switch name {
	case "codex":
		parser = clipspec.CodexPartParser
	case "gemini":
		parser = clipspec.GeminiPartParser
	}
	dir := t.TempDir()
	scriptPath := filepath.Join(dir, "fake-cli.sh")
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	m := &cliModel{workingDir: dir, spec: CLISpec{ModelID: "cli-" + name, Binary: shell, AlwaysStdin: true, NoPTY: merged, NewPartParser: parser, BuildArgs: func(bool) []string { return []string{filepath.ToSlash(scriptPath)} }}}
	stream, err := m.Stream(context.Background(), fantasy.Call{Prompt: fantasy.Prompt{fantasy.NewUserMessage("test")}})
	if err != nil {
		t.Fatal(err)
	}
	var got error
	var finish bool
	for p := range stream {
		if p.Type == fantasy.StreamPartTypeError {
			got = p.Error
		}
		if p.Type == fantasy.StreamPartTypeFinish {
			finish = true
		}
	}
	return got, finish
}

// Revert-check: provider_failure.go:cliFailureText must extract both Codex channels.
func TestCLIFailureCodex(t *testing.T) {
	for _, merged := range []bool{false, true} {
		for _, lines := range []string{codexLimitLines, strings.Split(codexLimitLines, "\n")[0], strings.Split(codexLimitLines, "\n")[1]} {
			got, finish := runFailureScript(t, "codex", lines, "Reading additional input from stdin...", 1, merged)
			var pe *fantasy.ProviderError
			var exit *exec.ExitError
			if finish || !errors.As(got, &pe) || !errors.As(got, &exit) {
				t.Fatalf("finish=%v error=%v", finish, got)
			}
			if pe.StatusCode != 429 || pe.Title != "Quota limit" || !strings.Contains(pe.Message, "try again at Oct 9th, 2026 11:19 PM") || !strings.Contains(got.Error(), "failed:") {
				t.Fatalf("bad mapping: %+v %v", pe, got)
			}
			if !errors.Is(got, exit) || pe.Cause == nil {
				t.Fatal("lost cause")
			}
		}
	}
}

// Revert-check: provider_stream.go:Stream waitErr != nil || failure.seen rejects exit 0.
func TestCLIFailureExitZero(t *testing.T) {
	// Claude wording, not reproduced locally: docs/research/2026-10-08-provider-limit-errors.md, anthropics/claude-code #2087; is_error: codingworkflow/claude-code-api PR #48.
	for _, name := range []string{"claude", "qwen"} {
		// Qwen is a compatibility fixture, not an observed Qwen failure capture.
		for _, code := range []int{0, 1} {
			for _, text := range []string{"Claude AI usage limit reached|1749924000", "You've hit your limit · resets 4pm (Asia/Kuala_Lumpur)", "ordinary provider failure"} {
				preceding := `{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"preceding text"}}}` + "\n"
				got, finish := runFailureScript(t, name, preceding+failureEvent(name, text), "", code, false)
				if got == nil || finish || !strings.Contains(got.Error(), text) {
					t.Fatalf("%s/%d: finish=%v error=%v", name, code, finish, got)
				}
				var pe *fantasy.ProviderError
				if errors.As(got, &pe) != (text != "ordinary provider failure") {
					t.Fatalf("unexpected quota: %v", got)
				}
				var exit *exec.ExitError
				if errors.As(got, &exit) != (code == 1) {
					t.Fatalf("lost/invented exit cause: %v", got)
				}
			}
		}
	}
}

// Revert-check: provider_stream.go assigns errNoFinalEvent on exit 0.
func TestCLIFailureNoFinalEvent(t *testing.T) {
	const text = `{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"partial"}}}`
	for _, name := range []string{"codex", "claude", "qwen", "gemini"} {
		for _, lines := range []string{"", text} {
			got, finish := runFailureScript(t, name, lines, "", 0, false)
			if finish || !errors.Is(got, errNoFinalEvent) {
				t.Fatalf("%s %q: finish=%v error=%v", name, lines, finish, got)
			}
		}
	}
}

// Revert: drop `cut &&` and what follows it from the claude and gemini conditions.
func TestCLIFailureTruncatedResults(t *testing.T) {
	for _, name := range []string{"claude", "qwen", "gemini"} {
		for line, want := range map[string]string{
			`{"type":"result","result":"cut`:             "failure: cut",
			`{"type":"result","error":"boom`:             "failure: boom",
			`{"type":"result","error":{"message":"bo\u0`: "failure: bo",
			`{"type":"result","usage":{"secret":"x`:      "failure: the final event of the CLI is cut",
		} {
			got, finish := runFailureScript(t, name, line, "", 0, false)
			collapsed := ""
			if got != nil {
				collapsed = strings.Join(strings.Fields(got.Error()), " ")
			}
			if got == nil || finish || !strings.Contains(collapsed, want) {
				t.Errorf("%s %s: finish=%v error=%q", name, line, finish, collapsed)
			}
		}
	}
}

// Revert: make a cut event a failure whatever its complete part says.
func TestCLITruncatedSuccessStaysSuccess(t *testing.T) {
	for name, line := range map[string]string{
		"claude": `{"type":"result","subtype":"success","is_error":false,"result":"a long answer cut by the termi`,
		"qwen":   `{"type":"result","subtype":"success","is_error":false,"result":"a long answer cut by the termi`,
		"gemini": `{"type":"error","severity":"error","message":"retried"}` + "\n" + `{"type":"result","status":"success","stats":{"total`,
		"codex":  `{"type":"turn.completed","usage":{"input_tok`,
	} {
		if got, finish := runFailureScript(t, name, line, "", 0, false); got != nil || !finish {
			t.Errorf("%s: finish=%v error=%v", name, finish, got)
		}
	}
}

// Revert-check: provider_quota.go:cliLimitText's Transient branch vetoes promotion.
func TestCLIFailureTransientVeto(t *testing.T) {
	for _, text := range []string{"quota exceeded per minute", "usage limit overloaded", "quota exceeded requests"} {
		for _, name := range []string{"codex", "claude", "qwen"} {
			got, finish := runFailureScript(t, name, failureEvent(name, text), "", 0, false)
			var pe *fantasy.ProviderError
			if got == nil || finish || errors.As(got, &pe) {
				t.Fatalf("%s: finish=%v error=%v", text, finish, got)
			}
		}
	}
}

// Revert-check: provider_failure.go:cliFailureText rejects non-failure event types.
func TestCLIFailureContentExcluded(t *testing.T) {
	lines := `{"type":"assistant","message":{"content":[{"type":"text","text":"quota exceeded"}]}}
{"type":"message","role":"user","content":"usage limit"}
{"type":"tool_result","content":"quota exceeded"}
{"type":"system","message":"quota exceeded"}
{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"quota exceeded"}}}
{"type":"result","is_error":false,"result":"quota exceeded"}
{"type":"item.completed","item":{"type":"agent_message","text":"usage limit"}}
{"type":"turn.completed"}`
	for _, name := range []string{"codex", "claude", "qwen", "gemini"} {
		for _, code := range []int{0, 1} {
			got, finish := runFailureScript(t, name, lines, "ordinary failure", code, false)
			var pe *fantasy.ProviderError
			if errors.As(got, &pe) || (got != nil) != (code == 1) || finish != (code == 0) {
				t.Fatalf("%s/%d: finish=%v error=%v", name, code, finish, got)
			}
			if code == 1 && (!strings.Contains(got.Error(), "stderr: ordinary failure") || strings.Contains(got.Error(), "failure:")) {
				t.Fatalf("unrelated exit changed: %v", got)
			}
		}
	}
}

// Revert-check: provider_quota.go:cliLimitText retains the local keyword superset.
func TestCLIFailureVocabulary(t *testing.T) {
	for _, text := range []string{
		// Exact Plus message in a synthetic envelope, not reproduced locally: docs/research/2026-10-08-provider-limit-errors.md, openai/codex #29948, #16909; user-supplied variant.
		"You've hit your usage limit. Upgrade to Plus to continue using Codex (https://chatgpt.com/explore/plus) or try again at Jul 19th, 2026 10:27 AM.",
		// Synthetic composition from the admin evidence fragment, not reproduced locally: docs/research/2026-10-08-provider-limit-errors.md, openai/codex #29948, #16909; not a verbatim full message.
		"You've hit your usage limit. send a request to your admin or try again at Oct 9th, 2026 11:19 PM.",
	} {
		got, finish := runFailureScript(t, "codex", failureEvent("codex", text), "", 1, false)
		var pe *fantasy.ProviderError
		if finish || !errors.As(got, &pe) || pe.StatusCode != 429 || pe.Message != text {
			t.Fatalf("variant lost: %v", got)
		}
	}
	for _, text := range []string{"usage limit", "limit reached", "hit your limit", "hit your usage limit", "limit will reset", "reset at tomorrow", "resets 4pm", "try again at tomorrow", "quota", "usage_limit_reached"} {
		got, finish := runFailureScript(t, "codex", failureEvent("codex", text), "", 1, false)
		var pe *fantasy.ProviderError
		if finish || !errors.As(got, &pe) {
			t.Fatalf("%s: %v", text, got)
		}
	}
}

// Revert-check: provider_failure.go:boundedFailureText preserves reset contexts.
func TestCLIFailureBounds(t *testing.T) {
	text := "usage limit reached|1791586800"
	got, finish := runFailureScript(t, "claude", failureEvent("claude", text), strings.Repeat("noise", maxExitDiagnostics), 1, true)
	var pe *fantasy.ProviderError
	if finish || !errors.As(got, &pe) || !strings.Contains(pe.Message, text) {
		t.Fatalf("lost evidence: %v", got)
	}
	var evidence cliFailureEvidence
	evidence.add("claude", []byte(failureEvent("claude", strings.Repeat("x", maxExitDiagnostics*2)+" quota resets 4pm")))
	if len(evidence.text) > maxExitDiagnostics || !evidence.hard || !strings.Contains(evidence.text, "resets 4pm") {
		t.Fatal("unbounded/lost evidence")
	}
	evidence = cliFailureEvidence{}
	evidence.add("claude", []byte(failureEvent("claude", strings.Repeat("x", maxExitDiagnostics)+" usage limit reached|1791586800 "+strings.Repeat("y", maxExitDiagnostics))))
	if len(evidence.text) > maxExitDiagnostics || !strings.Contains(evidence.text, "usage limit reached|1791586800") {
		t.Fatal("middle reset lost")
	}
	evidence.add("claude", []byte(failureEvent("claude", "quota exceeded per minute")))
	evidence.add("claude", []byte(failureEvent("claude", "usage limit reached")))
	got = mapCLIExitError(errors.New("failure"), "", exitDiagnostics{}, evidence)
	if errors.As(got, &pe) {
		t.Fatal("later hard event erased transient veto")
	}
	var merged exitDiagnostics
	merged.add([]byte(strings.Repeat("x", maxExitDiagnostics)))
	merged.add([]byte("Usage limit reached. Your limit will reset at 2026-06-17T14:49:28+08:00"))
	got = mapCLIExitError(errors.New("failure"), "", merged, cliFailureEvidence{})
	if !errors.As(got, &pe) || !strings.Contains(pe.Message, "2026-06-17T14:49:28+08:00") {
		t.Fatalf("late reset evidence lost: %v", got)
	}

	// Noise must not make JSON content into quota evidence.
	var noisy exitDiagnostics
	noisy.add([]byte(strings.Repeat("x", maxExitDiagnostics)))
	noisy.add([]byte(`{"type":"message","role":"assistant","content":"quota exceeded"}`))
	got = mapCLIExitError(errors.New("failure"), "", noisy, cliFailureEvidence{})
	if errors.As(got, &pe) {
		t.Fatal("JSON after diagnostic noise became quota evidence")
	}

	lateTransient := failureEvent("claude", "quota exceeded per minute")
	got, finish = runFailureScript(t, "claude", failureEvent("claude", "quota exceeded")+"\n"+lateTransient, "", 1, true)
	var transientPE *fantasy.ProviderError
	if finish || got == nil || errors.As(got, &transientPE) {
		t.Fatalf("late transient did not veto quota mapping: finish=%v err=%v", finish, got)
	}
}

// Revert: return "", false from cliFailureText for every cut event.
func TestCLIFailureCodexTurnFailedAnyShape(t *testing.T) {
	for line, want := range map[string]string{
		`{"type":"turn.failed","error":{"message":"cut`:                       "failure: cut",
		`{"error":{"message":"boom"},"type":"turn.failed","result":{}}`:       "failure: boom",
		`{"type":"turn.failed","message":["odd"],"error":{"message":"boom"}}`: "failure: boom",
	} {
		partial := `{"type":"item.completed","item":{"type":"agent_message","text":"partial answer"}}` + "\n"
		got, finish := runFailureScript(t, "codex", partial+line, "", 0, false)
		if got == nil || finish || !strings.Contains(strings.Join(strings.Fields(got.Error()), " "), want) {
			t.Errorf("%s: finish=%v error=%v", line, finish, got)
		}
	}
}

// Revert: return "", false from cliFailureText for every cut event.
func TestCLIFailureOverlongMessage(t *testing.T) {
	line := `{"type":"turn.failed","error":{"message":"quota reached ` + strings.Repeat("x", 33<<20) + `"}}`
	got, finish := runFailureScript(t, "codex", line, "", 0, false)
	collapsed := ""
	if got != nil {
		collapsed = strings.Join(strings.Fields(got.Error()), " ")
	}
	if got == nil || finish || !strings.Contains(collapsed, "quota reached") {
		t.Fatalf("overlong failure context lost: finish=%v error=%q", finish, collapsed)
	}
}

// Revert: accept every status other than "error".
func TestCLIFailureUnknownResultOutcome(t *testing.T) {
	for _, tc := range []struct {
		name, line, want string
	}{
		{"gemini", `{"type":"result","status":"partial"}`, "result status partial"},
		{"claude", `{"type":"result","status":"partial"}`, "result status partial"},
		{"qwen", `{"type":"result","status":"partial"}`, "result status partial"},
	} {
		got, finish := runFailureScript(t, tc.name, tc.line, "", 0, false)
		collapsed := ""
		if got != nil {
			collapsed = strings.Join(strings.Fields(got.Error()), " ")
		}
		if got == nil || finish || !strings.Contains(collapsed, tc.want) {
			t.Errorf("%s %s: finish=%v error=%q", tc.name, tc.line, finish, collapsed)
		}
	}
}

// Revert: provider_failure.go: restore lower := strings.ToLower(text) instead of lowerASCII(text).
func TestCLIFailureUnicodeBoundsDoesNotPanic(t *testing.T) {
	text := strings.Repeat("Ⱥ", 4096) + " quota"
	got, finish := runFailureScript(t, "claude", failureEvent("claude", text), "", 0, false)
	collapsed := ""
	if got != nil {
		collapsed = strings.Join(strings.Fields(got.Error()), " ")
	}
	if got == nil || finish || !strings.Contains(collapsed, "quota") {
		t.Fatalf("finish=%v error=%q", finish, collapsed)
	}
}

// Revert-check: provider_failure.go:cliFailureText extracts error string/object.message only.
func TestCLIFailureFields(t *testing.T) {
	for _, name := range []string{"claude", "qwen"} {
		for _, raw := range []string{`{"type":"result","is_error":true,"error":"quota exceeded"}`, `{"type":"result","is_error":true,"error":{"message":"quota exceeded","content":"ignored"}}`, `{"type":"result","is_error":true,"message":"quota exceeded"}`} {
			text, ok := cliFailureText(name, []byte(raw))
			if !ok || text != "quota exceeded" {
				t.Fatalf("%s: %q %v", raw, text, ok)
			}
		}
	}
	for _, raw := range []string{`{"type":"result","is_error":true,"error":["quota"]}`, `{"type":"result","is_error":true,"error":{"content":"quota"}}`} {
		text, ok := cliFailureText("qwen", []byte(raw))
		if !ok || text != "" {
			t.Fatalf("unsafe extraction: %q", text)
		}
	}
	if cliFailureName(CLISpec{Binary: "qwen.cmd"}) != "qwen" || cliFailureName(CLISpec{Binary: "codex.exe"}) != "codex" {
		t.Fatal("name selection")
	}
}

// Revert-check: provider_failure.go:add sets unresolved, not seen, for a codex
// "error"; setting seen fails the recovered case.
func TestCLIFailureCodexReconnect(t *testing.T) {
	const reconnect = `{"type":"error","message":"Reconnecting... 1/5 (stream disconnected)"}` + "\n"
	const answer = `{"type":"item.completed","item":{"type":"agent_message","text":"done"}}` + "\n"
	const completed = `{"type":"turn.completed","usage":{"input_tokens":1,"output_tokens":1}}`
	got, finish := runFailureScript(t, "codex", reconnect+answer+completed, "", 0, false)
	if got != nil || !finish {
		t.Fatalf("recovered turn failed: finish=%v error=%v", finish, got)
	}
	for name, lines := range map[string]string{
		"no completion": reconnect + answer,
		"turn failed":   reconnect + failureEvent("codex", "stream disconnected"),
		"late error":    answer + completed + "\n" + reconnect,
	} {
		got, finish = runFailureScript(t, "codex", lines, "", 0, false)
		if got == nil || finish {
			t.Fatalf("%s: finish=%v error=%v", name, finish, got)
		}
	}
}

// Revert-check: provider_failure.go: drop the "gemini" case of cliFailureText.
func TestCLIFailureGemini(t *testing.T) {
	const answer = `{"type":"message","role":"assistant","content":"ok","delta":true}` + "\n"
	const success = `{"type":"result","status":"success"}`
	got, finish := runFailureScript(t, "gemini", answer+`{"type":"result","status":"error","error":{"type":"ApiError","message":"backend exploded"}}`, "", 0, false)
	if finish || got == nil || !strings.Contains(got.Error(), "backend exploded") {
		t.Fatalf("result error: finish=%v error=%v", finish, got)
	}
	for _, severity := range []string{"warning", "error"} {
		recovered := `{"type":"error","severity":"` + severity + `","message":"hiccup"}` + "\n"
		got, finish = runFailureScript(t, "gemini", recovered+answer+success, "", 0, false)
		if got != nil || !finish {
			t.Fatalf("%s then success: finish=%v error=%v", severity, finish, got)
		}
	}
	got, finish = runFailureScript(t, "gemini", answer+`{"type":"error","severity":"error","message":"gave up"}`, "", 0, false)
	if finish || got == nil || !strings.Contains(got.Error(), "gave up") {
		t.Fatalf("error without a result: finish=%v error=%v", finish, got)
	}
}

// shellModel runs script as a claude CLI without the Rush bridge.
func shellModel(t *testing.T, script string, merged bool) *cliModel {
	t.Helper()
	shell, err := resolveBinary("bash")
	if err != nil {
		t.Fatal(err)
	}
	return &cliModel{workingDir: t.TempDir(), spec: CLISpec{
		ModelID: "cli-claude", Binary: shell, AlwaysStdin: true, NoPTY: merged,
		NewPartParser: clipspec.ClaudePartParser,
		BuildArgs:     func(bool) []string { return []string{"-c", script} },
	}}
}

const okEvents = `{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"ok"}}}` + "\n" +
	`{"type":"result"}` + "\n"

// Revert-check: provider_stream_session.go: read the output with a bufio.Scanner
// capped at 4 MiB again.
func TestStreamLineOverFourMiB(t *testing.T) {
	payload := filepath.Join(t.TempDir(), "output.jsonl")
	image := `{"type":"user","message":{"content":"` + strings.Repeat("A", 5*1024*1024) + `"}}` + "\n"
	if err := os.WriteFile(payload, []byte(image+okEvents), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, merged := range []bool{false, true} {
		response, err := shellModel(t, "cat '"+filepath.ToSlash(payload)+"'", merged).Generate(context.Background(), fantasy.Call{})
		if err != nil || response.Content.Text() != "ok" {
			t.Fatalf("merged=%v: response=%+v error=%v", merged, response, err)
		}
	}
}

// Revert-check: merge_lines.go scanLines: drop the cut of a line over limit.
func TestScanLinesCutsAnOversizedLine(t *testing.T) {
	var got []string
	input := "head" + strings.Repeat("x", 200*1024) + "\nnext\r\n\nlast"
	if err := scanLines(strings.NewReader(input), 8, func(line []byte) { got = append(got, string(line)) }); err != nil {
		t.Fatal(err)
	}
	if want := []string{"headxxxx", "next", "", "last"}; !slices.Equal(got, want) {
		t.Fatalf("lines = %.80q, want %q", got, want)
	}
}

// Revert-check: provider_stream.go: yield Finish without checking the TextEnd
// yield (the range loop then panics).
func TestStreamStopsAtTextEnd(t *testing.T) {
	payload := filepath.Join(t.TempDir(), "output.jsonl")
	if err := os.WriteFile(payload, []byte(okEvents), 0o600); err != nil {
		t.Fatal(err)
	}
	stream, err := shellModel(t, "cat '"+filepath.ToSlash(payload)+"'", false).Stream(context.Background(), fantasy.Call{})
	if err != nil {
		t.Fatal(err)
	}
	var ended bool
	for part := range stream {
		if part.Type == fantasy.StreamPartTypeTextEnd {
			ended = true
			break
		}
	}
	if !ended {
		t.Fatal("no TextEnd part")
	}
}

// Revert-check: provider_stream.go: drop the banUnbridgedWebFetch call.
func TestStreamBansWebFetchWithoutBridge(t *testing.T) {
	argsFile := filepath.Join(t.TempDir(), "args.txt")
	script := `printf '%s\n' "$0" "$@" > '` + filepath.ToSlash(argsFile) + `'; printf '%s\n' '{"type":"result"}'`
	if _, err := shellModel(t, script, false).Generate(context.Background(), fantasy.Call{}); err != nil {
		t.Fatal(err)
	}
	args, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(args) != "--disallowedTools\nWebFetch\n" {
		t.Fatalf("claude arguments = %q", args)
	}
}

// guardedRun streams output through claude's spec under guard.
func guardedRun(t *testing.T, guard clipspec.RunGuard, output string, waitErr error) (args []string, finish fantasy.StreamPart) {
	t.Helper()
	model := &cliModel{
		spec: clipspec.ClaudeSpec("cli-claude-sonnet", "Claude", "sonnet", 1), workingDir: t.TempDir(),
		streamProcess: func(_ bool, a []string) procHandle {
			args = a
			return procHandle{
				stdout: strings.NewReader(output), kill: func() {},
				wait: func() (string, error) { return "", waitErr },
			}
		},
	}
	stream, err := model.Stream(clipspec.WithRunGuard(context.Background(), guard), fantasy.Call{})
	if err != nil {
		t.Fatal(err)
	}
	for part := range stream {
		switch part.Type {
		case fantasy.StreamPartTypeError:
			t.Fatalf("stream error: %v", part.Error)
		case fantasy.StreamPartTypeFinish:
			finish = part
		}
	}
	return args, finish
}

// Revert-check: provider_stream.go: drop the guard.Line block (the killed
// process then fails the stream).
func TestStreamStopsOverMaxTokens(t *testing.T) {
	output := `{"type":"stream_event","event":{"type":"message_start","message":{"usage":{"input_tokens":70,"cache_read_input_tokens":20}}}}` + "\n" +
		`{"type":"stream_event","event":{"type":"message_delta","usage":{"output_tokens":30}}}` + "\n"
	_, finish := guardedRun(t, clipspec.RunGuard{MaxTokens: 100}, output, errors.New("killed"))
	if finish.Usage.TotalTokens != 120 {
		t.Fatalf("finish usage = %+v, want 120 tokens", finish.Usage)
	}
}

// Revert-check: provider_stream.go: drop guard.Args.
func TestStreamPassesBudgetToClaude(t *testing.T) {
	args, _ := guardedRun(t, clipspec.RunGuard{BudgetUSD: 1.5}, `{"type":"result"}`+"\n", nil)
	if i := slices.Index(args, "--max-budget-usd"); i < 0 || args[i+1] != "1.5000" {
		t.Fatalf("claude arguments = %q", args)
	}
}

// Revert-check: provider_failure.go: drop the error_max_budget_usd branch.
func TestStreamBudgetStopFailsTheTurn(t *testing.T) {
	script := `printf '%s\n' '{"type":"result","subtype":"error_max_budget_usd","is_error":false}'`
	_, err := shellModel(t, script, false).Generate(context.Background(), fantasy.Call{})
	if err == nil || !strings.Contains(err.Error(), "error_max_budget_usd") {
		t.Fatalf("error = %v, want the spent cap", err)
	}
}
