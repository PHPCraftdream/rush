package queuecmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// runBatchRunCobra executes the real `rush batch run` Cobra command against
// the fixture's data directory. The leaves are run_command echoes, so the
// batch settles completed with no model provider round-trip.
func runBatchRunCobra(t *testing.T, dataDir string, args []string, stdin string) error {
	t.Helper()
	cmd := NewBatchCmd()
	runCmd, _, findErr := cmd.Find([]string{"run"})
	require.NoError(t, findErr)
	ensureRootFlagStandIns(runCmd, dataDir)
	full := append([]string{"run"}, args...)
	cmd.SetArgs(full)
	if stdin != "" {
		cmd.SetIn(strings.NewReader(stdin))
	}
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	return cmd.Execute()
}

// batchRunOKLeafInput is a cross-platform run_command echo input.
func batchRunOKLeafInput() map[string]any {
	if runtime.GOOS == "windows" {
		return map[string]any{"program": "cmd", "args": []string{"/c", "echo", "ok"}}
	}
	return map[string]any{"program": "sh", "args": []string{"-c", "printf ok"}}
}

// TestBatchRunCommandExecutesLogicSpecThroughCobra drives the real
// `rush batch run` command (I1): a P1 needs/if spec is parsed, admitted and
// executed through actual Cobra execution for every encoding and input
// form (JSON file, Ktav file, JSON stdin, Ktav stdin).
func TestBatchRunCommandExecutesLogicSpecThroughCobra(t *testing.T) {
	// No fixture App: `batch run` opens its own, and a process holds one MCP
	// owner. The project config is written to disk (a stub openai-compat
	// provider and selected models) so the command builds a coordinator on
	// any machine instead of relying on a developer's provider cache.
	tmp := isolateConfigEnvForTests(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	project := filepath.Join(tmp, "project")
	require.NoError(t, os.MkdirAll(project, 0o755))
	cfg := fmt.Sprintf(`{"options":{"disable_default_providers":true},"providers":{"local":{"id":"local","name":"Local","type":"openai-compat","base_url":%q,"api_key":"test-only","discover_models":false,"models":[{"id":"probe","name":"Probe","context_window":200000,"default_max_tokens":1000}]}},"models":{"smart":{"provider":"local","model":"probe"},"fast":{"provider":"local","model":"probe"}}}`, srv.URL)
	require.NoError(t, os.WriteFile(filepath.Join(project, "rush.json"), []byte(cfg), 0o600))
	t.Chdir(project)
	dataDir := filepath.Join(tmp, "run-data")
	require.NoError(t, os.MkdirAll(dataDir, 0o755))
	okInput := batchRunOKLeafInput()
	buildSpec := func() map[string]any {
		return map[string]any{
			"mode": "parallel",
			"items": []map[string]any{
				{"id": "guide", "tool": "run_command", "input": okInput},
				{"id": "readme", "tool": "run_command", "input": okInput},
				{"id": "join", "needs": []string{"guide", "readme"}, "tool": "run_command", "input": okInput},
			},
		}
	}
	raw, err := json.Marshal(buildSpec())
	require.NoError(t, err)
	jsonSpec := string(raw)
	// Ktav spelling of the same definition: `if::` is the raw-string form.
	program := okInput["program"].(string)
	argsToken := ktavArgs(okInput)
	leaf := "{ id: %s, tool: run_command, input: { program: " + program + ", args: [" + argsToken + "] } }"
	ktavSpec := "mode: parallel\nitems: [\n" +
		"    " + fmt.Sprintf(leaf, "guide") + "\n" +
		"    " + fmt.Sprintf(leaf, "readme") + "\n" +
		"    { id: join, needs: [guide, readme], if:: success(), tool: run_command, input: { program: " + program + ", args: [" + argsToken + "] } }\n" +
		"]\n"
	writeSpec := func(t *testing.T, name, body string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), name)
		require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
		return path
	}
	for _, tc := range []struct {
		name  string
		args  []string
		stdin string
	}{
		{"json file", []string{"--spec", writeSpec(t, "spec.json", jsonSpec)}, ""},
		{"json stdin", []string{"--spec", "-"}, jsonSpec},
		{"ktav file", []string{"--spec", writeSpec(t, "spec.ktav", ktavSpec)}, ""},
		{"ktav stdin", []string{"--spec", "-"}, ktavSpec},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, runBatchRunCobra(t, dataDir, tc.args, tc.stdin))
		})
	}
}

// ktavArgs renders the args array of a run_command input in Ktav form. Ktav
// has no quoting: an inline array item is its raw trimmed text, so a quote
// character would become part of the argument.
func ktavArgs(input map[string]any) string {
	args, _ := input["args"].([]string)
	return strings.Join(args, ", ")
}
