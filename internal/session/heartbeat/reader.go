// Package heartbeat: snapshot readers, aggregation, and pruning.
package heartbeat

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/PHPCraftdream/rush/internal/kit/sys/procinfo"
)

// ReadAll loads every parseable snapshot, retrying torn files once.
func ReadAll() ([]Entry, error) {
	dir := resolveDir()
	if dir == "" {
		return []Entry{}, nil
	}
	files, e := os.ReadDir(dir)
	if os.IsNotExist(e) {
		return []Entry{}, nil
	}
	if e != nil {
		return nil, e
	}
	out := []Entry{}
	for _, f := range files {
		if f.IsDir() || strings.HasPrefix(f.Name(), ".") || !strings.HasSuffix(f.Name(), ".json") {
			continue
		}
		path := filepath.Join(dir, f.Name())
		var en Entry
		for i := 0; i < 2; i++ {
			b, err := readFile(path)
			if err == nil {
				err = json.Unmarshal(b, &en)
			}
			if err == nil {
				break
			}
			if i == 0 {
				time.Sleep(50 * time.Millisecond)
			} else {
				en.PID = 0
			}
		}
		if en.PID == 0 {
			continue
		}
		en.File = f.Name()
		en.BeatAgeSec = int64(now().Sub(parseTime(en.LastBeat)).Seconds())
		var stale bool
		en.Alive, stale = processStatus(en.PID, en.ProcStart)
		switch {
		case en.StoredState == "stopped":
			en.State = "stopped"
		case stale:
			en.State = "stale"
		case en.LastRequestAt != "" && now().Sub(parseTime(en.LastRequestAt)) <= 30*time.Second:
			en.State = "running"
		default:
			en.State = "idle"
		}
		out = append(out, en)
	}
	return out, nil
}

const psScanListBatch = 64

const psScanByteCap = 256 * 1024

const psScanRecentStoppedWindow = 10 * time.Minute

// psOpenEntryFile is the file-open seam for scan read-budget regression tests.
var psOpenEntryFile = os.Open

