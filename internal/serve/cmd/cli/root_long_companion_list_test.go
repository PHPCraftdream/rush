package cli

// Task #267 (lane helps): the root Long's companion list for `rush
// sessions` and `rush models` must name the subcommands those groups
// actually register. The old text advertised "use / list / set / unset"
// for models (set is a removed tombstone; state/bump/efforts/cache were
// missing) and listed 16 of the 27 sessions subcommands. Revert-check:
// dropping a registered subcommand name from the sessions bullet, or
// re-advertising the removed `set`/`preset` tombstones, turns assertions
// red.

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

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
