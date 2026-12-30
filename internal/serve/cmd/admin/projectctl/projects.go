package projectctl

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/PHPCraftdream/rush/internal/app/projects"
	"github.com/PHPCraftdream/rush/internal/config/domains/datadir"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/sessions/sesskit"
	"github.com/PHPCraftdream/rush/internal/store/db/storepath"
	"github.com/spf13/cobra"
)

type listedProject struct {
	Path         string    `json:"path"`
	DataDir      string    `json:"data_dir"`
	LastAccessed time.Time `json:"last_accessed"`
	Exists       bool      `json:"exists"`
}

// NewProjectsCmd builds project inventory and maintenance commands.
func NewProjectsCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "projects", Args: cobra.NoArgs, Short: "List registered projects", Long: "List registered projects. Disk inspection does not follow symlinks or junctions; du excludes nested registered roots."}
	cmd.Flags().Bool("all", false, "Include projects whose data directory is missing")
	cmd.Flags().Bool("json", false, "Output as JSON")
	cmd.RunE = func(cmd *cobra.Command, _ []string) error { return list(cmd) }
	cmd.AddCommand(&cobra.Command{Use: "relink <old-root> <new-root>", Short: "Reconnect a moved project to its existing user-folder store", Args: cobra.ExactArgs(2), RunE: func(_ *cobra.Command, args []string) error { return datadir.RelinkProject(args[0], args[1]) }})
	ls := &cobra.Command{Use: "ls", Short: "List registered projects", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error { return list(cmd) }}
	ls.Flags().Bool("all", false, "Include projects whose data directory is missing")
	ls.Flags().Bool("json", false, "Output as JSON")
	cmd.AddCommand(ls)
	du := &cobra.Command{Use: "du", Short: "Show project data usage", Long: "Stat files without opening databases. Registered nested data roots are excluded from parent totals.", Args: cobra.NoArgs, RunE: duRun}
	du.Flags().Bool("json", false, "Output as JSON")
	du.Flags().Int("limit", 0, "Maximum displayed rows (0 means all)")
	cmd.AddCommand(du)
	prune := &cobra.Command{Use: "prune", Short: "Remove confirmed missing project registrations", Long: "Preview candidates; --yes removes only registrations whose project and data paths are confirmed missing on accessible volumes.", Args: cobra.NoArgs, RunE: pruneRun}
	prune.Flags().Bool("yes", false, "Remove confirmed missing registrations")
	cmd.AddCommand(prune, newPurgeCmd(), newStoreCmd())
	return cmd
}

func list(cmd *cobra.Command) error {
	all, _ := cmd.Flags().GetBool("all")
	jsonOut, _ := cmd.Flags().GetBool("json")
	items, err := projects.List()
	if err != nil {
		return err
	}
	cache := make(map[string]bool)
	rows := make([]listedProject, 0, len(items))
	hidden := 0
	for _, p := range items {
		key := canonical(p.DataDir)
		exists, ok := cache[key]
		if !ok {
			exists = false
			if p.DataDir != "" {
				if info, statErr := os.Stat(p.DataDir); statErr == nil && info.IsDir() {
					exists = true
				}
			}
			cache[key] = exists
		}
		if !exists {
			hidden++
		}
		if exists || all || jsonOut {
			rows = append(rows, listedProject{Path: p.Path, DataDir: p.DataDir, LastAccessed: p.LastAccessed, Exists: exists})
		}
	}
	if jsonOut {
		if err := json.NewEncoder(cmd.OutOrStdout()).Encode(struct {
			Projects []listedProject `json:"projects"`
		}{rows}); err != nil {
			return err
		}
		return nil
	}
	w := cmd.OutOrStdout()
	for _, p := range rows {
		if _, err = fmt.Fprintf(w, "%s\t%s\t%s\n", p.Path, p.DataDir, p.LastAccessed.Format(time.RFC3339)); err != nil {
			return err
		}
	}
	if len(items) == 0 {
		if _, err = fmt.Fprintln(w, "No projects tracked yet."); err != nil {
			return err
		}
	}
	if !all && hidden > 0 {
		_, err = fmt.Fprintf(w, "%d project(s) hidden (data directory missing); use --all to include them.\n", hidden)
		if err != nil {
			return err
		}
	}
	return nil
}

