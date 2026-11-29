package sesslocks

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/PHPCraftdream/rush/internal/app"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit"
	cliout "github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit/out"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/sessions/sesskit"
	"github.com/PHPCraftdream/rush/internal/session/proc/sessionlock"
	session "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/db/dbconn"
	"github.com/spf13/cobra"
)

// Ownership note: sessions purge is implemented with other lock-family
// commands; setup and maintenance helpers are qualified through cmdkit and
// sesskit, and output uses cliout.
func reclaimOwnHostID(a *app.App) string {
	if a == nil || a.BatchHostStore() == nil {
		return ""
	}
	return a.BatchHostStore().HostID()
}

func NewSessionsExpireCmd() *cobra.Command { return newExpireSessionsCmd() }

// AutoExpireFromRun applies a bounded expiry sweep from normal CLI run startup.
// A durable stamp caps attempts to once per 24 hours per data directory.
func AutoExpireFromRun(ctx context.Context, a *app.App, caller string, age time.Duration, now time.Time) error {
	return autoExpireFromRun(ctx, a, caller, age, now)
}

func autoExpireFromRun(ctx context.Context, a *app.App, caller string, age time.Duration, now time.Time) error {
	if a == nil || age < 24*time.Hour {
		return nil
	}
	stamp := filepath.Join(a.Config().Options.DataDirectory, ".autopurge-stamp")
	guard, err := sessionlock.TryAcquireSessionLock(a.Config().Options.DataDirectory, "autopurge-maintenance")
	if err != nil {
		return nil
	}
	defer guard.Release()
	if b, err := os.ReadFile(stamp); err == nil {
		if unix, parseErr := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64); parseErr == nil && now.Sub(time.Unix(unix, 0)) < 24*time.Hour {
			return nil
		}
	}
	tmp := stamp + ".tmp"
	if err := os.WriteFile(tmp, []byte(strconv.FormatInt(now.Unix(), 10)), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, stamp); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return expireApp(ctx, a, age, now, caller, 5, false, true)
}

func newExpireSessionsCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "expire", Short: "Delete old inactive session trees", Args: cobra.NoArgs}
	cmd.Flags().Bool("dry-run", false, "Show eligible trees without deleting")
	cmd.Flags().String("age", "30d", "Minimum inactive age (at least 1d)")
	cmd.Flags().Bool("yes", false, "Confirm deletion")
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		ageText, _ := cmd.Flags().GetString("age")
		age, err := parseAge(ageText)
		if err != nil || age < 24*time.Hour {
			return fmt.Errorf("--age must be at least 1d: %q", ageText)
		}
		dryRun, _ := cmd.Flags().GetBool("dry-run")
		yes, _ := cmd.Flags().GetBool("yes")
		if !dryRun && !yes {
			return fmt.Errorf("refusing to expire session trees without --yes")
		}
		return expireSessions(cmd, age, dryRun, yes, cmdkit.SetupApp)
	}
	return cmd
}

func expireSessions(cmd *cobra.Command, age time.Duration, dryRun, yes bool, setup func(*cobra.Command) (*app.App, error)) error {
	return expireSessionsAt(cmd, age, dryRun, yes, time.Now, setup)
}

func expireSessionsAt(cmd *cobra.Command, age time.Duration, dryRun, yes bool, clock func() time.Time, setup func(*cobra.Command) (*app.App, error)) error {
	a, err := setup(cmd)
	if err != nil {
		return err
	}
	defer a.Shutdown()
	return expireApp(cmd.Context(), a, age, clock(), "", 0, dryRun, yes)
}

