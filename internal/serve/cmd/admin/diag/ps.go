// `rush ps`: the operator's view of the global heartbeat directory — which
// process, in which folder, in which session is using which model right now.
package diag

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	cliproc "github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit/proc"

	"github.com/PHPCraftdream/rush/internal/serve/cmd/cli/cmdkit"
	"github.com/PHPCraftdream/rush/internal/session/heartbeat"
	"github.com/spf13/cobra"
)

const (
	// psWatchInterval is the --watch redraw period.
	psWatchInterval = 2 * time.Second
	// psClearScreen is a plain ANSI home+clear (no TUI dependency).
	psClearScreen = "\x1b[H\x1b[2J\x1b[3J"
)

// psRefreshTimeout leaves the render and the write their share of
// psFrameBudget. A cold disk needs more than a second for a large directory.
var psRefreshTimeout = 2 * time.Second

// psFrameBudget is the shared end-to-end deadline for one refresh: source
// collection within psRefreshTimeout, then the off-caller render under the
// render cutoff (never past the deadline minus psWriteReserve), then the
// write against this same absolute deadline.
var psFrameBudget = 3 * time.Second

var psWriteTimeout = 2 * time.Second

// psWriteReserve is the output time kept back from the shared frame
// deadline before the render cutoff.
var psWriteReserve = 250 * time.Millisecond

// psRenderTimeout bounds one frame render; on expiry a bounded partial
// fallback (text, or a valid JSON document for --json) is emitted instead.
var psRenderTimeout = 750 * time.Millisecond

const psMaxRows = 256

// psBuildFunc is a variable so a test can hold frame construction.
var psBuildFunc = psBuildFrame

var psScanFunc = heartbeat.ScanForPS

var psCmd = &cobra.Command{
	Use:   "ps",
	Args:  cobra.NoArgs,
	Short: "Show which rush processes are using which models right now (heartbeat rows only)",
	Long: `Read the global heartbeat directory and print one row per rush
process: its state, the model it used last (plus +N for others), the roles
that drove it, its session, launch dir, pid, and request/token/cost totals.
Includes hidden consumers (title/summary/keepalive/fetch/ping), with an
indented per-purpose split under each row that used more than one purpose.

Rows show STALE-MODEL when a live process uses a model no current slot
(smart/fast/worker/reviewer) points to, with the cause: slot@start (the
slot changed after this process started), per-call (call-site source), or
session-override.

By default only live rows are shown, plus rows that stopped within the
last 10 minutes; --all also shows stopped and stale rows. Snapshots are
read newest first; without --all, old snapshots of ended processes are not
read, only counted. --json emits entries, a per-model summary, and the
current slots. --watch redraws every 2 seconds until Ctrl+C.

This command reads only the global heartbeat directory and the global
settings file; it never opens the sessions DB or requires a workspace.

SCOPE: what is listed here is the process-heartbeat rows of the global
heartbeat directory. For a cross-store session listing use
"rush sessions list --all-stores".`,
	Example: `
rush ps                    # live processes and their models
rush ps --all              # include stopped and stale rows
rush ps --model glm        # only rows touching a model matching "glm"
rush ps --json             # machine-readable: entries, summary, slots
rush ps --watch            # redraw every 2s until Ctrl+C
  `,
	RunE: psRunE,
}

// psHeartbeatDir resolves the global heartbeat directory: RUSH_HEARTBEAT_DIR
// wins, else the heartbeat/ folder next to the global settings file.
func psHeartbeatDir() string {
	return heartbeatDefaultDir()
}

func psRunE(cmd *cobra.Command, _ []string) error {
	watch, _ := cmd.Flags().GetBool("watch")
	asJSON, _ := cmd.Flags().GetBool("json")
	modelFilter, _ := cmd.Flags().GetString("model")
	showAll, _ := cmd.Flags().GetBool("all")
	if watch && asJSON {
		return errors.New("--watch cannot be combined with --json")
	}
	ctx := cmd.Context()
	w := cmd.OutOrStdout()
	hb := newPsSource(psScanSource(showAll, modelFilter))
	sl := newPsSource(psSlotsSource())
	r := newPsRenderer()
	refresh := func(clear bool) error {
		return psRefresh(ctx, w, hb, sl, showAll, modelFilter, asJSON, clear, r)
	}
	if !watch {
		return refresh(false)
	}
	return psWatchFrames(ctx, func() error { return refresh(true) })
}