func canonical(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = filepath.Clean(path)
	}
	abs = filepath.Clean(abs)
	if runtime.GOOS == "windows" {
		abs = strings.ToLower(abs)
	}
	return abs
}

type usage struct {
	Path     string    `json:"path"`
	DataDir  string    `json:"data_dir"`
	Shared   int       `json:"shared"`
	LastUsed time.Time `json:"last_used"`
	Trees    int       `json:"trees"`
	Bytes    int64     `json:"bytes"`
	Sessions int64     `json:"sessions"`
	Logs     int64     `json:"logs"`
	Rest     int64     `json:"rest"`
	Total    int64     `json:"total"`
	Note     string    `json:"note,omitempty"`
}
type duReport struct {
	Rows  []usage `json:"rows"`
	Total int64   `json:"total"`
}

func duRun(cmd *cobra.Command, _ []string) error {
	items, err := projects.List()
	if err != nil {
		return err
	}
	jsonOut, _ := cmd.Flags().GetBool("json")
	limit, _ := cmd.Flags().GetInt("limit")
	// One walk per unique data root; projects sharing a root receive one shared result.
	groups := make(map[string][]projects.Project)
	for _, p := range items {
		key := canonical(p.DataDir)
		groups[key] = append(groups[key], p)
	}
	keys := make([]string, 0, len(groups))
	for key := range groups {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	results := make([]usage, len(keys))
	next := 0
	var mu sync.Mutex
	workers := runtime.GOMAXPROCS(0)
	if workers > 4 {
		workers = 4
	}
	if workers > len(keys) {
		workers = len(keys)
	}
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				mu.Lock()
				if next >= len(keys) {
					mu.Unlock()
					return
				}
				idx := next
				next++
				mu.Unlock()
				g := groups[keys[idx]]
				if g[0].DataDir == "" {
					continue
				}
				if info, statErr := os.Stat(g[0].DataDir); os.IsNotExist(statErr) || statErr == nil && !info.IsDir() {
					continue
				} else if statErr != nil {
					results[idx] = usage{Path: g[0].Path, DataDir: g[0].DataDir, Shared: len(g), LastUsed: g[0].LastAccessed, Note: "data directory unreadable: " + statErr.Error()}
					continue
				}
				u := measure(g[0], groups)
				u.Shared = len(g)
				for _, p := range g {
					if p.LastAccessed.After(u.LastUsed) {
						u.LastUsed = p.LastAccessed
						u.Path = p.Path
					}
				}
				u.DataDir = g[0].DataDir
				results[idx] = u
			}
		}()
	}
	wg.Wait()
	results = compactUsage(results)
	sort.Slice(results, func(i, j int) bool { return results[i].Total > results[j].Total })
	report := duReport{Rows: results}
	for _, r := range results {
		report.Total += r.Total
	}
	shown := results
	if limit > 0 && len(shown) > limit {
		shown = shown[:limit]
	}
	if jsonOut {
		return json.NewEncoder(cmd.OutOrStdout()).Encode(duReport{Rows: shown, Total: report.Total})
	}
	tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "SIZE\tSESSIONS\tLOGS\tOTHER\tTREES\tLAST USED\tPROJECT")
	for _, r := range shown {
		name := r.Path
		if r.Shared > 1 {
			name += fmt.Sprintf(" (+%d sharing the directory)", r.Shared-1)
		}
		if r.Note != "" {
			name += " [" + r.Note + "]"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%s\t%s\n", sesskit.HumanBytes(r.Total), sesskit.HumanBytes(r.Sessions),
			sesskit.HumanBytes(r.Logs), sesskit.HumanBytes(r.Rest), r.Trees, r.LastUsed.Local().Format("2006-01-02 15:04"), name)
	}
	fmt.Fprintf(tw, "%s\ttotal of %d data directories\n", sesskit.HumanBytes(report.Total), len(results))
	return tw.Flush()
}