func expireApp(ctx context.Context, a *app.App, age time.Duration, now time.Time, caller string, maxTrees int, dryRun, yes bool) error {
	started := time.Now()
	all, err := a.Sessions.ListAll(ctx)
	if err != nil {
		return err
	}
	children := make(map[string][]string)
	ids := make(map[string]session.Session, len(all))
	for _, s := range all {
		if s.ParentSessionID != "" {
			children[s.ParentSessionID] = append(children[s.ParentSessionID], s.ID)
		}
	}
	for _, s := range all {
		ids[s.ID] = s
	}
	visited := make(map[string]bool)
	removed := 0
	for _, root := range all {
		if maxTrees > 0 && time.Since(started) > 5*time.Second {
			break
		}
		if visited[root.ID] || root.ParentSessionID != "" {
			continue
		}
		tree := []string{}
		stack := []string{root.ID}
		fresh := false
		newest := int64(0)
		for len(stack) > 0 {
			id := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if visited[id] {
				continue
			}
			visited[id] = true
			s, ok := ids[id]
			if !ok {
				continue
			}
			tree = append(tree, id)
			if s.UpdatedAt > newest {
				newest = s.UpdatedAt
			}
			for _, child := range children[id] {
				stack = append(stack, child)
			}
		}
		for _, id := range tree {
			if maxTrees > 0 && time.Since(started) > 5*time.Second {
				fresh = true
				break
			}
			var messageAt, batchAt int64
			if err := a.DB().QueryRowContext(ctx, "SELECT COALESCE(MAX(updated_at),0) FROM messages WHERE session_id=?", id).Scan(&messageAt); err != nil {
				return err
			}
			if err := a.DB().QueryRowContext(ctx, "SELECT COALESCE(MAX(updated_at),0) FROM batch_nodes WHERE owner_session_id=?", id).Scan(&batchAt); err != nil {
				return err
			}
			if messageAt > newest {
				newest = messageAt
			}
			if batchAt > newest {
				newest = batchAt
			}
			state := sessionlock.InspectSessionLock(a.Config().Options.DataDirectory, id, 20*time.Second)
			if state.StatErr != nil || state.Live {
				fresh = true
			}
			lockInfo, lockErr := os.Stat(sessionlock.SessionLockPath(a.Config().Options.DataDirectory, id))
			if lockErr != nil && !os.IsNotExist(lockErr) {
				fresh = true
			}
			if lockErr == nil && lockInfo.ModTime().Unix() > newest {
				newest = lockInfo.ModTime().Unix()
			}
			activity, activityErr := a.SessionActivity(ctx, id)
			if activityErr != nil || sesskit.KindIsLive(activity.Verdict.Kind) || len(activity.Facts.Unreadable) > 0 || LiveOwnerProtection(ctx, a, id) != "" {
				fresh = true
			}
			var pending int
			if err := a.DB().QueryRowContext(ctx, "SELECT (SELECT COUNT(*) FROM batch_nodes WHERE owner_session_id=? AND state IN ('pending','starting','running','cancelling')) + (SELECT COUNT(*) FROM session_run_queue WHERE session_id=? AND status IN ('pending','leased')) + (SELECT COUNT(*) FROM wake_schedules WHERE owner_session_id=? AND state='active') + (SELECT COUNT(*) FROM session_notices WHERE owner=? AND delivery='pending')", id, id, id, id).Scan(&pending); err != nil {
				return err
			}
			if pending > 0 {
				fresh = true
			}
			var held int
			if err := a.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM session_notices WHERE owner=? AND kind='child_question' AND delivery='pending'", id).Scan(&held); err != nil {
				return err
			}
			if held > 0 {
				fresh = true
			}
		}
		for i, j := 0, len(tree)-1; i < j; i, j = i+1, j-1 {
			tree[i], tree[j] = tree[j], tree[i]
		}
		if maxTrees > 0 && time.Since(started) > 5*time.Second {
			break
		}
		if caller != "" {
			for _, id := range tree {
				if id == caller {
					fresh = true
				}
			}
		}
		if maxTrees > 0 && time.Since(started) > 5*time.Second {
			break
		}
		if fresh || newest == 0 || now.Sub(time.Unix(newest, 0)) < age {
			continue
		}
		var size int64
		for _, id := range tree {
			var part int64
			if err := a.DB().QueryRowContext(ctx, "SELECT COALESCE(SUM(length(parts)),0) FROM messages WHERE session_id=?", id).Scan(&part); err != nil {
				return err
			}
			size += part
		}
		if maxTrees > 0 && time.Since(started) > 5*time.Second {
			break
		}
		fmt.Fprintf(os.Stderr, "%s tree %s members=%d age=%s size~%s\n", map[bool]string{true: "would expire", false: "expire"}[dryRun], cliout.Short(session.HashID(root.ID)), len(tree), now.Sub(time.Unix(newest, 0)).Round(time.Hour), sesskit.HumanBytes(size))
		if dryRun {
			continue
		}
		if !yes {
			return fmt.Errorf("refusing to delete without --yes")
		}
		if maxTrees > 0 && removed >= maxTrees {
			break
		}
		if maxTrees > 0 && time.Since(started) > 5*time.Second {
			break
		}
		deleter, ok := a.Sessions.(interface {
			DeleteTree(context.Context, []string) error
		})
		if !ok {
			return fmt.Errorf("session store does not support atomic tree deletion")
		}
		if err := deleter.DeleteTree(ctx, tree); err != nil {
			return err
		}
		removed++
	}
	if removed > 0 {
		if !dryRun {
			return sesskit.ReclaimStore(ctx, a.DB(), false, nil)
		}
	}
	return nil
}

