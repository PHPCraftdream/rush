package cli

import (
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

func TestRootCommandTreeGolden(t *testing.T) {
	var lines []string
	var missingArgs []string
	var walk func(prefix string, command *cobra.Command)
	walk = func(prefix string, command *cobra.Command) {
		for _, child := range command.Commands() {
			path := strings.TrimSpace(prefix + " " + child.Name())
			lines = append(lines, path+"|"+child.Use)
			child.LocalNonPersistentFlags().VisitAll(func(f *pflag.Flag) {
				lines = append(lines, path+"|--"+f.Name+"|"+f.Shorthand+"|"+f.Value.Type()+"|"+f.DefValue)
			})
			if child.Runnable() && !child.HasSubCommands() && child.Args == nil {
				missingArgs = append(missingArgs, child.CommandPath())
			}
			walk(path, child)
		}
	}
	walk("", NewRootCmd())
	sort.Strings(lines)
	actual := strings.Join(lines, "\n") + "\n"
	path := filepath.Join("testdata", "root_command_tree.golden")
	if os.Getenv("UPDATE_GOLDEN") == "1" {
		if err := os.WriteFile(path, []byte(actual), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(want) != actual {
		actualSet := make(map[string]struct{})
		for _, line := range strings.Split(strings.TrimSuffix(actual, "\n"), "\n") {
			actualSet[line] = struct{}{}
		}
		goldenSet := make(map[string]struct{})
		for _, line := range strings.Split(strings.TrimSuffix(string(want), "\n"), "\n") {
			goldenSet[line] = struct{}{}
		}
		var extra, missing []string
		for line := range actualSet {
			if _, ok := goldenSet[line]; !ok {
				extra = append(extra, "extra: "+line)
			}
		}
		for line := range goldenSet {
			if _, ok := actualSet[line]; !ok {
				missing = append(missing, "missing: "+line)
			}
		}
		sort.Strings(extra)
		sort.Strings(missing)
		diagnostics := append(extra, missing...)
		diagnostics = append(diagnostics, "count: extra="+strconv.Itoa(len(extra))+" missing="+strconv.Itoa(len(missing)))
		t.Errorf("root command tree differs from %s:\n%s", path, strings.Join(diagnostics, "\n"))
	}
	if len(missingArgs) > 0 {
		sort.Strings(missingArgs)
		t.Errorf("runnable leaf commands without Args: %s", strings.Join(missingArgs, ", "))
	}
}

// Revert-check rationale: the former bug registered the settings lock command
// twice on the root, once augmented with the machine-lock `run`/`list`
// subcommands and once bare. Cobra routes by the first name match in the child
// slice, which Commands() re-sorts in place (unstable for equal names), so
// routing depended on that order and "lock" was duplicated in help output and
// the golden tree. Re-adding a second settingsctl.NewLockCmd() to
// root.AddCommand fails TestLockRouting_SingleRegistration on the count check
// and TestRootCommandTreeGolden on the duplicated lock rows.
func TestLockRouting_SingleRegistration(t *testing.T) {
	root := NewRootCmd()
	var locks []*cobra.Command
	for _, child := range root.Commands() {
		if child.Name() == "lock" {
			locks = append(locks, child)
		}
	}
	if len(locks) != 1 {
		t.Fatalf("root must register exactly one `lock` command, got %d", len(locks))
	}
	if got := len(locks[0].Commands()); got != 2 {
		t.Fatalf("root `lock` must have exactly 2 subcommands (run, list), got %d", got)
	}

	lockCmd := locks[0]
	var runCmd, listCmd *cobra.Command
	for _, child := range lockCmd.Commands() {
		switch child.Name() {
		case "run":
			runCmd = child
		case "list":
			listCmd = child
		}
	}
	if runCmd == nil || listCmd == nil {
		t.Fatalf("root `lock` must expose run and list subcommands, got %v", lockCmd.Commands())
	}
	var unlockCmd *cobra.Command
	for _, child := range root.Commands() {
		if child.Name() == "unlock" {
			unlockCmd = child
			break
		}
	}
	if unlockCmd == nil {
		t.Fatal("root must register an `unlock` command")
	}

	cases := []struct {
		args       []string
		commandDir string
		want       *cobra.Command
	}{
		{[]string{"lock", "run", "build", "--", "go", "build", "./..."}, "lock run", runCmd},
		{[]string{"lock", "list"}, "lock list", listCmd},
		{[]string{"lock", "s3cr3t"}, "lock", lockCmd},
		{[]string{"unlock", "s3cr3t"}, "unlock", unlockCmd},
	}
	for _, tc := range cases {
		cmd, _, err := root.Find(tc.args)
		if err != nil {
			t.Fatalf("Find(%v): unexpected error: %v", tc.args, err)
		}
		if cmd != tc.want {
			t.Errorf("Find(%v) routed to %q, want %q", tc.args, cmd.CommandPath(), tc.commandDir)
		}
	}

	// Traverse (used when root.TraverseChildren is enabled) must agree with
	// Find for every case, routed to the same command nodes.
	for _, tc := range cases {
		cmd, _, err := root.Traverse(tc.args)
		if err != nil {
			t.Fatalf("Traverse(%v): unexpected error: %v", tc.args, err)
		}
		if cmd != tc.want {
			t.Errorf("Traverse(%v) routed to %q, want %q", tc.args, cmd.CommandPath(), tc.commandDir)
		}
	}
}
