// `rush ps`: text rendering — state derivation, the process table with
// per-purpose sub-lines, and the per-model footer.
package diag

import (
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"

	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/kit/sys/machinelock"
	"github.com/PHPCraftdream/rush/internal/session/heartbeat"
)

const (
	// psIdleAfterSec is how long an alive process stays "running" after its
	// last request before it displays as idle.
	psIdleAfterSec = 120
	// psStoppedShowWindow is how long a stopped row stays visible by default.
	psStoppedShowWindow = 10 * time.Minute
	// psOtherModelName is the fold target the writer uses when the model
	// list overflows its budget.
	psOtherModelName = "(other)"
	psMaxTextRunes   = 24
	psMaxPurposes    = 4
	psMaxSummaryRows = 64
)

func psText(s string) string {
	var b strings.Builder
	n := 0
	truncated := false
	for _, r := range s {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' || r == '\u0085' {
			r = ' '
		}
		if n == psMaxTextRunes {
			truncated = true
			break
		}
		b.WriteRune(r)
		n++
	}
	if truncated {
		b.WriteString("…")
	}
	return b.String()
}

// psRowState derives the displayed state: running/idle for live processes
// (idle once no request has run for psIdleAfterSec), stopped/stale otherwise.
func psRowState(e heartbeat.Entry, now time.Time) string {
	switch {
	case e.StoredState == "stopped":
		return "stopped"
	case !e.Alive || e.State == "stale":
		return "stale"
	}
	quiet := int64(1 << 62)
	if t := psParseTime(e.LastRequestAt); !t.IsZero() {
		quiet = int64(now.Sub(t).Seconds())
	}
	if e.State == "running" || quiet <= psIdleAfterSec {
		return "running"
	}
	return "idle"
}

// psFrameText renders one full frame: the process table with optional
// per-purpose sub-lines, the per-model footer, and the hidden-row hint.
func psFrameText(rows []psRow, hidden int, slots psSlots, now time.Time) string {
	var b strings.Builder
	if len(rows) == 0 {
		b.WriteString("no active rush processes\n")
		return b.String()
	}
	tw := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "STATE\tAGE\tMODEL\tROLE\tSESSION\tDIR\tPID\tREQS\tTOKENS\tCOST\tSTALE-MODEL")
	for _, r := range rows {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%d\t%d\t%s\t%s\t%s\n",
			r.state,
			psHumanAge(r.beatAgeSec),
			psText(psModelLabel(r)),
			psText(psRoleLabel(r.roles)),
			psText(psShortSession(r.entry.Session)),
			psText(psShortDir(r.entry.LaunchCwd)),
			r.entry.PID,
			r.requests,
			psHumanTokens(r.tokens),
			psFormatCost(r.costUSD),
			psText(psStaleLabel(r.stale)),
		)
		if len(r.purposes) > 1 {
			shownPurposes := r.purposes
			if len(shownPurposes) > psMaxPurposes {
				fmt.Fprintf(tw, "\t\t  +%d purpose(s) omitted\n", len(shownPurposes)-psMaxPurposes)
				shownPurposes = shownPurposes[:psMaxPurposes]
			}
			for _, p := range shownPurposes {
				fmt.Fprintf(tw, "\t\t  %s %dreq %s tok %s\n",
					psText(p.Name), p.Requests, psHumanTokens(p.Tokens), psFormatCost(p.CostUSD))
			}
		}
	}
	tw.Flush()
	b.WriteString("\n")
	b.WriteString(psFooterText(rows, slots, now))
	if hidden > 0 {
		fmt.Fprintf(&b, "%d row(s) hidden (stopped/stale); rerun with --all\n", hidden)
	}
	return b.String()
}