var sessionsPurgeCmd = &cobra.Command{
	Use:   "purge <age>",
	Short: "Delete ALL sessions older than the given age",
	Long: `Delete every session whose CreatedAt is older than <age>.

Unlike "sessions gc" (which only removes empty/orphaned sessions), purge is
unconditional — use with care. Pair with --dry-run first. After deletion,
incremental stores reclaim large free lists automatically; use --no-reclaim to
skip incremental reclamation and the legacy NONE-store hint. Existing NONE
stores are not changed; unless --no-reclaim is used they report a qualifying
estimate and exact rush sessions compact command.

Supported age suffixes:
  s, sec       seconds        e.g. 30s
  min          minutes        e.g. 15min
  h            hours          e.g. 3h
  d            days           e.g. 3d
  w            weeks          e.g. 2w
  m, mo, mon   months (30d)   e.g. 1m
  y           years (365d)    e.g. 1y`,
	Example: `
rush sessions purge 1m --dry-run
rush sessions purge 3d
rush sessions purge 15min --yes
rush sessions purge 7d --matching 'garnet-sql-*' --yes
rush sessions purge 7d --yes --no-reclaim
  `,
	Args: cobra.ExactArgs(1),
}

// sessionsPurgeFlagsOnce registers the purge flags exactly once (moved from
// the root sessions.go once-block).
var sessionsPurgeFlagsOnce sync.Once

// NewSessionsPurgeCmd returns a fresh sessions purge command.
func NewSessionsPurgeCmd() *cobra.Command {
	sessionsPurgeFlagsOnce.Do(func() {
		sessionsPurgeCmd.Flags().Bool("dry-run", false, "Print what would be deleted without deleting")
		sessionsPurgeCmd.Flags().Bool("yes", false, "Skip the confirmation prompt")
		sessionsPurgeCmd.Flags().Bool("no-reclaim", false, "Skip incremental reclaim and legacy NONE-store hint")
		sessionsPurgeCmd.Flags().String("matching", "", "Only delete sessions whose ID matches this glob (e.g. 'garnet-sql-*')")
	})
	fresh := cmdkit.DeepFreshCmd(sessionsPurgeCmd)
	fresh.RunE = func(cmd *cobra.Command, args []string) error {
		return sessionsPurgeCmdRun(cmd, args, cmdkit.SetupApp)
	}
	return fresh
}

