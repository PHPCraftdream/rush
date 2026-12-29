package sessscan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/PHPCraftdream/rush/internal/app/projects"
	"github.com/PHPCraftdream/rush/internal/config/domains/datadir"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit"
	runwtree "github.com/PHPCraftdream/rush/internal/serve/cmd/run/wtree"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/sessions/sesskit"
	"github.com/PHPCraftdream/rush/internal/serve/cmd/sessions/sessobs"
	"github.com/PHPCraftdream/rush/internal/session/heartbeat"
	coresession "github.com/PHPCraftdream/rush/internal/session/service"
	sessionfacts "github.com/PHPCraftdream/rush/internal/session/state/sessionfacts"
	"github.com/PHPCraftdream/rush/internal/store/treestore"
	"github.com/spf13/cobra"
)

// --- Cross-store listing (--all-stores / --store / --all-projects) ---
//
// One table spans every store the datadir discovery helper names. Every
// store is opened ONLY through the strictly read-only observer
// (sessobs.Read: mode=ro + PRAGMA query_only, no writer-init, no lock
// acquire, no migration); a store that cannot be read becomes an
// "unreadable" row and never aborts the command.

// crossStoreOpenBudget bounds each store's open+read so one hung store
// cannot hang the listing.
const crossStoreOpenBudget = 3 * time.Second

// crossStoreActivityBudget bounds the separate liveness read of one store.
const crossStoreActivityBudget = 10 * time.Second

// crossStoreRow is one output row of the cross-store table / NDJSON stream.
type crossStoreRow struct {
	session      string
	worktree     string
	branch       string
	state        string
	lastActivity int64
	store        string
	project      string
}

type projectStore struct {
	path, name, root string
	lastAccessed     time.Time
}

// runAllProjectsList reads distinct registered directories read-only.
func runAllProjectsList(cmd *cobra.Command, asJSON bool, since time.Duration, states []string) error {
	if err := validateCrossStoreStates(states); err != nil {
		return err
	}
	registered, err := projects.List()
	if err != nil {
		return fmt.Errorf("failed to list projects: %w", err)
	}
	byPath := map[string]projectStore{}
	for _, project := range registered {
		path, err := filepath.Abs(project.DataDir)
		if err != nil || project.DataDir == "" {
			continue
		}
		root, rootErr := filepath.Abs(project.Path)
		if rootErr != nil {
			root = project.Path
		}
		key := filepath.Clean(path)
		if runtime.GOOS == "windows" {
			key = strings.ToLower(key)
		}
		prior, ok := byPath[key]
		if !ok || project.LastAccessed.After(prior.lastAccessed) || (project.LastAccessed.Equal(prior.lastAccessed) && project.Path < prior.name) {
			byPath[key] = projectStore{path: filepath.Clean(path), name: project.Path, root: root, lastAccessed: project.LastAccessed}
		}
	}
	stores := make([]projectStore, 0, len(byPath))
	for _, store := range byPath {
		stores = append(stores, store)
	}
	sort.Slice(stores, func(i, j int) bool { return stores[i].path < stores[j].path })
	beats, now := crossStoreHeartbeats(), time.Now()
	rows := make([][]crossStoreRow, len(stores))
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for i, store := range stores {
		sem <- struct{}{}
		wg.Add(1)
		go func(i int, store projectStore) {
			defer wg.Done()
			defer func() { <-sem }()
			info, statErr := os.Stat(store.path)
			if os.IsNotExist(statErr) || (statErr == nil && !info.IsDir()) {
				rows[i] = nil
				return
			}
			if statErr != nil {
				label := store.path
				rows[i] = []crossStoreRow{{state: "unreadable: " + statErr.Error(), store: label, project: store.name}}
				return
			}
			root := store.root
			cand := datadir.StoreCandidate{Path: store.path, Label: store.path}
			got := crossStoreRowsForStore(cmd.Context(), root, cand, nil, beats, now, since)
			for j := range got {
				got[j].project = store.name
			}
			rows[i] = got
		}(i, store)
	}
	wg.Wait()
	flat := make([]crossStoreRow, 0, len(rows))
	for _, group := range rows {
		flat = append(flat, group...)
	}
	sortCrossStoreRows(flat)
	if len(states) > 0 {
		flat = filterCrossStoreRowsByState(flat, states)
	}
	return renderCrossStoreRows(flat, now, asJSON, true)
}