func compactUsage(rows []usage) []usage {
	out := rows[:0]
	for _, row := range rows {
		if row.DataDir != "" {
			out = append(out, row)
		}
	}
	return out
}

func measure(p projects.Project, groups map[string][]projects.Project) usage {
	u := usage{Path: p.Path, DataDir: p.DataDir, LastUsed: p.LastAccessed}
	treeIDs := make(map[string]struct{})
	visit := func(path string, d fs.DirEntry, e error) error {
		if e != nil {
			u.Note = "some entries unreadable"
			return nil
		}
		if d.IsDir() {
			if _, ok := groups[canonical(path)]; ok {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, e := d.Info()
		if e != nil {
			u.Note = "some entries unreadable"
			return nil
		}
		n := info.Size()
		base := filepath.Base(path)
		rel, _ := filepath.Rel(p.DataDir, path)
		parts := strings.Split(rel, string(os.PathSeparator))
		if len(parts) == 3 && strings.EqualFold(parts[0], "trees") && isPrimaryStore(base) {
			treeIDs[parts[1]] = struct{}{}
		}
		if len(parts) >= 1 && strings.EqualFold(parts[0], "trees") || len(parts) == 1 && isStoreFile(base) {
			u.Sessions += n
		} else if len(parts) >= 2 && strings.EqualFold(parts[0], "logs") {
			u.Logs += n
		} else {
			u.Rest += n
		}
		return nil
	}
	// The root itself may be a link or a junction; those inside it are not followed.
	entries, err := os.ReadDir(p.DataDir)
	if err != nil {
		u.Note = "data directory unreadable: " + err.Error()
	}
	for _, entry := range entries {
		_ = filepath.WalkDir(filepath.Join(p.DataDir, entry.Name()), visit)
	}
	u.Trees = len(treeIDs)
	u.Total = u.Sessions + u.Logs + u.Rest
	u.Bytes = u.Total
	return u
}

func isStoreFile(name string) bool {
	lower := strings.ToLower(name)
	for _, base := range []string{strings.ToLower(storepath.ActiveFilename), strings.ToLower(storepath.LegacyFilename)} {
		if lower == base || lower == base+"-wal" || lower == base+"-shm" {
			return true
		}
	}
	for _, name := range []string{"tree.db", "tree_registry.db"} {
		base := strings.ToLower(name)
		if lower == base || lower == base+"-wal" || lower == base+"-shm" {
			return true
		}
	}
	return false
}

func isPrimaryStore(name string) bool {
	return strings.EqualFold(name, storepath.ActiveFilename) || strings.EqualFold(name, storepath.LegacyFilename) || strings.EqualFold(name, "tree.db") || strings.EqualFold(name, "tree_registry.db")
}

func pruneRun(cmd *cobra.Command, _ []string) error {
	items, err := projects.List()
	if err != nil {
		return err
	}
	yes, _ := cmd.Flags().GetBool("yes")
	gone, verb := []projects.Project{}, "would remove"
	if yes {
		verb = "removed"
		if gone, err = projects.PruneMissing(); err != nil {
			return err
		}
	} else {
		for _, p := range items {
			if projects.ConfirmedMissing(p) {
				gone = append(gone, p)
			}
		}
	}
	w := cmd.OutOrStdout()
	for _, p := range gone {
		if _, err = fmt.Fprintf(w, "%s\t%s\n", verb, p.Path); err != nil {
			return err
		}
	}
	hint := ""
	if !yes && len(gone) > 0 {
		hint = "; run with --yes to remove them"
	}
	_, err = fmt.Fprintf(w, "%s %d of %d registrations%s\n", verb, len(gone), len(items), hint)
	return err
}
