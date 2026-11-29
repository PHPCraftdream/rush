package sesslocks

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/PHPCraftdream/rush/internal/app"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit"
	cliout "github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit/out"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/sessions/sesskit"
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
			if err := a.Sessions.Delete(cmd.Context(), s.ID); err != nil {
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