// ScanForPS visits the snapshots of dir, the most recently written first, so
// that a bounded scan reaches live processes before the leftovers of ended
// ones. Without showAll an old file is not opened when the pid in its name is
// dead or belongs to a process that started after the file was written, and
// unopened is called instead; age alone proves nothing, because an
// idle or suspended process stops writing. skip is called for a file that is
// malformed or too large. Callbacks are synchronous. A missing dir is empty;
// cancellation is checked between steps and returns ctx.Err().
func ScanForPS(ctx context.Context, dir string, showAll bool, visit func(Entry), skip, unopened func()) error {
	if dir == "" {
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer d.Close()

	files := make([]psScanFile, 0, psScanListBatch)
	cut := now().Add(-psScanRecentStoppedWindow)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		names, readErr := d.ReadDir(psScanListBatch)
		for _, de := range names {
			if err := ctx.Err(); err != nil {
				return err
			}
			if strings.HasPrefix(de.Name(), ".") || !strings.HasSuffix(de.Name(), ".json") {
				continue
			}
			if de.Type()&os.ModeType != 0 {
				if skip != nil {
					skip()
				}
				continue
			}
			info, infoErr := de.Info()
			if infoErr != nil || !info.Mode().IsRegular() {
				if skip != nil {
					skip()
				}
				continue
			}
			files = append(files, psScanFile{name: de.Name(), path: filepath.Join(dir, de.Name()), modTime: info.ModTime()})
		}
		if readErr != nil {
			if readErr == io.EOF {
				break
			}
			return readErr
		}
	}
	sort.Slice(files, func(i, j int) bool {
		if !files[i].modTime.Equal(files[j].modTime) {
			return files[i].modTime.After(files[j].modTime)
		}
		return files[i].name < files[j].name
	})
	owners := map[int]psOwner{}
	allStarts := sync.OnceValue(startTimesFn)
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !showAll && file.modTime.Before(cut) {
			if pid, ok := psFilenamePID(file.name); ok {
				owner, checked := owners[pid]
				if !checked {
					owner = psOwnerOf(pid, allStarts)
					owners[pid] = owner
				}
				if err := ctx.Err(); err != nil {
					return err
				}
				if owner.cannotHaveWritten(file.modTime) {
					if unopened != nil {
						unopened()
					}
					continue
				}
			}
		}
		en, ok := psReadEntry(ctx, file.path)
		if err := ctx.Err(); err != nil {
			return err
		}
		if !ok {
			if skip != nil {
				skip()
			}
			continue
		}
		en.File = file.name
		en.BeatAgeSec = int64(now().Sub(parseTime(en.LastBeat)).Seconds())
		switch en.StoredState {
		case "stopped":
			en.Alive = false
			en.State = "stopped"
		default:
			if err := ctx.Err(); err != nil {
				return err
			}
			var stale bool
			en.Alive, stale = processStatus(en.PID, en.ProcStart)
			if err := ctx.Err(); err != nil {
				return err
			}
			switch {
			case stale:
				en.State = "stale"
			case en.LastRequestAt != "" && now().Sub(parseTime(en.LastRequestAt)) <= 30*time.Second:
				en.State = "running"
			default:
				en.State = "idle"
			}
		}
		if visit != nil {
			visit(en)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	return nil
}

// psOwner is the process that has the pid of a file name now.
type psOwner struct {
	alive   bool
	started time.Time // zero when unknown
}

// psOwnerOf asks allStarts about a process that may not be opened, for example
// a system service.
func psOwnerOf(pid int, allStarts func() map[int]time.Time) psOwner {
	if alive, _ := processStatus(pid, ""); !alive {
		return psOwner{}
	}
	started, ok := startTimeFn(pid)
	if !ok {
		started = allStarts()[pid]
	}
	return psOwner{alive: true, started: started}
}

// cannotHaveWritten: Windows reuses pids quickly, so thousands of old files
// name a running foreign process. The minute covers clock corrections.
func (o psOwner) cannotHaveWritten(at time.Time) bool {
	return !o.alive || (!o.started.IsZero() && o.started.After(at.Add(time.Minute)))
}

type psScanFile struct {
	name    string
	path    string
	modTime time.Time
}

func psFilenamePID(name string) (int, bool) {
	parts := strings.Split(strings.TrimSuffix(name, ".json"), "--")
	if len(parts) != 3 || !psFilenameHashPart(parts[0]) || !psFilenameHashPart(parts[1]) {
		return 0, false
	}
	for _, r := range parts[2] {
		if r < '0' || r > '9' {
			return 0, false
		}
	}
	pid, err := strconv.Atoi(parts[2])
	return pid, err == nil && pid > 0
}

func psFilenameHashPart(s string) bool {
	if len(s) < 10 || s[len(s)-9] != '-' {
		return false
	}
	for _, r := range s[len(s)-8:] {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')) {
			return false
		}
	}
	return true
}

func psReadEntry(ctx context.Context, path string) (en Entry, ok bool) {
	f, err := psOpenEntryFile(path)
	if err != nil {
		return Entry{}, false
	}
	defer f.Close()
	if fi, ferr := f.Stat(); ferr != nil || fi.Mode()&os.ModeType != 0 {
		return Entry{}, false
	}
	b, err := io.ReadAll(io.LimitReader(f, psScanByteCap+1))
	if err != nil || len(b) > psScanByteCap {
		return Entry{}, false
	}
	if err := ctx.Err(); err != nil {
		return Entry{}, false
	}
	if err := json.Unmarshal(b, &en); err != nil {
		return Entry{}, false
	}
	if en.PID <= 0 {
		return Entry{}, false
	}
	for _, m := range en.Models {
		if m == nil {
			return Entry{}, false
		}
	}
	for _, a := range en.Agents {
		if a == nil {
			return Entry{}, false
		}
	}
	return en, true
}

func parseTime(s string) time.Time {
	t, _ := time.Parse(time.RFC3339, s)
	return t
}

// ModelSummary aggregates one provider/model across snapshots.
type ModelSummary struct {
	Model                                      string
	Live, Entries                              int
	Requests, Errors, LimitHits, Input, Output int64
	CostUSD                                    float64
	LastAt                                     time.Time
}

// Summarize aggregates models across snapshots.
func Summarize(es []Entry) []ModelSummary {
	m := map[string]*ModelSummary{}
	for _, e := range es {
		for _, x := range e.Models {
			k := x.Provider + "/" + x.Model
			s := m[k]
			if s == nil {
				s = &ModelSummary{Model: k}
				m[k] = s
			}
			s.Entries++
			if e.Alive && e.State != "stale" {
				s.Live++
			}
			s.Requests += x.Requests
			s.Errors += x.Errors
			s.LimitHits += x.LimitHits
			s.Input += x.Input
			s.Output += x.Output
			s.CostUSD += x.CostUSD
			if t := parseTime(x.LastAt); t.After(s.LastAt) {
				s.LastAt = t
			}
		}
	}
	out := make([]ModelSummary, 0, len(m))
	for _, v := range m {
		out = append(out, *v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LastAt.After(out[j].LastAt) })
	return out
}