// psRefresh runs one bounded end-to-end refresh against a single absolute
// deadline: source collection within psRefreshTimeout, then a build+render
// closure off the caller under the render cutoff (never past the deadline
// minus psWriteReserve), then the write against the same deadline. An
// overrun or gate-busy render falls back to a short valid frame that
// reports what it held back; no stage resets the clock.
func psRefresh(ctx context.Context, w io.Writer, hb, sl *psSource, showAll bool, modelFilter string, asJSON bool, clear bool, r *psRenderer) error {
	fctx, cancel := context.WithTimeout(ctx, psFrameBudget)
	defer cancel()
	deadline, _ := fctx.Deadline()
	hbOut, slOut := psLoadSources(fctx, hb, sl)
	if fctx.Err() != nil {
		return fctx.Err()
	}
	out, err := r.render(fctx, hbOut, slOut, showAll, modelFilter, asJSON, deadline)
	if err != nil {
		return err
	}
	if clear {
		out = psClearScreen + out
	}
	return psWriteOut(fctx, w, out)
}

// psLoadSources collects the heartbeat and slot results under one bounded
// wait window: a stalled source degrades to a warning and skip reason
// while a healthy one contributes normally. Slots are a single bounded
// read, so they are awaited first and cannot be starved by a slow scan.
func psLoadSources(ctx context.Context, hb, sl *psSource) (hbOut, slOut psSourceOut) {
	refreshCtx, cancel := context.WithTimeout(ctx, psRefreshTimeout)
	defer cancel()
	hbA, slA := hb.start(refreshCtx), sl.start(refreshCtx)
	hbOK, slOK := hbA != nil, slA != nil
	if slA != nil {
		slOut, slOK = slA.await(refreshCtx)
	}
	if hbA != nil {
		hbOut, hbOK = hbA.await(refreshCtx)
	}
	if !hbOK && hbOut.err == nil {
		if hbA == nil {
			hbOut.err = errors.New("previous heartbeat scan still running")
		} else {
			hbOut.err = fmt.Errorf("heartbeat scan did not complete within %s", psRefreshTimeout)
		}
	}
	if !slOK && slOut.err == nil {
		if slA == nil {
			slOut.err = errors.New("previous slot lookup still running")
		} else {
			slOut.err = fmt.Errorf("slot lookup did not complete within %s", psRefreshTimeout)
		}
	}
	return hbOut, slOut
}

// psLoadFrame is the test seam over psLoadSources: raw source results plus
// the synchronous frame build.
func psLoadFrame(ctx context.Context, hb, sl *psSource, showAll bool, modelFilter string) psFrame {
	hbOut, slOut := psLoadSources(ctx, hb, sl)
	return psBuildFrame(hbOut, slOut, showAll, modelFilter)
}

type psSourceOut struct {
	entries        []heartbeat.Entry
	slots          psSlots
	skipped        int
	hidden         int
	rowCapOver     int
	uninspected    int
	err            error
	requestWaiters map[int][]string
}

type psAttempt struct {
	prefix atomic.Pointer[psSourceOut]
	done   chan struct{}
	out    psSourceOut
}

func (a *psAttempt) publish(o psSourceOut) { a.prefix.Store(&o) }

func (a *psAttempt) await(ctx context.Context) (psSourceOut, bool) {
	select {
	case <-a.done:
		return a.out, true
	default:
	}
	select {
	case <-a.done:
		return a.out, true
	case <-ctx.Done():
		return *a.prefix.Load(), false
	}
}

type psSource struct {
	mu      sync.Mutex
	attempt *psAttempt
	run     func(ctx context.Context, publish func(psSourceOut))
}

func newPsSource(run func(ctx context.Context, publish func(psSourceOut))) *psSource {
	return &psSource{run: run}
}

func (s *psSource) start(ctx context.Context) *psAttempt {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.attempt != nil {
		return nil
	}
	a := &psAttempt{done: make(chan struct{})}
	a.prefix.Store(&psSourceOut{})
	s.attempt = a
	go func() {
		s.run(ctx, a.publish)
		a.out = *a.prefix.Load()
		s.mu.Lock()
		s.attempt = nil
		s.mu.Unlock()
		close(a.done)
	}()
	return a
}

