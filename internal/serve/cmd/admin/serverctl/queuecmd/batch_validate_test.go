package queuecmd

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/PHPCraftdream/rush/internal/agent"
	"github.com/PHPCraftdream/rush/internal/session/jobbatch"
	"github.com/PHPCraftdream/rush/internal/session/jobbatch/logic"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

// batch_validate_test.go covers `rush batch validate` (I1 offline entry):
// real file/stdin JSON and Ktav runs, V1-V5 style typed diagnostics, and
// the pure-offline guarantees (no App, no database, no provider).

func runBatchValidate(t *testing.T, specFlag string, body string, jsonFlag bool) (string, error) {
	t.Helper()
	NewBatchCmd() // registers the shared flags exactly once
	cmd := &cobra.Command{}
	cmd.Flags().StringP("spec", "f", "-", "")
	cmd.Flags().Bool("json", false, "")
	if jsonFlag {
		require.NoError(t, cmd.Flags().Set("json", "true"))
	}
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	name := specFlag
	if name != "-" {
		name = filepath.Join(t.TempDir(), filepath.Base(specFlag))
		require.NoError(t, os.WriteFile(name, []byte(body), 0o600))
	}
	require.NoError(t, cmd.Flags().Set("spec", name))
	if name == "-" {
		cmd.SetIn(strings.NewReader(body))
	}
	err := batchValidate(cmd, nil)
	return out.String(), err
}

const validateJoinSpec = `{"mode":"parallel","items":[
 {"id":"guide","tool":"run_command","input":{"program":"git","args":["status"]}},
 {"id":"readme","tool":"view","input":{"file_path":"README.md"}},
 {"id":"join_checks","needs":["guide","readme"],"tool":"run_command","input":{"program":"git","args":["log","-1"]}}
]}`

func TestBatchValidateAcceptsFileStdinJSONAndKtav(t *testing.T) {
	// Real file (JSON).
	out, err := runBatchValidate(t, "spec.json", validateJoinSpec, false)
	require.NoError(t, err)
	require.Contains(t, out, "valid")
	require.Contains(t, out, "structure valid; runtime admission not checked")

	// Stdin JSON.
	out, err = runBatchValidate(t, "-", validateJoinSpec, false)
	require.NoError(t, err)
	require.Contains(t, out, "valid")

	// Stdin Ktav with a raw-string if expression (`if::`) and needs.
	ktav := "mode: parallel\nitems: [\n { id: guide, tool: view, input: { file_path: README.md } }\n { id: follow, needs: [guide], if:: failure(), tool: view, input: { file_path: docs.md } }\n]\n"
	out, err = runBatchValidate(t, "-", ktav, false)
	require.NoError(t, err)
	require.Contains(t, out, "valid")

	// JSON output is a machine-readable valid report.
	out, err = runBatchValidate(t, "-", validateJoinSpec, true)
	require.NoError(t, err)
	require.Contains(t, out, `"valid":true`)
}

