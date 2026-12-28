package sessclean

// The `sessions reindex` subcommand: rebuild the registry summaries of the
// sessions kept in their own tree databases.

import (
	"fmt"

	"github.com/PHPCraftdream/rush/internal/app"
	"github.com/PHPCraftdream/rush/internal/session/service/routed"
	"github.com/PHPCraftdream/rush/internal/store/treestore"
	"github.com/spf13/cobra"
)

// NewSessionsReindexCmd returns a fresh sessions reindex command.
func NewSessionsReindexCmd(setup func(*cobra.Command) (*app.App, error)) *cobra.Command {
	return &cobra.Command{
		Use:   "reindex",
		Short: "Rebuild the registry summaries of per-tree sessions",
		Long: `With options.store.layout "per_tree", session lists and "rush run --continue"
read a summary of every session tree from the tree registry instead of opening
each tree database. Rush keeps the summaries current by itself. Run reindex when
they cannot be trusted: after a power failure, or after copying or restoring
files of the data directory by hand.

It drops all summaries and reads every tree again, without a time limit. No
session data is changed. It is safe while other rush processes run: a tree one
of them has open is left to that process. A tree that cannot be read is named
and makes the command fail.

It also registers tree folders the registry does not know, and rebuilds a
registry that is missing or damaged; the damaged files are kept under another
name. Stop every other rush process of the data directory before such a rebuild:
the command refuses it otherwise.`,
		Args: cobra.NoArgs,
		Example: `
rush sessions reindex
  `,
		RunE: func(cmd *cobra.Command, _ []string) error {
			a, err := setup(cmd)
			if err != nil {
				return err
			}
			defer a.Shutdown()
			summarized, busy, err := routed.Reindex(cmd.Context(), a.Sessions)
			if err != nil && !treestore.IsUnreadable(err) {
				return fmt.Errorf("failed to reindex sessions: %w", err)
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "summarized %d session tree(s)\n", summarized)
			if busy > 0 {
				fmt.Fprintf(cmd.ErrOrStderr(), "left %d session tree(s) to a running rush process\n", busy)
			}
			if err != nil {
				// Printed here: the CLI's error report may wrap the names.
				fmt.Fprintln(cmd.ErrOrStderr(), "warning:", err)
				return fmt.Errorf("some session trees stay unsummarized: %w", err)
			}
			return nil
		},
	}
}