// psScanSource retains only eligible rows (the default live/recent window
// unless --all, narrowed by --model) before the row cap, preferring live
// rows and recent activity. The cap drops eligible entries (rowCapOver)
// separately from hidden stopped/stale ones (hidden); every published set
// is a valid top-K prefix.
func psScanSource(showAll bool, modelFilter string) func(ctx context.Context, set func(psSourceOut)) {
	return func(ctx context.Context, set func(psSourceOut)) {
		now := time.Now()
		sub := strings.ToLower(strings.TrimSpace(modelFilter))
		out := psSourceOut{entries: []heartbeat.Entry{}}
		set(out)
		err := psScanFunc(ctx, psHeartbeatDir(), showAll, func(e heartbeat.Entry) {
			if !showAll && !psRowVisibleByDefault(psRowState(e, now), e, now) {
				out.hidden++
			} else if sub == "" || psRowMatchesModel(e, sub) {
				if len(out.entries) < psMaxRows {
					out.entries = append(out.entries, e)
				} else if w := psWorstEntry(out.entries, now); !psEntryWorse(e, out.entries[w], now) {
					// Clone before the in-place replace so every
					// already-published prefix stays immutable: the
					// render side may still be reading the old slice.
					cloned := make([]heartbeat.Entry, len(out.entries))
					copy(cloned, out.entries)
					cloned[w] = e
					out.entries = cloned
					out.rowCapOver++
				} else {
					out.rowCapOver++
				}
			}
			set(out)
		}, func() {
			out.skipped++
			set(out)
		}, func() {
			out.uninspected++
			set(out)
		})
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			out.err = fmt.Errorf("timed out after %s (partial rows retained)", psRefreshTimeout)
		case errors.Is(err, context.Canceled):
			out.err = errors.New("cancelled (partial rows retained)")
		case err != nil:
			out.err = err
		}
		set(out)
	}
}

func psSlotsSource() func(ctx context.Context, set func(psSourceOut)) {
	return func(ctx context.Context, set func(psSourceOut)) {
		waiters := psRequestWaiters()
		slots, err := psSlotsFunc()
		set(psSourceOut{slots: slots, requestWaiters: waiters, err: err})
	}
}

type psFrame struct {
	rows           []psRow
	hidden         int
	unread         int // old snapshots of ended processes, not in hidden
	slots          psSlots
	warnings       []string
	skips          []psJSONSkip
	hbPartial      bool
	at             time.Time
	requestWaiters map[int][]string
}

func psBuildFrame(hb, sl psSourceOut, showAll bool, modelFilter string) psFrame {
	now := time.Now()
	slots := sl.slots
	visible, hidden := filterPsRows(buildPsRows(hb.entries, slots, now), now, showAll, modelFilter)
	hidden += hb.hidden
	sortPsRows(visible)
	return psFrame{
		rows:           visible,
		hidden:         hidden,
		unread:         hb.uninspected,
		slots:          slots,
		warnings:       psCollectWarnings(hb, sl),
		skips:          psCollectSkips(hb, sl),
		hbPartial:      hb.err != nil || hb.skipped > 0 || hb.rowCapOver > 0,
		at:             now,
		requestWaiters: sl.requestWaiters,
	}
}

func psCollectWarnings(hb, sl psSourceOut) []string {
	var w []string
	if hb.err != nil {
		w = append(w, fmt.Sprintf("heartbeat incomplete: %v; showing %d entries read so far", hb.err, len(hb.entries)))
	}
	if sl.err != nil {
		w = append(w, fmt.Sprintf("slots unavailable: %v; STALE-MODEL detection disabled", sl.err))
	}
	if hb.skipped > 0 {
		w = append(w, fmt.Sprintf("heartbeat: %d snapshot file(s) skipped: unreadable, oversized, or malformed", hb.skipped))
	}
	if hb.rowCapOver > 0 {
		w = append(w, fmt.Sprintf("heartbeat: row cap %d reached: %d eligible entries omitted", psMaxRows, hb.rowCapOver))
	}
	return w
}

func psCollectSkips(hb, sl psSourceOut) []psJSONSkip {
	var out []psJSONSkip
	if hb.err != nil {
		out = append(out, psJSONSkip{Source: "heartbeat", Reason: hb.err.Error()})
	}
	if hb.skipped > 0 {
		out = append(out, psJSONSkip{
			Source: "heartbeat",
			Reason: fmt.Sprintf("%d snapshot file(s) skipped: unreadable, oversized, or malformed", hb.skipped),
		})
	}
	if hb.uninspected > 0 {
		out = append(out, psJSONSkip{
			Source: "heartbeat",
			Reason: fmt.Sprintf("%d old snapshot(s) of ended processes not read and not in the hidden count; --all reads them", hb.uninspected),
		})
	}
	if hb.rowCapOver > 0 {
		out = append(out, psJSONSkip{
			Source: "heartbeat",
			Reason: fmt.Sprintf("row cap %d reached: %d eligible entries omitted", psMaxRows, hb.rowCapOver),
		})
	}
	if sl.err != nil {
		out = append(out, psJSONSkip{Source: "slots", Reason: sl.err.Error()})
	}
	return out
}

