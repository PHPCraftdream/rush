package reports

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	stopctl "github.com/PHPCraftdream/rush/internal/kit/fs/stopcontrol"
)

func setup(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	workspace := filepath.Join(root, "workspace")
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RUSH_GLOBAL_DIR", filepath.Join(root, "global"))
	t.Setenv("RUSH_GLOBAL_DATA", filepath.Join(root, "global-data"))
	t.Setenv("RUSH_GLOBAL_CONFIG", filepath.Join(root, "global-config"))
	return workspace, filepath.Join(workspace, ".rush")
}

func execute(t *testing.T, input string, args ...string) (string, error) {
	t.Helper()
	cmd := NewStopCommand()
	cmd.Flags().String("cwd", "", "")
	cmd.Flags().String("data-dir", "", "")
	var out strings.Builder
	cmd.SetOut(&out)
	cmd.SetErr(&strings.Builder{})
	cmd.SetIn(strings.NewReader(input))
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

// This exercises NewStopCommand's production RunE path, not authenticate alone:
// removing the authenticate call lets the lift delete this locked record.
func TestStopLiftRequiresAuthenticationThroughCommand(t *testing.T) {
	workspace, data := setup(t)
	salt, hash, err := stopctl.HashPassword("valid")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := stopctl.Write(data, stopctl.Stop{End: now.Add(time.Hour), CreatedAt: now, Reason: "protected", Scope: "local", Salt: salt, Hash: hash, Iterations: stopctl.Iterations}); err != nil {
		t.Fatal(err)
	}
	_, err = execute(t, "invalid\ninvalid\ninvalid\n", "--lift", "--local", "--cwd", workspace, "--password-stdin")
	var coded interface{ ExitCode() int }
	if !errors.Is(err, ErrWrongPassword) || !errors.As(err, &coded) || coded.ExitCode() != 76 {
		t.Fatalf("unauthorized production lift decision not enforced: %v", err)
	}
	stored, active, err := stopctl.ReadTarget(data, "local")
	if err != nil || !active || stored.Reason != "protected" {
		t.Fatalf("unauthorized lift changed stop: active=%v record=%+v err=%v", active, stored, err)
	}
}

func TestGlobalActionsIgnoreMalformedWorkspaceConfig(t *testing.T) {
	workspace, _ := setup(t)
	if err := os.WriteFile(filepath.Join(workspace, "rush.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := execute(t, "", "2h", "--cwd", workspace); err != nil {
		t.Fatalf("default global set failed: %v", err)
	}
	out, err := execute(t, "", "--status", "--global", "--json", "--cwd", workspace)
	if err != nil {
		t.Fatalf("explicit global status failed: %v", err)
	}
	var got statusOutput
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	if !got.InForce || got.Scope != "global" {
		t.Fatalf("global stop missing from status: %+v", got)
	}
}

func TestDurationValidation(t *testing.T) {
	workspace, _ := setup(t)
	for _, duration := range []string{"0s", "-1h", "31d", "invalid"} {
		_, err := execute(t, "", "--local", "--cwd", workspace, "--", duration)
		if err == nil || !strings.Contains(err.Error(), "positive and no more than 30 days") {
			t.Fatalf("%q: %v", duration, err)
		}
	}
	if _, err := execute(t, "", "30d", "--local", "--cwd", workspace); err != nil {
		t.Fatal(err)
	}
}

func TestStatusJSONAndMalformedRecord(t *testing.T) {
	workspace, data := setup(t)
	now := time.Now().UTC()
	if err := stopctl.Write(data, stopctl.Stop{End: now.Add(time.Hour), CreatedAt: now, Reason: "pause", Scope: "local"}); err != nil {
		t.Fatal(err)
	}
	out, err := execute(t, "", "--status", "--local", "--json", "--cwd", workspace)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"in_force", "scope", "end", "reason", "locked"} {
		if _, ok := got[key]; !ok {
			t.Fatalf("missing %s: %s", key, out)
		}
	}
	if _, ok := got["hash"]; ok {
		t.Fatalf("hash serialized: %s", out)
	}
	if err := os.WriteFile(filepath.Join(data, stopctl.FileName), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := execute(t, "", "--status", "--local", "--cwd", workspace); err == nil {
		t.Fatal("malformed record status did not return error")
	}
}

func TestStatusHumanReportsLockedAndInactive(t *testing.T) {
	workspace, data := setup(t)
	salt, hash, err := stopctl.HashPassword("secret")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := stopctl.Write(data, stopctl.Stop{End: now.Add(time.Hour), CreatedAt: now, Reason: "protected", Scope: "local", Salt: salt, Hash: hash, Iterations: stopctl.Iterations}); err != nil {
		t.Fatal(err)
	}
	out, err := execute(t, "", "--status", "--local", "--cwd", workspace)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"Stop in force (local)", "protected", "Locked: yes"} {
		if !strings.Contains(out, field) {
			t.Fatalf("human status missing %q: %s", field, out)
		}
	}
	if err := stopctl.Remove(data); err != nil {
		t.Fatal(err)
	}
	out, err = execute(t, "", "--status", "--local", "--cwd", workspace)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "No stop is in force.") || !strings.Contains(out, "Locked: no") {
		t.Fatalf("inactive human status missing unlocked state: %s", out)
	}
}

