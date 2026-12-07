package cli

// Help text of the root command's --data-dir flag (SD-D #1143): the flag
// is the only place the data-directory selection is documented, so its
// usage string must carry the whole selection order an operator needs.

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// oneLine collapses the help text's hard wraps so assertions do not depend on
// where a line happens to break.
func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// TestRootHelp_DataDirDocumentsSelectionOrder: the --data-dir usage must
// name every branch of the selection order -- the flag itself, the
// config's data_directory, the legacy worktree-local DB, the shared
// <main>/.rush for linked worktrees, the dev-build isolation, and the
// <cwd>/.rush fallback.
//
// Revert-check: remove any one clause from the flag usage string in
// root.go's init() and this test fails naming it.
func TestRootHelp_DataDirDocumentsSelectionOrder(t *testing.T) {
	root := NewRootCmd()
	t.Parallel()

	flag := root.PersistentFlags().Lookup("data-dir")
	require.NotNil(t, flag, "--data-dir must stay a root persistent flag")

	usage := flag.Usage
	require.Contains(t, usage, "Selection order", "the help must state there is an ordered selection")
	require.Contains(t, usage, "options.data_directory", "priority 2 must be named")
	require.Contains(t, usage, "legacy", "the worktree-local DB rule must be named")
	require.Contains(t, usage, "linked git worktree", "the linked-worktree redirection must be named")
	require.Contains(t, usage, "<main>/.rush", "the shared target must be named")
	require.Contains(t, usage, "dev", "the dev-build isolation must be named")
	require.Contains(t, usage, ".rush/dev", "the dev isolation target must be named")
	require.Contains(t, usage, "<cwd>/.rush", "the fallback must be named")

	// The root Long deliberately points at the FLAGS section instead of
	// duplicating the flag docs (see the --color-scheme note in root.go).
	require.Contains(t, oneLine(root.Long), "--data-dir")
}

// Task #267 (lane helps, final): `rush run` registers --role as REQUIRED
// (run/run.go:457, usage "REQUIRED. Built-in model slot smart|fast|worker|
// reviewer, ..."), but four of the root Example block's `rush run`
// invocations omitted it (prompt, stdin pipe, timeout/caps, session JSON).
// This test pins that every `rush run` command line demonstrated in the
// root Example carries --role. Revert-check: dropping --role from any of
// those examples turns this red.

func TestRootExample_RunLinesDemonstrateRequiredRoleFlag(t *testing.T) {
	root := NewRootCmd()
	require.NotEmpty(t, root.Example, "root command has no Example block")
	// Check --role is still registered with the REQUIRED usage on the run
	// command this Example must demonstrate.
	runCmd, _, err := root.Find([]string{"run"})
	require.NoError(t, err)
	flag := runCmd.Flags().Lookup("role")
	require.NotNil(t, flag, "run command no longer registers --role; update this test")
	require.Contains(t, flag.Usage, "REQUIRED",
		"run --role usage no longer marked REQUIRED; revisit this pin")

	lines := strings.Split(root.Example, "\n")
	checked := 0
	for _, line := range lines {
		// Comment lines may mention `rush run --help`; only command lines count.
		if strings.HasPrefix(strings.TrimSpace(line), "#") || !strings.Contains(line, "rush run ") {
			continue
		}
		checked++
		require.Containsf(t, line, "--role",
			"root Example run line omits required --role flag: %q", line)
	}
	require.Positive(t, checked, "root Example block contains no rush run lines; update this test")
	require.Equalf(t, 4, checked,
		"expected 4 rush run example lines, found %d; update this pin to the new count", checked)
}

// Task #267 (lane helps): the root Long's companion list for `rush
// sessions` and `rush models` must name the subcommands those groups
// actually register. The old text advertised "use / list / set / unset"
// for models (set is a removed tombstone; state/bump/efforts/cache were
// missing) and listed 16 of the 27 sessions subcommands. Revert-check:
// dropping a registered subcommand name from the sessions bullet, or
// re-advertising the removed `set`/`preset` tombstones, turns assertions
// red.

func collapseHelpSpaces(s string) string { return strings.Join(strings.Fields(s), " ") }

// companionBullet returns the collapsed text of the "- `rush <group>`
// ..." bullet in the root Long, up to (not including) the next bullet.
func companionBullet(t *testing.T, long, group string) string {
	t.Helper()
	marker := "- `rush " + group + "`"
	i := strings.Index(long, marker)
	require.GreaterOrEqual(t, i, 0, "root Long has no %q bullet", marker)
	rest := long[i:]
	if j := strings.Index(rest, "\n  - "); j >= 0 {
		rest = rest[:j]
	}
	return collapseHelpSpaces(rest)
}