func crossStoreListItemFor(r crossStoreRow, now time.Time, withProject bool) crossStoreListItem {
	item := crossStoreListItem{Session: r.session, Worktree: r.worktree, Branch: r.branch, State: r.state, LastActivity: r.lastActivity, ElapsedSeconds: int64(now.Sub(time.Unix(r.lastActivity, 0)).Seconds()), Store: r.store}
	if withProject {
		item.Project = r.project
	}
	return item
}

func renderCrossStoreRows(rows []crossStoreRow, now time.Time, asJSON, withProject bool) error {
	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		for _, r := range rows {
			if err := enc.Encode(crossStoreListItemFor(r, now, withProject)); err != nil {
				return err
			}
		}
		return nil
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	if withProject {
		fmt.Fprintln(tw, "SESSION\tPROJECT\tWORKTREE\tBRANCH\tSTATE\tLAST ACTIVITY\tELAPSED\tSTORE")
	} else {
		fmt.Fprintln(tw, "SESSION\tWORKTREE\tBRANCH\tSTATE\tLAST ACTIVITY\tELAPSED\tSTORE")
	}
	for _, r := range rows {
		elapsed := now.Sub(time.Unix(r.lastActivity, 0)).Truncate(time.Second)
		if withProject {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", r.session, r.project, statusOrDash(r.worktree), statusOrDash(r.branch), r.state, time.Unix(r.lastActivity, 0).Format("2006-01-02 15:04"), elapsed, r.store)
		} else {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", r.session, statusOrDash(r.worktree), statusOrDash(r.branch), r.state, time.Unix(r.lastActivity, 0).Format("2006-01-02 15:04"), elapsed, r.store)
		}
	}
	return tw.Flush()
}

// runCrossStoreList implements the --all-stores / --store path.
func runCrossStoreList(cmd *cobra.Command, asJSON bool, since time.Duration, states, storeOverrides []string) error {
	if err := validateCrossStoreStates(states); err != nil {
		return err
	}
	ctx := cmd.Context()
	cwd, err := cmdkit.ResolveCwd(cmd)
	if err != nil {
		return err
	}
	selected, err := sessobs.ResolveDataDirFrom(cwd, cmd)
	if err != nil {
		return err
	}
	mainRoot, mainErr := runwtree.MainCheckoutRoot(ctx, cwd)
	if mainErr != nil {
		// Outside a git repository there is no main checkout: discovery
		// degrades to cwd (agent-dbs and --store still work there).
		mainRoot = cwd
	}

	worktrees := sessobs.WorktreeRefsForDiscovery(ctx, mainRoot)
	cands, err := datadir.DiscoverStoreCandidates(mainRoot, selected, worktrees, storeOverrides)
	if err != nil {
		return fmt.Errorf("failed to discover stores: %w", err)
	}

	beats := crossStoreHeartbeats()
	now := time.Now()
	rows := make([]crossStoreRow, 0, len(cands))
	for _, cand := range cands {
		rows = append(rows, crossStoreRowsForStore(ctx, mainRoot, cand, worktrees, beats, now, since)...)
	}

	// Newest first; the session id breaks ties deterministically.
	sortCrossStoreRows(rows)
	if len(states) > 0 {
		rows = filterCrossStoreRowsByState(rows, states)
	}
	return renderCrossStoreRows(rows, now, asJSON, false)
}

// crossStoreHeartbeats indexes the global heartbeat snapshots by session
// id. A read failure degrades to no heartbeat evidence (lock liveness
// still applies); this scan never acquires anything.
func crossStoreHeartbeats() map[string]heartbeat.Entry {
	entries, err := heartbeat.ReadAll()
	if err != nil {
		return nil
	}
	m := make(map[string]heartbeat.Entry, len(entries))
	for _, e := range entries {
		if e.Session != "" {
			m[e.Session] = e
		}
	}
	return m
}