func TestBatchValidateRejectsInvalidGraphWithTypedDiagnostic(t *testing.T) {
	cases := []struct {
		name    string
		spec    string
		code    string
		path    string
		feature string
	}{
		{"unknown_need", `{"mode":"parallel","items":[{"id":"a","needs":["ghost"],"tool":"view","input":{}}]}`, "unknown_need", "items[0].needs", ""},
		{"duplicate_name", `{"mode":"parallel","items":[{"id":"a","tool":"view","input":{}},{"id":"a","tool":"view","input":{}}]}`, "duplicate_name", "items[1].id", ""},
		{"self_need", `{"mode":"parallel","items":[{"id":"a","needs":["a"],"tool":"view","input":{}}]}`, "self_need", "items[0].needs", ""},
		{"cycle", `{"mode":"parallel","items":[{"id":"a","needs":["b"],"tool":"view","input":{}},{"id":"b","needs":["a"],"tool":"view","input":{}}]}`, "dependency_cycle", "items", "WITNESS"},
		{"bad_predicate", `{"mode":"parallel","items":[{"id":"a","if":"needs.a.result == 'completed'","tool":"view","input":{}}]}`, "unknown_need", "items.a.if", "needs.a"},
		{"wrong_case_status", `{"mode":"parallel","items":[{"id":"a","needs":["b"],"if":"needs.b.result == 'Completed'","tool":"view","input":{}},{"id":"b","tool":"view","input":{}}]}`, "type_status_literal", "items.a.if", ""},
		{"sequential_logic", `{"mode":"sequential","items":[{"id":"a","needs":["x"],"tool":"view","input":{}},{"id":"x","tool":"view","input":{}}]}`, "not_yet_available", "R.1.if", "sequential"},
		{"empty_tree", `{"mode":"parallel","items":[]}`, "empty_tree", "items", ""},
		{"later_field", `{"mode":"parallel","items":[{"id":"a","continue_on_error":true,"tool":"view","input":{}}]}`, "not_yet_available", "items[0].continue_on_error", "continue_on_error"},
		{"empty_needs", `{"mode":"parallel","items":[{"id":"a","needs":[],"tool":"view","input":{}}]}`, "empty_needs", "items[0].needs", "logic"},
		{"empty_id", `{"mode":"parallel","items":[{"id":"","tool":"view","input":{}}]}`, "empty_id", "items[0].id", "logic"},
		{"empty_if", `{"mode":"parallel","items":[{"id":"a","if":"","tool":"view","input":{}}]}`, "empty_if", "items[0].if", "logic"},
		{"duplicate_id_key", `{"mode":"parallel","items":[{"id":"a","id":"b","tool":"view","input":{}}]}`, "duplicate_field", "items[0].id", "logic"},
		{"wrong_case_id", `{"mode":"parallel","items":[{"ID":"a","tool":"view","input":{}}]}`, "wrong_case_field", "items[0].ID", "logic"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := runBatchValidate(t, "spec.json", tc.spec, false)
			require.Error(t, err)
			var d *logic.Diagnostic
			require.True(t, errors.As(err, &d), "expected typed diagnostic, got %v (out %q)", err, out)
			require.Equal(t, tc.code, d.Code)
			require.Equal(t, tc.path, d.Path)
			if tc.feature == "WITNESS" {
				require.NotEmpty(t, d.Feature, "cycle witness must be deterministic and nonempty")
			} else {
				require.Equal(t, tc.feature, d.Feature)
			}
			require.Contains(t, out, "code="+d.Code)
		})
	}
}

func TestBatchValidateJSONDiagnosticShape(t *testing.T) {
	out, err := runBatchValidate(t, "-", `{"mode":"parallel","items":[{"id":"a","needs":["ghost"],"tool":"view","input":{}}]}`, true)
	require.Error(t, err)
	require.NotNil(t, err, "invalid JSON output must still exit nonzero")
	require.Contains(t, out, `"valid":false`)
	require.Contains(t, out, `"code":"unknown_need"`)
	require.Contains(t, out, `"path":"items[0].needs"`)
	require.NotContains(t, out, "ghost\":", "must not echo data literals")
	// The nonzero exit error still carries the typed diagnostic: JSON
	// rendering must not strip *logic.Diagnostic from the returned error.
	var jd *logic.Diagnostic
	require.True(t, errors.As(err, &jd), "expected typed diagnostic, got %v", err)
	require.Equal(t, "unknown_need", jd.Code)
}

func TestBatchValidateMatchesEngineDiagnosticsForBadGraph(t *testing.T) {
	// Offline and online share the pure binder (engine bindSiblings calls
	// logic.Bind at admission): the same duplicate-name spec must produce
	// the same typed code offline and be rejected online. The online half
	// runs through a real App submission in
	// app.TestAppBatchCLILogicDuplicateNameRejectedOnline (App suite).
	spec := `{"mode":"parallel","items":[{"id":"dup","tool":"view","input":{}},{"id":"dup","tool":"view","input":{}}]}`
	out, err := runBatchValidate(t, "spec.json", spec, false)
	require.Error(t, err)
	var d *logic.Diagnostic
	require.True(t, errors.As(err, &d))
	require.Equal(t, "duplicate_name", d.Code)
	require.NotContains(t, out, "valid\n")
}