// ownTempName matches only OUR in-flight temp files, not arbitrary dot-tmp.
func ownTempName(n string) bool {
	return strings.HasPrefix(n, ".") && strings.HasSuffix(n, ".json.tmp") && strings.Contains(n, "--")
}

// EndSession marks a root stopped, flushes it, then drops the in-memory row.
func EndSession(rootSessionID string) { endSession("", rootSessionID) }

func endSession(ownerID, rootSessionID string) {
	id := rootID(Context{RootSessionID: rootSessionID})
	key := id
	if ownerID != "" {
		key = ownerID + "\x00" + id
	}
	registry.Lock()
	r := registry.rows[key]
	if r == nil || r.ownerID != ownerID {
		registry.Unlock()
		return
	}
	r.State = "stopped"
	r.dirty = true
	r.generation++
	registry.Unlock()
	finished := make(chan struct{})
	flushFuncMu.RLock()
	f := flushNow
	flushFuncMu.RUnlock()
	go func() {
		f(true)
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(time.Second):
	}
	registry.Lock()
	if registry.rows[key] == r {
		delete(registry.rows, key)
	}
	registry.Unlock()
}

// Prune removes old stopped/stale snapshots, own stale temps, and
// unparsable json older than the cutoff. Never removes alive-or-unknown.
func Prune(olderThan time.Duration) (int, error) {
	return pruneDirectory(resolveDir(), olderThan, nil)
}

// Package heartbeat: background worker, flush, and shutdown.

func worker(stop, done chan struct{}) {
	defer close(done)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	lastFlush := time.Time{}
	lastBeat := now()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
		}
		registry.Lock()
		dirty := false
		for _, r := range registry.rows {
			if r.dirty {
				dirty = true
				break
			}
		}
		beat := !lastBeat.IsZero() && now().Sub(lastBeat) >= 30*time.Second
		registry.Unlock()
		if dirty && (lastFlush.IsZero() || now().Sub(lastFlush) >= 5*time.Second) {
			requestFlush(false)
			lastFlush = now()
		}
		if beat {
			touchActive()
			lastBeat = now()
		}
	}
}

func touchActive() {
	registry.Lock()
	for _, r := range registry.rows {
		if !r.dirty && r.State == "running" && r.LastRequestAt != "" && now().Sub(parseTime(r.LastRequestAt)) <= time.Hour {
			r.LastBeat = now().UTC().Format(time.RFC3339)
			r.dirty = true
			r.generation++
		}
	}
	registry.Unlock()
	requestFlush(false)
}

func cloneAgent(a *agent) *agent {
	if a == nil {
		return nil
	}
	c := *a
	return &c
}

func flush(force bool) {
	flushMu.Lock()
	defer flushMu.Unlock()
	lastFlushMu.Lock()
	throttled := !lastFlushAt.IsZero() && now().Sub(lastFlushAt) < 5*time.Second
	lastFlushMu.Unlock()
	if throttled && !force {
		return
	}
	dir := resolveDir()
	if dir == "" {
		failUnavailableFinalWrites()
		return
	}
	registry.Lock()
	rows := []*record{}
	for _, r := range registry.rows {
		if r.dirty {
			r.LastBeat = now().UTC().Format(time.RFC3339)
			c := *r
			c.Totals = cloneModel(r.Totals)
			c.Models = cloneModels(r.Models)
			c.Agents = cloneAgents(r.Agents)
			c.SlotsAtStart = copySlots(r.SlotsAtStart)
			rows = append(rows, &c)
		}
	}
	registry.Unlock()
	for _, r := range rows {
		b, e := json.Marshal(r)
		if e != nil {
			failFinalWrite(r)
			continue
		}
		if len(b) > snapshotBudget {
			b = compactSnapshot(r)
		}
		path := filepath.Join(dir, filename(launchCwd, r.identity))
		tmp := filepath.Join(dir, "."+filepath.Base(path)+".json.tmp")
		if os.MkdirAll(dir, 0o700) != nil {
			failFinalWrite(r)
			continue
		}
		if writeFile(tmp, b, 0o600) != nil {
			failFinalWrite(r)
			continue
		}
		if renameFile(tmp, path) != nil {
			failFinalWrite(r)
			continue
		}
		lastFlushMu.Lock()
		lastFlushAt = now()
		lastFlushMu.Unlock()
		registry.Lock()
		if current := registry.rows[r.identity]; current != nil && current.generation == r.generation {
			current.dirty = false
			if current.owner != nil && current.owner.closed.Load() && current.State == "stopped" {
				delete(registry.rows, r.identity)
			}
		}
		registry.Unlock()
	}
}