func psFrameFullText(f psFrame) string {
	base := psFrameText(f.rows, f.hidden, f.slots, f.at)
	if len(f.rows) > 0 && f.unread > 0 {
		base += fmt.Sprintf("%d old snapshot(s) of ended processes not read; rerun with --all\n", f.unread)
	}
	if line := psRequestWaitersLine(f.requestWaiters); line != "" {
		base += line + "\n"
	}
	if len(f.warnings) == 0 {
		return base
	}
	if len(f.rows) == 0 && f.hbPartial {
		base = strings.TrimSuffix(base, "\n") + " (listing incomplete)\n"
	}
	if len(f.rows) == 0 && f.slots.known {
		base += psSlotsLine(f.slots) + "\n"
	}
	for _, w := range f.warnings {
		base += "note: " + w + "\n"
	}
	return base
}

// psFooterText renders the per-model summary over the shown rows plus the
// current slot selection the STALE-MODEL column is judged against.
func psFooterText(rows []psRow, slots psSlots, now time.Time) string {
	var b strings.Builder
	b.WriteString("MODELS (shown rows)\n")
	tw := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "MODEL\tLIVE\tREQS\tERR\tLIMITS\tTOKENS\tCOST\tLAST")
	summaries := psSummaryRows(rows)
	for i, s := range summaries {
		if i == psMaxSummaryRows {
			fmt.Fprintf(tw, "+%d model(s) omitted\n", len(summaries)-psMaxSummaryRows)
			break
		}
		last := "-"
		if !s.LastAt.IsZero() {
			last = psHumanAge(max64(0, int64(now.Sub(s.LastAt).Seconds()))) + " ago"
		}
		fmt.Fprintf(tw, "%s\t%d\t%d\t%d\t%d\t%s\t%s\t%s\n",
			psText(s.Model), s.Live, s.Requests, s.Errors, s.LimitHits,
			psHumanTokens(s.Input+s.Output), psFormatCost(s.CostUSD), last)
	}
	tw.Flush()
	b.WriteString(psSlotsLine(slots))
	b.WriteString("\n")
	return b.String()
}

// psClean replaces control characters like psText but never shortens: a cut
// list would hide which providers a run waits for.
func psClean(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return ' '
		}
		return r
	}, s)
}

func psRequestWaiters() map[int][]string {
	return machinelock.RequestWaiters(filepath.Dir(config.GlobalConfigData()))
}

func psRequestWaitersLine(waiters map[int][]string) string {
	if len(waiters) == 0 {
		return ""
	}
	pids := make([]int, 0, len(waiters))
	for pid := range waiters {
		pids = append(pids, pid)
	}
	slices.Sort(pids)
	var b strings.Builder
	b.WriteString("PROVIDER WAITS:")
	for _, pid := range pids {
		fmt.Fprintf(&b, " %d=%s", pid, psClean(strings.Join(waiters[pid], ",")))
	}
	return b.String()
}

// psSummaryRows aggregates the shown rows per model, ordered most recently
// used first with the model name as a stable tiebreak.
func psSummaryRows(rows []psRow) []heartbeat.ModelSummary {
	entries := make([]heartbeat.Entry, 0, len(rows))
	for _, r := range rows {
		entries = append(entries, r.entry)
	}
	out := heartbeat.Summarize(entries)
	slices.SortStableFunc(out, func(a, b heartbeat.ModelSummary) int {
		if c := b.LastAt.Compare(a.LastAt); c != 0 {
			return c
		}
		return strings.Compare(a.Model, b.Model)
	})
	return out
}

// psSlotsLine renders the current slot selection, or "unknown" when the
// settings file could not be read (ps must never fail on that).
func psSlotsLine(slots psSlots) string {
	if !slots.known {
		return "SLOTS: unknown"
	}
	parts := make([]string, 0, len(psSlotNames))
	for _, slot := range psSlotNames {
		if m, ok := slots.bySlot[slot]; ok {
			parts = append(parts, psText(slot)+"="+psText(psModelKey(m.Provider, m.Model)))
		} else {
			parts = append(parts, psText(slot)+"=-")
		}
	}
	return "SLOTS: " + strings.Join(parts, " ")
}