func TestBatchValidateRejectsInvalidBatchModeAndNotify(t *testing.T) {
	// The offline check runs the engine's Submit admission, so ordinary
	// batch field validation (mode/notify/on_fail), not just the logic
	// binder, is enforced offline too.
	for _, tc := range []struct{ name, spec, contains string }{
		{"mode", `{"mode":"bogus","items":[{"tool":"view","input":{}}]}`, "invalid spec"},
		{"notify", `{"mode":"parallel","notify":"sometimes","items":[{"tool":"view","input":{}}]}`, "invalid spec"},
		{"parallel on_fail", `{"mode":"parallel","on_fail":"stop","items":[{"tool":"view","input":{}}]}`, "on_fail is only valid for sequential batches"},
		{"sequential max_parallel", `{"mode":"sequential","max_parallel":2,"items":[{"tool":"view","input":{}}]}`, "invalid spec"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := runBatchValidate(t, "spec.json", tc.spec, false)
			require.ErrorContains(t, err, tc.contains)
		})
	}
}

// TestBatchValidateMatchesEngineSubmitAdmission is the offline-versus-engine
// diagnostic parity table: the same spec through the offline command path
// and through a direct in-memory Engine.Apply Submit must produce the same
// typed code and path. Since offline validation now IS the engine's
// admission (same build walk, same sibling binder), the assertion pins that
// identity against regressions that would reintroduce a divergent custom
// walker.
func TestBatchValidateMatchesEngineSubmitAdmission(t *testing.T) {
	engineFor := func(t *testing.T) *jobbatch.Engine {
		t.Helper()
		eng, err := jobbatch.NewEngine(jobbatch.Limits{MaxConcurrent: 1, MaxDepth: 33, MaxNodes: 65536})
		require.NoError(t, err)
		return eng
	}
	// The online Submit path parses with the same shared parser before the
	// engine admits the spec, so a parse diagnostic IS the online result.
	online := func(t *testing.T, raw string) error {
		t.Helper()
		spec, err := agent.ParseBatchExternalSpecJSONWithLogic([]byte(raw))
		if err != nil {
			return err
		}
		stampTestLeafKinds(spec)
		_, err = engineFor(t).Apply(jobbatch.Event{Type: jobbatch.EventSubmit, Root: "R", Spec: spec})
		return err
	}
	for _, tc := range []struct {
		name, spec, code, path string
	}{
		{"unknown need", `{"mode":"parallel","items":[{"id":"a","needs":["ghost"],"tool":"view","input":{}}]}`, "unknown_need", "items[0].needs"},
		{"duplicate name", `{"mode":"parallel","items":[{"id":"a","tool":"view","input":{}},{"id":"a","tool":"view","input":{}}]}`, "duplicate_name", "items[1].id"},
		{"graph cycle", `{"mode":"parallel","items":[{"id":"a","needs":["b"],"tool":"view","input":{}},{"id":"b","needs":["a"],"tool":"view","input":{}}]}`, "dependency_cycle", "items"},
		{"bad predicate", `{"mode":"parallel","items":[{"id":"a","if":"needs.ghost.result == 'failed'","tool":"view","input":{}}]}`, "unknown_need", "items.a.if"},
		// Nested children are built (and their graph bound) before the
		// parent binds, so the nested cycle surfaces before the outer leaf's
		// invalid dependency would.
		{"nested cycle plus invalid outer dependency", `{"mode":"parallel","items":[{"id":"outer","needs":["ghost"],"tool":"view","input":{}},{"mode":"parallel","items":[{"id":"x","needs":["y"],"tool":"view","input":{}},{"id":"y","needs":["x"],"tool":"view","input":{}}]}]}`, "dependency_cycle", "items"},
		// Sequential parents refuse leaf logic at the engine's own path.
		{"sequential parent refusal", `{"mode":"sequential","items":[{"id":"a","needs":["x"],"tool":"view","input":{}},{"id":"x","tool":"view","input":{}}]}`, "not_yet_available", "R.1.if"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, offlineErr := runBatchValidate(t, "spec.json", tc.spec, false)
			require.Error(t, offlineErr)
			var offlineDiag *logic.Diagnostic
			require.True(t, errors.As(offlineErr, &offlineDiag), "offline: %v", offlineErr)
			require.Equal(t, tc.code, offlineDiag.Code)
			require.Equal(t, tc.path, offlineDiag.Path)
			engineErr := online(t, tc.spec)
			require.Error(t, engineErr)
			var engineDiag *logic.Diagnostic
			require.True(t, errors.As(engineErr, &engineDiag), "engine: %v", engineErr)
			require.Equal(t, offlineDiag.Code, engineDiag.Code, "code parity")
			require.Equal(t, offlineDiag.Path, engineDiag.Path, "path parity")
			require.Equal(t, offlineDiag.Feature, engineDiag.Feature, "feature parity")
		})
	}
}