func TestRootLong_SessionsBulletNamesEverySubcommand(t *testing.T) {
	root := NewRootCmd()
	sessionsCmd, _, err := root.Find([]string{"sessions"})
	require.NoError(t, err)
	subs := sessionsCmd.Commands()
	require.NotEmpty(t, subs, "sessions command has no subcommands")
	bullet := companionBullet(t, root.Long, "sessions")
	for _, sub := range subs {
		require.Containsf(t, bullet, sub.Name(),
			"root Long sessions bullet does not mention subcommand %q", sub.Name())
	}
}

func TestRootLong_ModelsBulletListsCurrentSubsAndSkipsTombstones(t *testing.T) {
	root := NewRootCmd()
	modelsCmd, _, err := root.Find([]string{"models"})
	require.NoError(t, err)
	registered := map[string]bool{}
	for _, sub := range modelsCmd.Commands() {
		registered[sub.Name()] = true
	}
	// Tombstones that only print "(removed ...)" must not be advertised
	// as usable subcommands.
	for _, tombstone := range []string{"set", "preset"} {
		require.True(t, registered[tombstone], "models tombstone %q no longer registered; update this test", tombstone)
		// Whole-word match: "unset" contains "set" and must not trip this.
		require.NotRegexp(t, `(^|[^[:alnum:]_])`+tombstone+`($|[^[:alnum:]_])`, companionBullet(t, root.Long, "models"),
			"root Long models bullet advertises removed subcommand %q", tombstone)
	}
	// The live subcommands must be named.
	for _, live := range []string{"use", "list", "state", "unset", "bump", "efforts", "cache"} {
		require.Truef(t, registered[live], "models subcommand %q is not registered; update the bullet", live)
		require.Containsf(t, companionBullet(t, root.Long, "models"), live,
			"root Long models bullet does not mention subcommand %q", live)
	}
}

// Task #267 (lane helps): the root Long must contain a full inventory of
// the registered root commands — an operator reading it should find every
// command, not only the highlighted scripting/CI ones. Revert-check:
// removing a command's name from the inventory paragraph turns this red.
func TestRootLong_InventoryNamesEveryRegisteredRootCommand(t *testing.T) {
	root := NewRootCmd()
	require.NotEmpty(t, root.Commands(), "root has no commands attached")
	long := collapseHelpSpaces(root.Long)
	for _, sub := range root.Commands() {
		name := sub.Name()
		if name == "help" || name == "completion" {
			continue // added by cobra, not by NewRootCmd
		}
		require.Containsf(t, long, name,
			"root Long inventory does not mention registered command %q", name)
	}
}

// Task #267 (lane helps, rev 3 accuracy repair): the inventory paragraph is
// presented alphabetically, and the first revision listed "worktree,
// qwen-del, qwen-init." — qwen-* misplaced after worktree instead of after
// "queue" (`qu` sorts before `qw`). Revert-check: moving qwen-* back to the
// end (or dropping one) turns this red.
func TestRootLong_InventoryIsAlphabetical(t *testing.T) {
	root := NewRootCmd()
	marker := "Full inventory of registered commands"
	i := strings.Index(root.Long, marker)
	require.GreaterOrEqual(t, i, 0)
	var names []string
	inInventory := false
	for _, field := range strings.Fields(root.Long[i:]) {
		name := strings.Trim(field, ".,`")
		if name == "api," || name == "api" {
			inInventory = true
		}
		if !inInventory {
			continue
		}
		if name == "see" { // tail prose after the list
			names = names[:len(names)-1]
			break
		}
		if !(name[0] >= 'a' && name[0] <= 'z') || name == "see" {
			break
		}
		names = append(names, name)
	}
	require.GreaterOrEqual(t, len(names), 45, "inventory paragraph parsed too few names")
	require.Subset(t, names, []string{"api", "qwen-del", "qwen-init", "queue", "worktree"})
	for j := 1; j < len(names); j++ {
		require.Lessf(t, names[j-1], names[j],
			"inventory not alphabetical at %q > %q", names[j-1], names[j])
	}
	require.Equal(t, "worktree", names[len(names)-1], "worktree must be last")
}

// Task #267 (lane helps, final follow-up): `lock list` previously registered
// only a Short (no Long). Added the smallest useful Long verified against
// the implementation (newLockListCmd RunE): it prints each lock name plus
// its current holder, quarantined stuck holders, and waiters, and never
// modifies a lock. Revert-check: emptying the Long turns the assertions red.

func TestLockListLong_DescribesHoldersAndReadOnly(t *testing.T) {
	cmd := newLockListCmd()
	require.NotEmpty(t, cmd.Long)
	long := strings.Join(strings.Fields(cmd.Long), " ")
	require.Contains(t, long, "holder")
	require.Contains(t, long, "quarantined")
	require.Contains(t, long, "waiters")
	require.Contains(t, long, "Read-only")
}