// psModelLabel renders the row's most recently used model plus a "+N" when
// several models were used.
func psModelLabel(r psRow) string {
	key := r.modelKey
	if key == psModelKey("", psOtherModelName) {
		key = psOtherModelName
	}
	if key == "" {
		key = "-"
	}
	if r.extraModels > 0 {
		key += fmt.Sprintf(" +%d", r.extraModels)
	}
	return key
}

// psRoleLabel joins up to two roles, collapsing the rest into "+N".
func psRoleLabel(roles []string) string {
	if len(roles) == 0 {
		return "-"
	}
	roles = slices.Clone(roles)
	slices.Sort(roles)
	if len(roles) > 2 {
		return strings.Join(roles[:2], ",") + fmt.Sprintf(" +%d", len(roles)-2)
	}
	return strings.Join(roles, ",")
}

// psStaleLabel renders distinct stale-model causes ("smart:slot@start"),
// collapsing repeats; "-" when the row has none.
func psStaleLabel(stale []psStaleModel) string {
	if len(stale) == 0 {
		return "-"
	}
	labels := make([]string, 0, len(stale))
	seen := map[string]bool{}
	for _, s := range stale {
		l := s.Cause
		if s.Slot != "" {
			l = s.Slot + ":" + s.Cause
		}
		if !seen[l] {
			seen[l] = true
			labels = append(labels, l)
		}
	}
	if len(labels) > 2 {
		labels = append(labels[:2], fmt.Sprintf("+%d", len(labels)-2))
	}
	return strings.Join(labels, ",")
}

// psHumanAge renders seconds as a compact age ("42s", "12m03s", "3h04m", "5d03h").
func psHumanAge(sec int64) string {
	switch {
	case sec < 0:
		sec = 0
	case sec < 60:
		return fmt.Sprintf("%ds", sec)
	case sec < 3600:
		return fmt.Sprintf("%dm%02ds", sec/60, sec%60)
	case sec < 86400:
		return fmt.Sprintf("%dh%02dm", sec/3600, (sec%3600)/60)
	}
	return fmt.Sprintf("%dd%02dh", sec/86400, (sec%86400)/3600)
}

// psHumanTokens renders token counts compactly ("950", "12.3k", "4.5m").
func psHumanTokens(n int64) string {
	switch {
	case n < 0:
		n = 0
	case n < 1000:
		return fmt.Sprintf("%d", n)
	case n < 1_000_000:
		return fmt.Sprintf("%.1fk", float64(n)/1000)
	}
	return fmt.Sprintf("%.1fm", float64(n)/1_000_000)
}

// psFormatCost renders USD cost with four decimals.
func psFormatCost(c float64) string {
	if c < 0 {
		c = 0
	}
	return fmt.Sprintf("$%.4f", c)
}

// psShortSession truncates a session id to its first 8 runes.
func psShortSession(s string) string {
	if s == "" {
		return "-"
	}
	r := []rune(s)
	if len(r) > 8 {
		return string(r[:8])
	}
	return s
}

// psShortDir renders a launch dir as its base name so no machine-specific
// paths are echoed back.
func psShortDir(dir string) string {
	if dir == "" {
		return "-"
	}
	return filepath.Base(filepath.Clean(dir))
}