// crossStoreRowsForStore reads one store read-only and returns its rows.
// An unreadable store yields exactly one row naming the reason, with
// absolute paths folded into the store's relative label. A discovered
// directory with no session store file yields no rows: it holds no
// sessions and is not an error.
func crossStoreRowsForStore(ctx context.Context, mainRoot string, cand datadir.StoreCandidate, worktrees []datadir.WorktreeRef, beats map[string]heartbeat.Entry, now time.Time, since time.Duration) []crossStoreRow {
	storeCell := cand.Label
	if rel, err := filepath.Rel(mainRoot, cand.Path); err == nil && !strings.HasPrefix(rel, "..") {
		storeCell = filepath.ToSlash(rel)
	}

	openCtx, cancel := context.WithTimeout(ctx, crossStoreOpenBudget)
	defer cancel()
	var rows []crossStoreRow
	err := sessobs.Read(openCtx, cand.Path, func(obs *sessobs.Observer) error {
		rows = crossStoreRowsObserved(ctx, openCtx, obs, storeCell, cand, worktrees, beats, now, since)
		return nil
	})
	if err != nil {
		if errors.Is(err, sessobs.ErrStoreMissing) {
			return nil
		}
		reason := strings.ReplaceAll(err.Error(), cand.Path, storeCell)
		return []crossStoreRow{{
			state: "unreadable: " + reason,
			store: storeCell,
		}}
	}
	return rows
}

// crossStoreRowsObserved builds the rows of one opened store.
func crossStoreRowsObserved(ctx, openCtx context.Context, obs *sessobs.Observer, storeCell string, cand datadir.StoreCandidate, worktrees []datadir.WorktreeRef, beats map[string]heartbeat.Entry, now time.Time, since time.Duration) []crossStoreRow {
	// Trees that cannot be read get one row; the other sessions are still listed.
	var rows []crossStoreRow
	sessions, err := obs.App.Sessions.List(openCtx)
	if err != nil {
		rows = []crossStoreRow{{
			state: "unreadable: session list failed: " + strings.ReplaceAll(err.Error(), cand.Path, storeCell),
			store: storeCell,
		}}
		if !treestore.IsUnreadable(err) {
			return rows
		}
	}

	var cutoff int64
	if since > 0 {
		cutoff = now.Add(-since).Unix()
	}
	visible := make([]coresession.Session, 0, len(sessions))
	ids := make([]string, 0, len(sessions))
	for _, s := range sessions {
		// Top-level rows only, same as the single-store listing.
		if s.ParentSessionID != "" {
			continue
		}
		if cutoff > 0 && s.UpdatedAt < cutoff {
			continue
		}
		visible = append(visible, s)
		ids = append(ids, s.ID)
	}
	// The same activity reader `sessions status` uses: lock, run-driver
	// markers, batch work, wake schedules and the shared classifier.
	// It gets its own budget: a slow open must not turn a store whose
	// sessions were already read into an unreadable one.
	actCtx, cancelAct := context.WithTimeout(ctx, crossStoreActivityBudget)
	defer cancelAct()
	activities, err := obs.App.SessionActivityBatch(actCtx, ids)
	if err != nil {
		return []crossStoreRow{{
			state: "unreadable: session activity failed: " + strings.ReplaceAll(err.Error(), cand.Path, storeCell),
			store: storeCell,
		}}
	}
	rows = slices.Grow(rows, len(visible))
	for _, s := range visible {
		worktree, branch := crossStoreRowWorktree(s, cand, worktrees)
		rows = append(rows, crossStoreRow{
			session:      s.ID,
			worktree:     worktree,
			branch:       branch,
			state:        crossStoreState(activities.ByID[s.ID].Verdict, s, beats, now),
			lastActivity: s.UpdatedAt,
			store:        storeCell,
		})
	}
	return rows
}

// crossStoreRowWorktree resolves the WORKTREE/BRANCH cells from the
// worktree the run recorded on the session row, not from the store
// directory name (an isolated store is named by the session id).
func crossStoreRowWorktree(s coresession.Session, cand datadir.StoreCandidate, worktrees []datadir.WorktreeRef) (string, string) {
	if s.WorkspaceRoot != "" {
		for _, wt := range worktrees {
			if wt.Path == "" || !datadir.SameDir(wt.Path, s.WorkspaceRoot) {
				continue
			}
			slug := wt.Slug
			if slug == "" {
				slug = cand.Worktree
			}
			branch := s.GitBranch
			if branch == "" {
				branch = wt.Branch
			}
			return slug, branch
		}
		// No git worktree ref (probe failed): a worktree-scoped store
		// still names the recorded checkout, never the store dir.
		if cand.Worktree != "" {
			branch := s.GitBranch
			if branch == "" {
				branch = cand.Branch
			}
			return filepath.Base(filepath.Clean(s.WorkspaceRoot)), branch
		}
	}
	return cand.Worktree, cand.Branch
}