// psRenderFunc is the frame render; the indirection is the seam deadline
// tests stub to hold a render past psRenderTimeout.
var psRenderFunc = psRenderFrame

// psRenderFrame renders one built frame to its final text or JSON form.
func psRenderFrame(f psFrame, asJSON bool) (string, error) {
	if asJSON {
		var b bytes.Buffer
		if err := psEncodeJSON(&b, f.rows, f.slots, f.skips, f.requestWaiters); err != nil {
			return "", err
		}
		return b.String(), nil
	}
	return psFrameFullText(f), nil
}

// psRenderer is the per-invocation single-flight gate: at most one render
// goroutine is in flight per refresh, and a stalled render never
// accumulates workers across watch refreshes — later refreshes fall back
// immediately until it finishes.
type psRenderer struct {
	mu      sync.Mutex
	pending chan struct{}
}

func newPsRenderer() *psRenderer { return &psRenderer{} }

type psRenderResult struct {
	out string
	err error
}

// render builds the frame and formats it off the caller under the render
// cutoff: min(now+psRenderTimeout, deadline-psWriteReserve), or the frame
// context's cancellation, whichever comes first. A cutoff already past
// (budget <= 0) falls back immediately without starting a goroutine — the
// clock is never reset — and so does a gate-busy call.
func (r *psRenderer) render(ctx context.Context, hb, sl psSourceOut, showAll bool, modelFilter string, asJSON bool, deadline time.Time) (string, error) {
	buildFrame := psBuildFunc
	build := func() psFrame { return buildFrame(hb, sl, showAll, modelFilter) }
	cutoff := deadline.Add(-psWriteReserve)
	if lim := time.Now().Add(psRenderTimeout); lim.Before(cutoff) {
		cutoff = lim
	}
	budget := time.Until(cutoff)
	r.mu.Lock()
	busy := r.pending != nil
	done := make(chan struct{})
	if !busy && budget > 0 {
		r.pending = done
	}
	r.mu.Unlock()
	if busy || budget <= 0 {
		return r.fallback(hb, sl, asJSON)
	}
	render := psRenderFunc
	res := make(chan psRenderResult, 1)
	go func() {
		out, err := render(build(), asJSON)
		r.mu.Lock()
		if r.pending == done {
			r.pending = nil
		}
		r.mu.Unlock()
		close(done)
		res <- psRenderResult{out: out, err: err}
	}()
	t := time.NewTimer(budget)
	defer t.Stop()
	select {
	case rr := <-res:
		return rr.out, rr.err
	case <-ctx.Done():
		return r.fallback(hb, sl, asJSON)
	case <-t.C:
		return r.fallback(hb, sl, asJSON)
	}
}

// fallback never builds rows: it reports the held-back volume from the raw
// source results plus warnings and skip reasons only, so an overrun render
// costs no unbounded work on the caller.
func (r *psRenderer) fallback(hb, sl psSourceOut, asJSON bool) (string, error) {
	f := psFrame{
		hidden:         len(hb.entries),
		slots:          sl.slots,
		warnings:       psCollectWarnings(hb, sl),
		skips:          psCollectSkips(hb, sl),
		requestWaiters: sl.requestWaiters,
		hbPartial:      hb.err != nil || hb.skipped > 0 || hb.rowCapOver > 0,
	}
	if asJSON {
		return psRenderFallbackJSON(f)
	}
	return psRenderFallbackText(f), nil
}

// psRenderFallbackText is the bounded text fallback for a stalled render:
// the held-back row volume plus the frame's warnings, capped.
func psRenderFallbackText(f psFrame) string {
	var b strings.Builder
	fmt.Fprintf(&b, "render did not finish within %s; %d row(s) held back\n", psRenderTimeout, f.hidden)
	const psMaxFallbackWarnings = 4
	for i, warn := range f.warnings {
		if i == psMaxFallbackWarnings {
			fmt.Fprintf(&b, "note: %d more warning(s) omitted\n", len(f.warnings)-i)
			break
		}
		b.WriteString("note: " + warn + "\n")
	}
	if line := psRequestWaitersLine(f.requestWaiters); line != "" {
		b.WriteString(line + "\n")
	}
	return b.String()
}