func TestLockedStopNonTTYUsesSinglePasswordLine(t *testing.T) {
	workspace, data := setup(t)
	salt, hash, err := stopctl.HashPassword("secret")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := stopctl.Write(data, stopctl.Stop{End: now.Add(time.Hour), CreatedAt: now, Reason: "protected", Scope: "local", Salt: salt, Hash: hash, Iterations: stopctl.Iterations}); err != nil {
		t.Fatal(err)
	}
	if _, err := execute(t, "secret\n", "--lift", "--local", "--cwd", workspace); err != nil {
		t.Fatalf("one non-terminal password line did not lift stop: %v", err)
	}
	if _, err := os.Stat(filepath.Join(data, stopctl.FileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lift did not remove stop file: %v", err)
	}
}

func TestLockedStopWrongSingleNonTTYPasswordExits76(t *testing.T) {
	workspace, data := setup(t)
	salt, hash, err := stopctl.HashPassword("secret")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := stopctl.Write(data, stopctl.Stop{End: now.Add(time.Hour), CreatedAt: now, Reason: "protected", Scope: "local", Salt: salt, Hash: hash, Iterations: stopctl.Iterations}); err != nil {
		t.Fatal(err)
	}
	_, err = execute(t, "wrong\n", "--lift", "--local", "--cwd", workspace)
	var coded interface{ ExitCode() int }
	if !errors.Is(err, ErrWrongPassword) || !errors.As(err, &coded) || coded.ExitCode() != 76 {
		t.Fatalf("wrong one-line password should exit 76, got %v", err)
	}
	if _, active, readErr := stopctl.ReadTarget(data, "local"); readErr != nil || !active {
		t.Fatalf("wrong password changed stop: active=%v err=%v", active, readErr)
	}
}

func TestLockedMutationRequiresPassword(t *testing.T) {
	// Production-only revert check: removing authentication from the mutation
	// callback changes the record and fails the persisted-record assertions.
	workspace, data := setup(t)
	salt, hash, err := stopctl.HashPassword("correct")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	record := stopctl.Stop{End: now.Add(time.Hour), CreatedAt: now, Reason: "protected", Scope: "local", Salt: salt, Hash: hash, Iterations: stopctl.Iterations}
	if err := stopctl.Write(data, record); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		input string
		args  []string
	}{
		{name: "replacement with one wrong password", input: "wrong\n", args: []string{"2h", "--local", "--cwd", workspace, "--password-stdin"}},
		{name: "replacement", input: "wrong\nwrong\nwrong\n", args: []string{"2h", "--local", "--cwd", workspace, "--password-stdin"}},
		{name: "lift", input: "wrong\nwrong\nwrong\n", args: []string{"--lift", "--local", "--cwd", workspace, "--password-stdin"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := execute(t, tc.input, tc.args...)
			var coded interface{ ExitCode() int }
			if !errors.Is(err, ErrWrongPassword) || !errors.As(err, &coded) || coded.ExitCode() != 76 {
				t.Fatalf("expected locked authorization failure with exit 76, got %v", err)
			}
			stored, active, err := stopctl.ReadTarget(data, "local")
			if err != nil || !active || stored.Reason != "protected" {
				t.Fatalf("unauthorized mutation changed stop: %+v %v", stored, err)
			}
		})
	}
}

func TestLockedLiftExtensionAndShortening(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "lift", args: []string{"--lift", "--local"}},
		{name: "extend", args: []string{"3h", "--local"}},
		{name: "shorten", args: []string{"30m", "--local"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workspace, data := setup(t)
			salt, hash, err := stopctl.HashPassword("secret")
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC()
			if err := stopctl.Write(data, stopctl.Stop{End: now.Add(time.Hour), CreatedAt: now, Reason: "protected", Scope: "local", Salt: salt, Hash: hash, Iterations: stopctl.Iterations}); err != nil {
				t.Fatal(err)
			}
			args := append(tc.args, "--cwd", workspace, "--password-stdin")
			for _, input := range []string{"", "wrong\nwrong\nwrong\n"} {
				_, err := execute(t, input, args...)
				if err == nil {
					t.Fatalf("mutation succeeded without the right password (input %q)", input)
				}
				stored, active, readErr := stopctl.ReadTarget(data, "local")
				if readErr != nil || !active || stored.Reason != "protected" {
					t.Fatalf("unauthorized mutation changed stop: %+v %v", stored, readErr)
				}
			}
			_, err = execute(t, "secret\n", args...)
			if err != nil {
				t.Fatal(err)
			}
			if tc.name == "lift" {
				if _, err := os.Stat(filepath.Join(data, stopctl.FileName)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("lift did not remove stop file: %v", err)
				}
			}
		})
	}
}