// crossStoreState classifies one session from the same activity verdict
// `sessions status` reads:
//   - "waiting" only on a live heartbeat entry carrying a future provider
//     rate-limit deadline (the reliable signal; it outranks running for a
//     live process currently rate-limit-waiting);
//   - "running" when the shared classifier reports live work (a held
//     session lock, a live `rush run` driver marker or running batch work;
//     an open wake schedule alone runs nothing);
//   - "finished (driver died)" when that work is held only by a provably dead
//     driver;
//   - "unreadable: <facts>" when liveness facts could not be read and nothing
//     else proves live work;
//   - "finished" otherwise, with the recorded exit reason as a suffix.
func crossStoreState(v sessionfacts.ActivityVerdict, s coresession.Session, beats map[string]heartbeat.Entry, now time.Time) string {
	if e, ok := beats[s.ID]; ok && e.Alive && crossStoreRateLimitedUntilFuture(e, now) {
		return "waiting"
	}
	if sesskit.KindIsLive(v.Kind) && !crossStoreNoWorkProven(v) {
		// Work left by a killed driver stays open on paper; nothing runs it.
		if v.DriverDead {
			return "finished (driver died)"
		}
		return "running"
	}
	// Facts that were not read prove neither running nor finished.
	if len(v.Unreadable) > 0 && !v.DriverDead {
		if beats[s.ID].Alive {
			return "running"
		}
		return "unreadable: " + strings.Join(v.Unreadable, ", ")
	}
	if s.EndedReason != "" {
		return "finished (exit " + s.EndedReason + ")"
	}
	return "finished"
}

// crossStoreNoWorkProven reports a "live" verdict without a driver that rests
// only on an open wake schedule (a plan, not a process) or on unread facts.
func crossStoreNoWorkProven(v sessionfacts.ActivityVerdict) bool {
	if v.Kind != sessionfacts.ActivityBetweenTurns || v.PID != 0 || v.DriverDead || len(v.WaitingOn) == 0 {
		return false
	}
	for _, w := range v.WaitingOn {
		if w != sessionfacts.WaitSchedule && w != sessionfacts.WaitUnknown {
			return false
		}
	}
	return true
}

// crossStoreRateLimitedUntilFuture reports whether the entry's
// rate_limited_until is a parseable timestamp still in the future.
func crossStoreRateLimitedUntilFuture(e heartbeat.Entry, now time.Time) bool {
	if e.RateLimitedUntil == "" {
		return false
	}
	t, err := time.Parse(time.RFC3339, e.RateLimitedUntil)
	return err == nil && t.After(now)
}

// crossStoreAllowedStates are the classified states --state accepts.
var crossStoreAllowedStates = []string{"running", "waiting", "finished", "unreadable"}

// validateCrossStoreStates rejects any --state token outside the
// documented vocabulary, naming the allowed states.
func validateCrossStoreStates(states []string) error {
	for _, st := range states {
		ok := false
		for _, allowed := range crossStoreAllowedStates {
			if st == allowed {
				ok = true
				break
			}
		}
		if !ok {
			return fmt.Errorf("invalid --state %q: allowed states are %s",
				st, strings.Join(crossStoreAllowedStates, ", "))
		}
	}
	return nil
}

// filterCrossStoreRowsByState keeps rows whose classified state starts
// with any requested state token (so "finished" also matches
// "finished (exit done)").
func filterCrossStoreRowsByState(rows []crossStoreRow, states []string) []crossStoreRow {
	out := rows[:0]
	for _, r := range rows {
		for _, want := range states {
			if strings.HasPrefix(r.state, want) {
				out = append(out, r)
				break
			}
		}
	}
	return out
}

func sortCrossStoreRows(rows []crossStoreRow) {
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].lastActivity != rows[j].lastActivity {
			return rows[i].lastActivity > rows[j].lastActivity
		}
		if rows[i].session != rows[j].session {
			return rows[i].session < rows[j].session
		}
		return rows[i].project < rows[j].project
	})
}

// crossStoreListItem is the wire-stable NDJSON shape of the cross-store
// listing: fields session, worktree, branch, state, last_activity,
// elapsed_seconds, store, and project with --all-projects only.
type crossStoreListItem struct {
	Session        string `json:"session"`
	Worktree       string `json:"worktree"`
	Branch         string `json:"branch"`
	State          string `json:"state"`
	LastActivity   int64  `json:"last_activity"`
	ElapsedSeconds int64  `json:"elapsed_seconds"`
	Store          string `json:"store"`
	Project        string `json:"project,omitempty"`
}