// psParseTime parses an RFC3339 snapshot timestamp, returning zero on failure.
func psParseTime(s string) time.Time {
	t, _ := time.Parse(time.RFC3339, s)
	return t
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

type psJSONDoc struct {
	SlotsKnown    bool                    `json:"slots_known"`
	Slots         map[string]*psSlotModel `json:"slots"`
	Entries       []psJSONEntry           `json:"entries"`
	Summary       []psJSONSummary         `json:"summary"`
	ProviderWaits map[int][]string        `json:"provider_waits"`
	Skipped       []psJSONSkip            `json:"skipped,omitempty"`
}

type psJSONSkip struct {
	Source string `json:"source"`
	Reason string `json:"reason"`
}

type psJSONEntry struct {
	PID           int               `json:"pid"`
	PPID          int               `json:"ppid"`
	Parent        string            `json:"parent"`
	State         string            `json:"state"`
	Session       string            `json:"session"`
	LaunchDir     string            `json:"launch_dir"`
	Workspace     string            `json:"workspace"`
	StartedAt     string            `json:"started_at"`
	LastBeat      string            `json:"last_beat"`
	LastRequestAt string            `json:"last_request_at"`
	BeatAgeSec    int64             `json:"beat_age_sec"`
	SlotsAtStart  map[string]string `json:"slots_at_start,omitempty"`
	Totals        psJSONUsage       `json:"totals"`
	Models        []psJSONModel     `json:"models"`
	Agents        []psJSONAgent     `json:"agents"`
	StaleModels   []psStaleModel    `json:"stale_models"`
}

type psJSONUsage struct {
	Requests   int64   `json:"requests"`
	Errors     int64   `json:"errors"`
	LimitHits  int64   `json:"limit_hits"`
	Input      int64   `json:"input"`
	Output     int64   `json:"output"`
	CacheRead  int64   `json:"cache_read"`
	CacheWrite int64   `json:"cache_write"`
	CostUSD    float64 `json:"cost_usd"`
}

type psJSONModel struct {
	Provider   string             `json:"provider"`
	Model      string             `json:"model"`
	Requests   int64              `json:"requests"`
	Errors     int64              `json:"errors"`
	LimitHits  int64              `json:"limit_hits"`
	Input      int64              `json:"input"`
	Output     int64              `json:"output"`
	CacheRead  int64              `json:"cache_read"`
	CacheWrite int64              `json:"cache_write"`
	CostUSD    float64            `json:"cost_usd"`
	FirstAt    string             `json:"first_at"`
	LastAt     string             `json:"last_at"`
	LastError  string             `json:"last_error,omitempty"`
	Roles      []string           `json:"roles,omitempty"`
	Sources    []string           `json:"sources,omitempty"`
	Purposes   map[string]psUsage `json:"purposes"`
}

type psJSONAgent struct {
	ID       string `json:"id"`
	Model    string `json:"model"`
	Role     string `json:"role"`
	Requests int64  `json:"requests"`
	LastAt   string `json:"last_at"`
}

// psUsage is the stable shape of a usage/counter bucket.
type psUsage struct {
	Requests int64   `json:"requests"`
	Input    int64   `json:"input"`
	Output   int64   `json:"output"`
	CostUSD  float64 `json:"cost_usd"`
}

type psJSONSummary struct {
	Model     string  `json:"model"`
	Live      int     `json:"live"`
	Entries   int     `json:"entries"`
	Requests  int64   `json:"requests"`
	Errors    int64   `json:"errors"`
	LimitHits int64   `json:"limit_hits"`
	Input     int64   `json:"input"`
	Output    int64   `json:"output"`
	CostUSD   float64 `json:"cost_usd"`
	LastAt    string  `json:"last_at"`
}

func psEncodeJSON(w io.Writer, rows []psRow, slots psSlots, skips []psJSONSkip, providerWaits map[int][]string) error {
	if providerWaits == nil {
		providerWaits = map[int][]string{}
	}
	doc := psJSONDoc{SlotsKnown: slots.known, Entries: []psJSONEntry{}, Summary: []psJSONSummary{}, ProviderWaits: providerWaits, Skipped: skips}
	if slots.known {
		doc.Slots = psJSONSlots(slots)
	}
	for _, r := range rows {
		doc.Entries = append(doc.Entries, psJSONEntryFromRow(r))
	}
	sums := psSummaryRows(rows)
	if len(sums) > psMaxSummaryRows {
		doc.Skipped = append(doc.Skipped, psJSONSkip{
			Source: "summary",
			Reason: fmt.Sprintf("summary cap %d reached: %d more model summary rows omitted",
				psMaxSummaryRows, len(sums)-psMaxSummaryRows),
		})
		sums = sums[:psMaxSummaryRows]
	}
	for _, s := range sums {
		doc.Summary = append(doc.Summary, psJSONSummary{
			Model:     s.Model,
			Live:      s.Live,
			Entries:   s.Entries,
			Requests:  s.Requests,
			Errors:    s.Errors,
			LimitHits: s.LimitHits,
			Input:     s.Input,
			Output:    s.Output,
			CostUSD:   s.CostUSD,
			LastAt:    psFormatRFC3339(s.LastAt),
		})
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(doc)
}

// psJSONSlots builds the stable slots map in the fixed psSlotNames order.
func psJSONSlots(slots psSlots) map[string]*psSlotModel {
	m := map[string]*psSlotModel{}
	for _, name := range psSlotNames {
		if v, ok := slots.bySlot[name]; ok {
			c := v
			m[name] = &c
		} else {
			m[name] = nil
		}
	}
	return m
}

// psFormatRFC3339 renders a time as UTC RFC3339, or "" when zero.
func psFormatRFC3339(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// psJSONEntryFromRow converts one derived row into its stable JSON shape.
// Field access on the snapshot's unexported member types happens inline so
// the types never need naming here.
func psJSONEntryFromRow(r psRow) psJSONEntry {
	e := r.entry
	out := psJSONEntry{
		PID:           e.PID,
		PPID:          e.PPID,
		Parent:        e.Parent,
		State:         r.state,
		Session:       e.Session,
		LaunchDir:     e.LaunchCwd,
		Workspace:     e.Workspace,
		StartedAt:     e.StartedAt,
		LastBeat:      e.LastBeat,
		LastRequestAt: e.LastRequestAt,
		BeatAgeSec:    r.beatAgeSec,
		SlotsAtStart:  e.SlotsAtStart,
		Totals:        psJSONUsage{},
		Models:        []psJSONModel{},
		Agents:        []psJSONAgent{},
		StaleModels:   r.stale,
	}
	if t := e.Totals; t != nil {
		out.Totals = psJSONUsage{
			Requests:   t.Requests,
			Errors:     t.Errors,
			LimitHits:  t.LimitHits,
			Input:      t.Input,
			Output:     t.Output,
			CacheRead:  t.CacheRead,
			CacheWrite: t.CacheWrite,
			CostUSD:    t.CostUSD,
		}
	}
	for _, key := range psModelKeysByRecency(e) {
		m := e.Models[key]
		purposes := map[string]psUsage{}
		for name, p := range m.ByPurpose {
			if p == nil || p.Requests <= 0 {
				continue
			}
			purposes[name] = psUsage{Requests: p.Requests, Input: p.Input, Output: p.Output, CostUSD: p.CostUSD}
		}
		out.Models = append(out.Models, psJSONModel{
			Provider:   m.Provider,
			Model:      m.Model,
			Requests:   m.Requests,
			Errors:     m.Errors,
			LimitHits:  m.LimitHits,
			Input:      m.Input,
			Output:     m.Output,
			CacheRead:  m.CacheRead,
			CacheWrite: m.CacheWrite,
			CostUSD:    m.CostUSD,
			FirstAt:    m.FirstAt,
			LastAt:     m.LastAt,
			LastError:  m.LastError,
			Roles:      m.Roles,
			Sources:    m.Sources,
			Purposes:   purposes,
		})
	}
	for _, a := range e.Agents {
		if a == nil {
			continue
		}
		out.Agents = append(out.Agents, psJSONAgent{
			ID: a.ID, Model: a.Model, Role: a.Role, Requests: a.Requests, LastAt: a.LastAt,
		})
	}
	return out
}

// NewPsCmd returns a fresh ps command from the registered template.
