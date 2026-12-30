package projectctl

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/PHPCraftdream/rush/internal/app/projects"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/kit/sys/platform"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/sessions/sessobs"
	"github.com/spf13/cobra"
)

// purgeReadBudget bounds the preview of one store.
const purgeReadBudget = 10 * time.Second

// SelfCommand starts this rush again. Tests replace it: their binary takes no
// command line.
var SelfCommand = func(ctx context.Context, args ...string) (*exec.Cmd, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	return platform.Command(ctx, exe, args...), nil
}

func newPurgeCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "purge <age>",
		Short: "Delete old sessions of every registered project",
		Long: `Delete the sessions created longer than <age> ago in the data directories of all
registered projects. Without --yes it only counts them, read-only, and changes
nothing.

With --yes it runs "rush sessions purge <age> --yes" in each project that has
such sessions, one after another, so the same sessions are kept as there: those
in use and those with unfinished work. Opening a data directory this way also
updates it to this version of rush. A project that fails is reported and the
others go on; the exit code is then 1.

Ages: 30d, 12h, 2w, 6mo (see "rush sessions purge --help").`,
		Example: `
rush projects purge 90d
rush projects purge 90d --yes`,
		Args: cobra.ExactArgs(1),
		RunE: purgeRun,
	}
	cmd.Flags().Bool("yes", false, "Delete instead of counting")
	return cmd
}

// purgeStore is one data directory with sessions older than the age.
type purgeStore struct {
	project, dataDir string
	old              int
	err              error
}

func purgeRun(cmd *cobra.Command, args []string) error {
	age, err := config.ParseAutoPurgeDuration(args[0])
	if err != nil {
		return err
	}
	if age <= 0 {
		return fmt.Errorf("the age must be positive, got %q", args[0])
	}
	yes, _ := cmd.Flags().GetBool("yes")
	stores, err := storesWithOldSessions(cmd.Context(), time.Now().Add(-age))
	if err != nil {
		return err
	}
	w := cmd.OutOrStdout()
	total, failed := 0, 0
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "SESSIONS\tPROJECT")
	for _, s := range stores {
		if s.err != nil {
			failed++
			fmt.Fprintf(tw, "-\t%s [cannot be read: %v]\n", s.project, s.err)
			continue
		}
		total += s.old
		fmt.Fprintf(tw, "%d\t%s\n", s.old, s.project)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if failed > 0 {
		fmt.Fprintf(w, "Count incomplete: could not read %d project(s)\n", failed)
	}
	if !yes {
		hint := ""
		if total > 0 {
			hint = "; run with --yes to delete them, except those in use or with unfinished work"
		}
		_, err := fmt.Fprintf(w, "%d session(s) older than %s in %d project(s)%s\n", total, args[0], len(stores)-failed, hint)
		return err
	}
	for _, s := range stores {
		if s.err != nil {
			continue
		}
		if err := cmd.Context().Err(); err != nil {
			return err
		}
		fmt.Fprintf(w, "== %s\n", s.project)
		if err := purgeOne(cmd, s, args[0]); err != nil {
			failed++
			fmt.Fprintf(w, "failed: %v\n", err)
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d project(s) could not be purged", failed)
	}
	return nil
}

func purgeOne(cmd *cobra.Command, s purgeStore, age string) error {
	cwd := s.project
	if info, err := os.Stat(cwd); err != nil || !info.IsDir() {
		cwd = filepath.Dir(s.dataDir) // the project is gone, its data is not
	}
	child, err := SelfCommand(cmd.Context(), "sessions", "purge", age, "--yes", "--cwd", cwd, "--data-dir", s.dataDir)
	if err != nil {
		return err
	}
	child.Stdout, child.Stderr = cmd.OutOrStdout(), cmd.ErrOrStderr()
	child.Env = append(child.Environ(), cmdkit.ProjectsPurgeChildEnv+"=1")
	return child.Run()
}

// storesWithOldSessions reads every existing data directory once, read-only, and
// returns those with sessions created before cutoff or not readable, by project.
func storesWithOldSessions(ctx context.Context, cutoff time.Time) ([]purgeStore, error) {
	items, err := projects.List()
	if err != nil {
		return nil, err
	}
	latest := map[string]projects.Project{}
	for _, p := range items {
		if p.DataDir == "" {
			continue
		}
		key := canonical(p.DataDir)
		if prior, ok := latest[key]; !ok || p.LastAccessed.After(prior.LastAccessed) {
			latest[key] = p
		}
	}
	var mu sync.Mutex
	var out []purgeStore
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	for _, p := range latest {
		sem <- struct{}{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			s := purgeStore{project: p.Path, dataDir: p.DataDir}
			s.old, s.err = countOldSessions(ctx, p.DataDir, cutoff)
			if errors.Is(s.err, sessobs.ErrStoreMissing) || s.err == nil && s.old == 0 {
				return
			}
			mu.Lock()
			out = append(out, s)
			mu.Unlock()
		}()
	}
	wg.Wait()
	sort.Slice(out, func(i, j int) bool { return out[i].project < out[j].project })
	return out, ctx.Err()
}

func countOldSessions(ctx context.Context, dataDir string, cutoff time.Time) (old int, err error) {
	info, err := os.Stat(dataDir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if !info.IsDir() {
		return 0, fmt.Errorf("data directory %q is not a directory", dataDir)
	}

	ctx, cancel := context.WithTimeout(ctx, purgeReadBudget)
	defer cancel()
	err = sessobs.Read(ctx, dataDir, func(obs *sessobs.Observer) error {
		old = 0 // Read may run this again
		sessions, err := obs.App.Sessions.ListAll(ctx)
		if err != nil {
			return err
		}
		for _, s := range sessions {
			if time.Unix(s.CreatedAt, 0).Before(cutoff) {
				old++
			}
		}
		return nil
	})
	return old, err
}