func TestUnlockedReplacementNeedsNoPassword(t *testing.T) {
	workspace, data := setup(t)
	now := time.Now().UTC()
	if err := stopctl.Write(data, stopctl.Stop{End: now.Add(time.Hour), CreatedAt: now, Reason: "unlocked", Scope: "local"}); err != nil {
		t.Fatal(err)
	}
	if _, err := execute(t, "", "2h", "--local", "--cwd", workspace); err != nil {
		t.Fatal(err)
	}
	stored, active, err := stopctl.ReadTarget(data, "local")
	if err != nil || !active || stored.Hash != "" || stored.Reason != "Stopped by user" {
		t.Fatalf("unlocked replacement failed: %+v %v", stored, err)
	}
}

func TestStopFlagScopeErrors(t *testing.T) {
	workspace, _ := setup(t)
	for _, args := range [][]string{
		{"--status", "--local", "--global", "--cwd", workspace},
		{"--status", "--local", "--global", "--json", "--cwd", workspace},
		{"1h", "--local", "--global", "--cwd", workspace},
		{"--lift", "--local", "--global", "--cwd", workspace},
		{"1h", "--global", "--cwd", workspace},
		{"--lift", "--global", "--cwd", workspace},
	} {
		if _, err := execute(t, "", args...); err == nil {
			t.Fatalf("expected scope/usage error for %v", args)
		}
	}
}

func TestStatusScopeDefaultAndInactive(t *testing.T) {
	workspace, data := setup(t)
	out, err := execute(t, "", "--status", "--json", "--cwd", workspace)
	if err != nil {
		t.Fatal(err)
	}
	var inactive statusOutput
	if err := json.Unmarshal([]byte(out), &inactive); err != nil {
		t.Fatal(err)
	}
	if inactive.InForce || inactive.Scope != "" || inactive.End != nil || inactive.Reason != "" || inactive.Locked {
		t.Fatalf("unexpected inactive status: %+v", inactive)
	}
	now := time.Now().UTC()
	if err := stopctl.Write(data, stopctl.Stop{End: now.Add(time.Hour), CreatedAt: now, Reason: "local", Scope: "local"}); err != nil {
		t.Fatal(err)
	}
	globalDir := filepath.Dir(stopctl.GlobalPath())
	if err := stopctl.Write(globalDir, stopctl.Stop{End: now.Add(time.Hour), CreatedAt: now, Reason: "global", Scope: "global"}); err != nil {
		t.Fatal(err)
	}
	out, err = execute(t, "", "--status", "--json", "--cwd", workspace)
	if err != nil {
		t.Fatal(err)
	}
	var got statusOutput
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	if !got.InForce || got.Scope != "global" || got.Reason != "global" {
		t.Fatalf("global status did not take precedence: %+v", got)
	}
}

// Pins the help text's documented mutation scope so regressions in the Long
// description fail fast: setting/lifting defaults to global, --local targets
// the current workspace.
func TestStopHelpDocumentsMutationScope(t *testing.T) {
	long := NewStopCommand().Long
	for _, want := range []string{
		"Setting or lifting a stop defaults to the global scope",
		"--local targets",
		"the current workspace",
	} {
		if !strings.Contains(long, want) {
			t.Fatalf("help Long missing mutation-scope text %q: %s", want, long)
		}
	}
}

func TestLockPasswordsAndNoMaterialInStatus(t *testing.T) {
	workspace, data := setup(t)
	if _, err := execute(t, "secret\n", "1h", "--local", "--lock", "--password-stdin", "--cwd", workspace); err != nil {
		t.Fatal(err)
	}
	encoded, err := os.ReadFile(filepath.Join(data, stopctl.FileName))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "secret") {
		t.Fatal("password serialized")
	}
	out, err := execute(t, "", "--status", "--local", "--json", "--cwd", workspace)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "hash") || strings.Contains(out, "salt") || strings.Contains(out, "iterations") || strings.Contains(out, "secret") {
		t.Fatalf("password material in status: %s", out)
	}
}