// psRenderFallbackJSON is the valid-JSON partial fallback for a stalled
// render: slots and skip reasons survive, and the omission is reported as
// a "render" skip so the document never lies about completeness.
func psRenderFallbackJSON(f psFrame) (string, error) {
	var b bytes.Buffer
	providerWaits := f.requestWaiters
	if providerWaits == nil {
		providerWaits = map[int][]string{}
	}
	doc := psJSONDoc{
		SlotsKnown:    f.slots.known,
		ProviderWaits: providerWaits,
		Entries:       []psJSONEntry{},
		Summary:       []psJSONSummary{},
		Skipped: append(f.skips, psJSONSkip{
			Source: "render",
			Reason: fmt.Sprintf("render did not finish within %s; %d row(s) omitted", psRenderTimeout, f.hidden),
		}),
	}
	if f.slots.known {
		doc.Slots = psJSONSlots(f.slots)
	}
	enc := json.NewEncoder(&b)
	enc.SetIndent("", "  ")
	err := enc.Encode(doc)
	return b.String(), err
}

// psWriteOut writes one rendered frame: the final bounded stage of a
// refresh. The caller supplies the shared absolute frame deadline via the
// context; psWriteTimeout remains only as a hard backstop.
func psWriteOut(ctx context.Context, w io.Writer, s string) error {
	if s == "" {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() {
		_, err := fmt.Fprint(w, s)
		done <- err
	}()
	t := time.NewTimer(psWriteTimeout)
	defer t.Stop()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return fmt.Errorf("stdout write did not finish within %s; output sink appears blocked", psWriteTimeout)
	}
}

