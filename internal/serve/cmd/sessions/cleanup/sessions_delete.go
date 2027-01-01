package sessclean

// The `sessions delete` subcommand: delete a session and all its messages
// by full id or hash prefix.

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/PHPCraftdream/rush/internal/app"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit"
	cliout "github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit/out"
	sesslocks "github.com/PHPCraftdream/rush/internal/serve/cmd/sessions/live/locks"
	"github.com/PHPCraftdream/rush/internal/session/proc/sessionlock"
	session "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/session/service/routed"
	"github.com/spf13/cobra"
)

var sessionsDeleteCmd = &cobra.Command{
	Use:     "delete <id>",
	Aliases: []string{"rm"},
	Short:   "Delete a session and all its messages",
	Long: `Permanently delete a session row and every message attached to it.

The <id> can be a full session id or a hash prefix (as printed by
"sessions list"). Use this to clean up scratch sessions created during
experiments — for example, the per-PR ids that "rush run --session pr-NN"
leaves behind after the work is merged.

Deletion is refused while a turn holds the session lock or a live run driver
owns the session. Wait for it to finish, or use "rush sessions kill <id>" if
the lock holder is stuck.

With --damaged it removes a session whose own tree database is missing or
damaged, together with every session of that tree. The files are moved aside in
the data directory, not deleted. A readable session is refused.`,
	Args: cobra.ExactArgs(1),
	Example: `
rush sessions delete pr-42
rush sessions delete 8a3f0c  # match by hash prefix
  `,
	RunE: func(cmd *cobra.Command, args []string) error {
		a, err := cmdkit.SetupApp(cmd)
		if err != nil {
			return err
		}
		defer a.Shutdown()
		return deleteSessionByIDOrHash(cmd.Context(), a, args[0], false)
	},
}

func NewSessionsDeleteCmd(setup func(*cobra.Command) (*app.App, error)) *cobra.Command {
	cmd := cmdkit.DeepFreshCmd(sessionsDeleteCmd)
	cmd.Flags().Bool("damaged", false, "Delete a missing or corrupt per-tree database and all sessions in its tree")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		// Not a bound variable: the command tree is copied.
		damaged, err := cmd.Flags().GetBool("damaged")
		if err != nil {
			return err
		}
		a, err := setup(cmd)
		if err != nil {
			return err
		}
		defer a.Shutdown()
		return deleteSessionByIDOrHash(cmd.Context(), a, args[0], damaged)
	}
	return cmd
}

func deleteSessionByIDOrHash(ctx context.Context, a *app.App, idOrHash string, damaged bool) error {
	if damaged {
		return deleteDamaged(ctx, a, idOrHash)
	}
	sess, err := cmdkit.ResolveSessionIDStrict(ctx, a.Sessions, idOrHash)
	if err != nil {
		return hintDamaged(ctx, a, idOrHash, err)
	}
	guard, release := acquireSessionLocks(a.Config().Options.DataDirectory)
	defer release()
	if err := guard([]string{sess.ID}); err != nil {
		return fmt.Errorf("refusing to delete session %s: %w; wait for it to finish, or run `rush sessions kill %s` if it is stuck", sess.ID, err, sess.ID)
	}
	if reason := sesslocks.LiveDriverProtection(ctx, a, sess.ID); reason != "" {
		return fmt.Errorf("refusing to delete session %s: %s; wait for it to finish, or run `rush sessions kill %s` if it is stuck", sess.ID, reason, sess.ID)
	}
	if err := sesslocks.DeleteUndriven(ctx, a, sess.ID); err != nil {
		return hintDamaged(ctx, a, sess.ID, fmt.Errorf("failed to delete session %s: %w", sess.ID, err))
	}
	fmt.Fprintf(os.Stderr, "deleted session %s (%s)\n", sess.ID, cliout.Short(session.HashID(sess.ID)))
	return nil
}

func deleteDamaged(ctx context.Context, a *app.App, idOrHash string) error {
	sessions, ok := a.Sessions.(*routed.Service)
	if !ok {
		return errors.New("--damaged: this data directory has no tree databases")
	}
	id, err := sessions.ResolveKnownID(ctx, idOrHash)
	if err != nil {
		return err
	}
	guard, release := acquireSessionLocks(a.Config().Options.DataDirectory)
	defer release()
	deleted, aside, err := sessions.DeleteDamaged(ctx, id, guard)
	if err != nil {
		return fmt.Errorf("failed to delete damaged session %s: %w", id, err)
	}
	fmt.Fprintf(os.Stderr, "deleted %d session(s) of the damaged tree of %s\n", len(deleted), id)
	if aside != "" {
		fmt.Fprintf(os.Stderr, "its files are kept in %s\n", aside)
	}
	return nil
}

// hintDamaged adds the way out to an error of a session whose tree is damaged.
func hintDamaged(ctx context.Context, a *app.App, idOrHash string, err error) error {
	sessions, ok := a.Sessions.(*routed.Service)
	if !ok {
		return err
	}
	id, idErr := sessions.ResolveKnownID(ctx, idOrHash)
	if idErr != nil {
		return err
	}
	if damaged, checkErr := sessions.Trees().Damaged(ctx, id); checkErr != nil || !damaged {
		return err
	}
	return fmt.Errorf("the tree database of session %s is damaged, retry with --damaged: %w", id, err)
}

// acquireSessionLocks returns a guard that takes the lock of every session it is
// given, and the release of those taken.
func acquireSessionLocks(dataDir string) (func([]string) error, func()) {
	var locks []*sessionlock.SessionLock
	guard := func(ids []string) error {
		for _, id := range ids {
			lock, err := sessionlock.TryAcquireSessionLock(dataDir, id)
			if err != nil {
				return fmt.Errorf("refusing to delete: session %q lock is held or unknown: %w", id, err)
			}
			locks = append(locks, lock)
		}
		return nil
	}
	release := func() {
		for _, lock := range locks {
			_ = lock.Release()
		}
	}
	return guard, release
}