func sessionsPurgeCmdRun(cmd *cobra.Command, args []string, setup func(*cobra.Command) (*app.App, error)) error {
	dryRun, _ := cmd.Flags().GetBool("dry-run")
	yes, _ := cmd.Flags().GetBool("yes")
	matching, _ := cmd.Flags().GetString("matching")
	noReclaim, _ := cmd.Flags().GetBool("no-reclaim")

	age, err := parseAge(args[0])
	if err != nil {
		return err
	}

	// Validate the glob early so a typo doesn't cost a whole pass.
	if matching != "" {
		if _, err := filepath.Match(matching, "probe"); err != nil {
			return fmt.Errorf("--matching: invalid glob %q: %w", matching, err)
		}
	}

	a, err := setup(cmd)
	if err != nil {
		return err
	}
	defer a.Shutdown()

	sessions, err := a.Sessions.ListAll(cmd.Context())
	if err != nil {
		return fmt.Errorf("failed to list sessions: %w", err)
	}

	cutoff := time.Now().Add(-age)
	var victims []session.Session
	for _, s := range sessions {
		if !time.Unix(s.CreatedAt, 0).Before(cutoff) {
			continue
		}
		if matching != "" {
			ok, _ := filepath.Match(matching, s.ID)
			if !ok {
				continue
			}
		}
		victims = append(victims, s)
	}

	if len(victims) == 0 {
		fmt.Fprintln(os.Stderr, "(no sessions older than", args[0]+")")
		return nil
	}

	if !dryRun && !yes {
		fmt.Fprintf(os.Stderr, "About to delete %d session(s) older than %s. Re-run with --yes to confirm or --dry-run to preview.\n", len(victims), args[0])
		return nil
	}

	deleted := 0
	for _, s := range victims {
		action := "would delete"
		if !dryRun {
			action = "deleted"
		}
		fmt.Fprintf(os.Stderr, "%s session %s (%s) created %s\n",
			action, cliout.Short(session.HashID(s.ID)), cliout.Truncate(s.Title, 40),
			time.Unix(s.CreatedAt, 0).Format(time.RFC3339))

		if !dryRun {
			activity, activityErr := a.SessionActivity(cmd.Context(), s.ID)
			if activityErr != nil || sesskit.KindIsLive(activity.Verdict.Kind) || len(activity.Facts.Unreadable) > 0 {
				fmt.Fprintf(os.Stderr, "kept session %s: live-work state could not be verified\n", cliout.Short(session.HashID(s.ID)))
				continue
			}
			if reason := LiveOwnerProtection(cmd.Context(), a, s.ID); reason != "" {
				fmt.Fprintf(os.Stderr, "kept session %s (%s): %s\n", cliout.Short(session.HashID(s.ID)), cliout.Truncate(s.Title, 40), reason)
				continue
			}
			deleter, ok := a.Sessions.(interface {
				DeleteTree(context.Context, []string) error
			})
			if !ok {
				fmt.Fprintf(os.Stderr, "warning: session store cannot delete atomically: %s\n", s.ID)
				continue
			}
			if err := deleter.DeleteTree(cmd.Context(), []string{s.ID}); err != nil {
				fmt.Fprintf(os.Stderr, "warning: failed to delete %s: %v\n", s.ID, err)
				continue
			}
			deleted++
		}
	}

	prefix := "would delete"
	if !dryRun {
		prefix = "deleted"
	}
	fmt.Fprintf(os.Stderr, "%s %d session(s)\n", prefix, map[bool]int{true: len(victims), false: deleted}[dryRun])

	if !dryRun && deleted > 0 && !noReclaim {
		stats, err := dbconn.Stats(cmd.Context(), a.DB())
		if err != nil {
			return fmt.Errorf("read session store mode: %w", err)
		}
		shouldReclaim := dbconn.ShouldReclaim(stats) ||
			(stats.AutoVacuum == "NONE" && dbconn.ReclaimThresholdExceeded(stats))
		if !shouldReclaim {
			return nil
		}
		batchOffenders, batchErr := sesskit.ReclaimBatchLiveSessions(cmd.Context(), a, a.Config().Options.DataDirectory)
		if batchErr != nil {
			fmt.Fprintf(os.Stderr, "reclaim skipped: live or unknown batch work could not be verified (%v)\n", batchErr)
			return nil
		}
		if len(batchOffenders) > 0 {
			fmt.Fprintf(os.Stderr, "reclaim skipped: live or unknown batch work (%s)\n", strings.Join(batchOffenders, ", "))
			return nil
		}
		if err := sesskit.ReclaimLiveWorkRefusal(a.Config().Options.DataDirectory, reclaimOwnHostID(a)); err != nil {
			fmt.Fprintf(os.Stderr, "reclaim skipped: live work (%v)\n", err)
			return nil
		}
		if stats.AutoVacuum == "NONE" {
			// Setup resolved --cwd to an absolute path and changed into it; the working directory is the right target for a copied command.
			cwd, _ := os.Getwd()
			fmt.Fprintf(os.Stderr, "session store: %d free pages; estimated reclaim %s; run 'rush sessions compact --data-dir %q --cwd %q'\n", stats.FreelistCount, sesskit.HumanBytes(stats.FreeBytes), a.Config().Options.DataDirectory, cwd)
			return nil
		}
		if err := sesskit.ReclaimStore(cmd.Context(), a.DB(), false, func(format string, args ...any) { fmt.Fprintf(os.Stderr, format, args...) }); err != nil {
			if sesskit.IsCheckpointBusy(err) {
				fmt.Fprintln(os.Stderr, "free pages were released; the file shrinks at the next WAL checkpoint (a reader holds the WAL now)")
				return nil
			}
			return fmt.Errorf("reclaim session store: %w", err)
		}
	}

	return nil
}

// parseAge parses durations with extended suffixes: s/sec, min, h, d, w,
// m/mo/mon (=30d), y (=365d). Pure-Go time.ParseDuration treats "m" as
// minutes; we intentionally override that here because "1m" almost always
// means "1 month" in the session-lifetime context.
func parseAge(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, fmt.Errorf("empty duration")
	}

	i := 0
	for i < len(s) && (unicode.IsDigit(rune(s[i])) || s[i] == '.') {
		i++
	}
	if i == 0 {
		return 0, fmt.Errorf("invalid duration %q: missing number", s)
	}
	numStr, unit := s[:i], strings.ToLower(s[i:])

	var n float64
	if _, err := fmt.Sscanf(numStr, "%f", &n); err != nil {
		return 0, fmt.Errorf("invalid number in %q: %w", s, err)
	}

	var mult time.Duration
	switch unit {
	case "s", "sec":
		mult = time.Second
	case "min":
		mult = time.Minute
	case "h":
		mult = time.Hour
	case "d":
		mult = 24 * time.Hour
	case "w":
		mult = 7 * 24 * time.Hour
	case "m", "mo", "mon":
		mult = 30 * 24 * time.Hour
	case "y":
		mult = 365 * 24 * time.Hour
	case "":
		return 0, fmt.Errorf("invalid duration %q: missing unit (expected s/min/h/d/w/m/y)", s)
	default:
		return 0, fmt.Errorf("invalid duration %q: unknown unit %q", s, unit)
	}

	d := time.Duration(n * float64(mult))
	if d <= 0 {
		return 0, fmt.Errorf("duration must be positive, got %q", s)
	}
	return d, nil
}