func runFlaggedValidateCmd(t *testing.T) (*cobra.Command, *bytes.Buffer) {
	t.Helper()
	NewBatchCmd() // registers the shared flags exactly once
	cmd := &cobra.Command{}
	cmd.Flags().StringP("spec", "f", "-", "")
	cmd.Flags().Bool("json", false, "")
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	return cmd, &out
}

// TestBatchValidateCobraPositionalStdinAndFileFlag runs the real Cobra
// command: the documented positional syntax `rush batch validate <file|->`
// (including `validate -` reading stdin) alongside the retained -f flag.
func TestBatchValidateCobraPositionalStdinAndFileFlag(t *testing.T) {
	writeSpec := func(t *testing.T, name, body string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), name)
		require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
		return path
	}
	path := writeSpec(t, "spec.json", validateJoinSpec)
	for _, tc := range []struct {
		name  string
		args  []string
		stdin string
	}{
		{"positional file", []string{"validate", path}, ""},
		{"positional stdin dash", []string{"validate", "-"}, validateJoinSpec},
		{"flag file", []string{"validate", "-f", path}, ""},
		{"flag stdin", []string{"validate", "-f", "-"}, validateJoinSpec},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := NewBatchCmd()
			var out bytes.Buffer
			root.SetOut(&out)
			root.SetErr(&out)
			if tc.stdin != "" {
				root.SetIn(strings.NewReader(tc.stdin))
			}
			root.SetArgs(tc.args)
			require.NoError(t, root.Execute(), out.String())
			require.Contains(t, out.String(), "structure valid; runtime admission not checked")
		})
	}
}

// TestBatchValidateCobraCreatesNoAppOrDatabaseSideEffects proves the
// validate command performs no App/provider/database work: executed from a
// fresh empty working directory, it leaves no .rush directory, database
// file or other artifact behind.
func TestBatchValidateCobraCreatesNoAppOrDatabaseSideEffects(t *testing.T) {
	tmp := t.TempDir()
	t.Chdir(tmp)
	cmd, out := runFlaggedValidateCmd(t)
	specPath := filepath.Join(tmp, "spec.json")
	require.NoError(t, os.WriteFile(specPath, []byte(validateJoinSpec), 0o600))
	require.NoError(t, batchValidate(cmd, []string{specPath}))
	require.Contains(t, out.String(), "valid")
	entries, err := os.ReadDir(tmp)
	require.NoError(t, err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	require.Equal(t, []string{"spec.json"}, names, "validate must create no .rush dir, database or config artifact")
}