// maxFinalAttempts is how often the last state of a closed client is written
// before it is given up; a live row is retried for as long as it lives.
const maxFinalAttempts uint8 = 5

func isClosedFinal(r *record) bool {
	return r != nil && r.owner != nil && r.owner.closed.Load() && r.State == "stopped"
}

func failFinalWrite(r *record) {
	if !isClosedFinal(r) {
		return
	}
	registry.Lock()
	defer registry.Unlock()
	current := registry.rows[r.identity]
	if current == nil || current.generation != r.generation || !isClosedFinal(current) {
		return
	}
	current.finalAttempts++
	if current.finalAttempts >= maxFinalAttempts {
		delete(registry.rows, r.identity)
	}
}

func failUnavailableFinalWrites() {
	registry.Lock()
	defer registry.Unlock()
	for id, r := range registry.rows {
		if !isClosedFinal(r) {
			continue
		}
		r.finalAttempts++
		if r.finalAttempts >= maxFinalAttempts {
			delete(registry.rows, id)
		}
	}
}

const snapshotBudget = 16 * 1024

// Bind puts ctx under o; a nil owner leaves ctx as it is.
func (o *Owner) Bind(ctx context.Context) context.Context {
	if o == nil {
		return ctx
	}
	return WithOwner(ctx, o)
}

// Shutdown marks rows stopped and publishes final state within timeout.
// Every caller runs its own bounded wait; flush is serialised by flushMu.
func Shutdown(timeout time.Duration) {
	shutdownOwner("", timeout)
}

func shutdownOwner(ownerID string, timeout time.Duration) {
	if timeout < 0 {
		timeout = 0
	}
	registry.Lock()
	for _, r := range registry.rows {
		if r.ownerID != ownerID {
			continue
		}
		r.State = "stopped"
		r.dirty = true
		r.generation++
	}
	registry.Unlock()
	done := make(chan struct{})
	go func() {
		requestFlush(true)
		close(done)
	}()
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case <-done:
	case <-t.C:
	}
}

// Entry is a decoded snapshot plus live status.
type Entry struct {
	File          string            `json:"-"`
	Alive         bool              `json:"-"`
	State         string            `json:"-"`
	BeatAgeSec    int64             `json:"-"`
	Version       int               `json:"v"`
	PID           int               `json:"pid"`
	PPID          int               `json:"ppid"`
	Parent        string            `json:"parent"`
	ProcStart     string            `json:"proc_start"`
	LaunchCwd     string            `json:"launch_cwd"`
	Workspace     string            `json:"workspace"`
	Session       string            `json:"session"`
	StoredState   string            `json:"state"`
	StartedAt     string            `json:"started_at"`
	LastBeat      string            `json:"last_beat"`
	LastRequestAt string            `json:"last_request_at"`
	SlotsAtStart  map[string]string `json:"slots_at_start"`
	Totals        *model            `json:"totals"`
	Models        map[string]*model `json:"models"`
	Agents        []*agent          `json:"agents"`
	// RateLimitedUntil is the RFC3339 deadline of a pending provider
	// rate-limit wait; empty when not waiting.
	RateLimitedUntil string `json:"rate_limited_until,omitempty"`
}

// probeFn indirection lets tests stub the tri-state probe.
var probeFn = procinfo.Probe

var (
	startTimeFn  = procinfo.ProcessStartTime
	startTimesFn = procinfo.StartTimes
)

// processStatus tri-states liveness: dead/reused => stale, unknown => alive.
func processStatus(pid int, expected string) (alive, stale bool) {
	a, token, known := probeFn(pid)
	if !a {
		return false, true
	}
	if !known {
		return true, false
	}
	if expected != "" && token != "" && token != expected {
		return true, true
	}
	return true, false
}

func processAlive(pid int, expected string) bool {
	alive, stale := processStatus(pid, expected)
	return alive && !stale
}