// psWatchFrames re-runs the bounded end-to-end refresh every
// psWatchInterval until Ctrl+C or the command context is done. The refresh
// owns its own deadline and write; only signal and ticker handling live
// here.
func psWatchFrames(ctx context.Context, refresh func() error) error {
	sig := make(chan os.Signal, 1)
	if !cliproc.ProcessStopInstalled() {
		signal.Notify(sig, os.Interrupt)
		defer signal.Stop(sig)
	}
	ticker := time.NewTicker(psWatchInterval)
	defer ticker.Stop()
	for {
		if err := refresh(); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		select {
		case <-sig:
			return nil
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// psRow is one rendered process line derived from a heartbeat entry.
type psRow struct {
	entry       heartbeat.Entry
	state       string
	beatAgeSec  int64
	modelKey    string
	extraModels int
	roles       []string
	requests    int64
	tokens      int64
	costUSD     float64
	stale       []psStaleModel
	purposes    []psPurpose
	lastActive  time.Time
}

// psPurpose is one per-purpose split line (shown only when >1 has requests).
type psPurpose struct {
	Name     string
	Requests int64
	Tokens   int64
	CostUSD  float64
}

// psModelKey renders the lowercased "provider/model" identity used here.
func psModelKey(provider, model string) string {
	return strings.ToLower(provider + "/" + model)
}

// psModelKeysByRecency returns an entry's model keys, most recently used
// first, with the key as a stable tiebreak.
func psModelKeysByRecency(e heartbeat.Entry) []string {
	keys := slices.Sorted(maps.Keys(e.Models))
	slices.SortStableFunc(keys, func(a, b string) int {
		if c := psParseTime(e.Models[b].LastAt).Compare(psParseTime(e.Models[a].LastAt)); c != 0 {
			return c
		}
		return strings.Compare(a, b)
	})
	return keys
}

// buildPsRows derives display rows from raw snapshot entries.
func buildPsRows(entries []heartbeat.Entry, slots psSlots, now time.Time) []psRow {
	rows := make([]psRow, 0, len(entries))
	for _, e := range entries {
		r := psRow{
			entry:      e,
			state:      psRowState(e, now),
			beatAgeSec: max64(0, e.BeatAgeSec),
		}
		if keys := psModelKeysByRecency(e); len(keys) > 0 {
			m := e.Models[keys[0]]
			r.modelKey = psModelKey(m.Provider, m.Model)
			r.roles = slices.Clone(m.Roles)
			r.extraModels = len(keys) - 1
		}
		if t := e.Totals; t != nil {
			r.requests = t.Requests
			r.tokens = t.Input + t.Output
			r.costUSD = t.CostUSD
			r.purposes = psPurposeLines(e)
		}
		r.stale = psStaleModels(e, slots)
		r.lastActive = psRowLastActive(e)
		rows = append(rows, r)
	}
	return rows
}

// psPurposeLines collects the row-level purpose split (requests > 0 only),
// sorted by name for stable output.
func psPurposeLines(e heartbeat.Entry) []psPurpose {
	out := []psPurpose{}
	if e.Totals == nil {
		return out
	}
	for name, p := range e.Totals.ByPurpose {
		if p == nil || p.Requests <= 0 {
			continue
		}
		out = append(out, psPurpose{
			Name:     name,
			Requests: p.Requests,
			Tokens:   p.Input + p.Output,
			CostUSD:  p.CostUSD,
		})
	}
	slices.SortFunc(out, func(a, b psPurpose) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// psRowLastActive is the row's most recent activity timestamp.
func psRowLastActive(e heartbeat.Entry) time.Time {
	best := time.Time{}
	for _, s := range []string{e.LastRequestAt, e.LastBeat, e.StartedAt} {
		if t := psParseTime(s); t.After(best) {
			best = t
		}
	}
	return best
}

// filterPsRows returns the rows to show: by default live rows plus rows
// stopped within the last 10 minutes (--all shows everything), optionally
// narrowed by a case-insensitive --model substring on provider/model.
// hidden counts rows dropped only by the default stopped/stale rule.
func filterPsRows(rows []psRow, now time.Time, showAll bool, modelSubstr string) (visible []psRow, hidden int) {
	sub := strings.ToLower(strings.TrimSpace(modelSubstr))
	visible = []psRow{}
	for _, r := range rows {
		if !showAll && !psRowVisibleByDefault(r.state, r.entry, now) {
			hidden++
			continue
		}
		if sub != "" && !psRowMatchesModel(r.entry, sub) {
			continue
		}
		visible = append(visible, r)
	}
	return visible, hidden
}

// psRowVisibleByDefault reports whether a row shows without --all.
func psRowVisibleByDefault(state string, e heartbeat.Entry, now time.Time) bool {
	switch state {
	case "running", "idle":
		return true
	case "stopped":
		t := psParseTime(e.LastBeat)
		if t.IsZero() {
			t = psParseTime(e.StartedAt)
		}
		return !t.IsZero() && now.Sub(t) <= psStoppedShowWindow
	}
	return false
}

// psWorstEntry returns the index of the least-retention-worthy entry.
func psWorstEntry(entries []heartbeat.Entry, now time.Time) int {
	w := 0
	for i := 1; i < len(entries); i++ {
		if psEntryWorse(entries[i], entries[w], now) {
			w = i
		}
	}
	return w
}

// psEntryWorse reports whether a is evicted before b: non-live first, then
// older activity, session then PID as the deterministic tiebreak.
func psEntryWorse(a, b heartbeat.Entry, now time.Time) bool {
	aLive := psRowState(a, now) == "running" || psRowState(a, now) == "idle"
	bLive := psRowState(b, now) == "running" || psRowState(b, now) == "idle"
	if aLive != bLive {
		return !aLive
	}
	if c := psRowLastActive(a).Compare(psRowLastActive(b)); c != 0 {
		return c < 0
	}
	if c := strings.Compare(a.Session, b.Session); c != 0 {
		return c < 0
	}
	return a.PID < b.PID
}

// psRowMatchesModel reports whether any of the row's model keys contains
// the lowercased substring.
func psRowMatchesModel(e heartbeat.Entry, sub string) bool {
	for key := range e.Models {
		if strings.Contains(strings.ToLower(key), sub) {
			return true
		}
	}
	return false
}

// sortPsRows orders rows most recently active first, with stable tiebreaks.
func sortPsRows(rows []psRow) {
	slices.SortStableFunc(rows, func(a, b psRow) int {
		if c := b.lastActive.Compare(a.lastActive); c != 0 {
			return c
		}
		if c := strings.Compare(a.entry.Session, b.entry.Session); c != 0 {
			return c
		}
		return cmp.Compare(a.entry.PID, b.entry.PID)
	})
}

// NewPsCmd returns a fresh ps command from the registered template.
var newPsCmdOnce sync.Once

func NewPsCmd() *cobra.Command {
	newPsCmdOnce.Do(func() {
		psCmd.Flags().Bool("watch", false, "Redraw every 2 seconds until Ctrl+C")
		psCmd.Flags().Bool("json", false, "Emit stable machine-readable JSON")
		psCmd.Flags().String("model", "", "Case-insensitive substring filter on provider/model")
		psCmd.Flags().Bool("all", false, "Include stopped and stale rows")
	})
	return cmdkit.DeepFreshCmd(psCmd)
}
