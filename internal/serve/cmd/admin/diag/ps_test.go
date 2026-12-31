// Tests for `rush ps`. Every snapshot file is produced by the heartbeat
// package's own writer API (RecordRequest/AddUsage/EndSession) so a format
// drift breaks these tests; files are only ever mutated afterwards by
// decode->edit->re-encode of a writer-produced file (never hand-written JSON).
//
// Revert-checks (one single-line production change each; the orchestrator
// runs the mutants, never this file):
//
//	TestPsEmptyDir: remove the len(rows)==0 early return in psFrameText —
//	  the table header would print instead of "no active rush processes".
//	TestPsNoRushDirCreated: make psRunE go through config.Load/createDotRushDir
//	  (or setupAppLite) — a .rush directory would appear in the cwd.
//	TestPsOneLiveRow: drop heartbeat.SetDirFunc(psHeartbeatDir) in psRunE —
//	  ReadAll would resolve an unset dir and no row would render.
//	TestPsStoppedAndStaleHiddenByDefault: make psRowVisibleByDefault return
//	  true for stopped rows unconditionally — the 20-minute-old stopped row
//	  and the stale row would leak into the default view.
//	TestPsStoppedAndStaleShownWithAll: drop the !showAll branch in
//	  filterPsRows — --all would show nothing extra.
//	TestPsIdleAfterTwoMinutesQuiet: change psIdleAfterSec below the seeded
//	  quiet period — the row would render as running instead of idle.
//	TestPsModelFilterIsCaseInsensitive: drop strings.ToLower in
//	  psRowMatchesModel — the uppercase filter would match nothing.
//	TestPsJSONStableKeys: rename any psJSONDoc/psJSONEntry json tag — the
//	  decode of the stable keys would fail.
//	TestPsStaleModelCauseSessionOverride: make psStaleCause return
//	  psCauseSlotAtStart unconditionally — the wrong cause would render.
//	TestPsStaleModelCauseSlotAtStart: break psSlotAtStartFor's value match —
//	  the cause would degrade to session-override.
//	TestPsStaleModelCausePerCall: remove the len(sources) branch in
//	  psStaleCause — the cause would degrade to session-override.
//	TestPsStaleModelAbsentWhenSlotMatches: remove the current-slot skip in
//	  psStaleModels — matching rows would wrongly flag.
//	TestPsPurposeLinesOnlyWhenMultiple: drop the len(r.purposes)>1 guard in
//	  psFrameText — single-purpose rows would print a split line.
//	TestPsFooterSumsRows: make psSummaryRows aggregate a single row (e.g.
//	  rows[:1]) — the per-model totals would stop summing.
//	TestPsSlotsUnreadableStillSucceeds: make psRunE fail when
//	  readPsSlots returns known=false — the command would error instead of
//	  degrading to "slots unknown".
//	TestPsWatchFrameDirect: break psFrameText (drop the footer or the
//	  STALE-MODEL column) — the single rendered frame would be incomplete.
package diag

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/session/heartbeat"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// psIsolateEnv points all three real global paths at throwaway directories
// (heartbeat dir, global data, global config) and chdirs into a fresh
// workspace-less temp dir so `rush ps` must work without either.
func psIsolateEnv(t *testing.T) (hbDir, dataDir string) {
	t.Helper()
	tmp := t.TempDir()
	hbDir = filepath.Join(tmp, "heartbeat")
	dataDir = filepath.Join(tmp, "data")
	require.NoError(t, os.MkdirAll(hbDir, 0o755))
	require.NoError(t, os.MkdirAll(dataDir, 0o755))
	t.Setenv("RUSH_HEARTBEAT_DIR", hbDir)
	heartbeat.ResetForTest()
	t.Cleanup(heartbeat.ResetForTest)
	t.Setenv("RUSH_GLOBAL_DATA", dataDir)
	t.Setenv("RUSH_GLOBAL_CONFIG", filepath.Join(tmp, "config"))
	t.Chdir(t.TempDir())
	return hbDir, dataDir
}

// psCtx builds attribution for a unique root session. An empty source keeps
// the model's Sources list empty (session-override territory).
func psCtx(session, source string, purpose heartbeat.Purpose) context.Context {
	return heartbeat.WithContext(context.Background(), heartbeat.Context{
		RootSessionID: session,
		Purpose:       purpose,
		Role:          "smart",
		Source:        source,
	})
}

// psSeedLiveRow records one request plus usage for the session and waits
// for the writer's background flush to publish the snapshot.
func psSeedLiveRow(t *testing.T, hbDir, session, provider, model, source string, purpose heartbeat.Purpose) string {
	t.Helper()
	ctx := psCtx(session, source, purpose)
	heartbeat.RecordRequest(ctx, provider, model, nil)
	heartbeat.AddUsage(ctx, provider, model, heartbeat.Usage{Input: 1000, Output: 250, CostUSD: 0.01})
	// Publish now: the writer's 5 s throttle would make each seed wait up to ~10 s.
	heartbeat.FlushForTest()
	return psSnapshotForSession(t, hbDir, session)
}

// psSeedStoppedRow records a request then ends the session, which marks the
// row stopped and force-flushes it.
func psSeedStoppedRow(t *testing.T, hbDir, session, provider, model string) string {
	t.Helper()
	ctx := psCtx(session, "", heartbeat.PurposeTurn)
	heartbeat.RecordRequest(ctx, provider, model, nil)
	heartbeat.EndSession(session)
	return psSnapshotForSession(t, hbDir, session)
}

// psSnapshotForSession returns the snapshot path whose session field equals
// session, so later rewrites never touch another row's file.
func psSnapshotForSession(t *testing.T, dir, session string) string {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		for _, f := range entries {
			name := f.Name()
			if strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".json") {
				continue
			}
			data, rerr := os.ReadFile(filepath.Join(dir, name))
			if rerr != nil {
				continue
			}
			var doc struct {
				Session string `json:"session"`
			}
			if json.Unmarshal(data, &doc) == nil && doc.Session == session {
				return filepath.Join(dir, name)
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for the snapshot of session %s in %s", session, dir)
	return ""
}

// psWaitRequests waits until the session's published snapshot counts n
// requests: the writer flushes asynchronously, ps reads only files.
func psWaitRequests(t *testing.T, hbDir, session string, n int64) {
	t.Helper()
	heartbeat.FlushForTest()
	path := psSnapshotForSession(t, hbDir, session)
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		var doc struct {
			Totals struct {
				Requests int64 `json:"requests"`
			} `json:"totals"`
		}
		if data, err := os.ReadFile(path); err == nil && json.Unmarshal(data, &doc) == nil && doc.Totals.Requests >= n {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d requests in the snapshot of %s", n, session)
}

// psRewriteEntry decodes a writer-produced snapshot, applies mutate, and
// re-encodes it in place — so everything except the mutated keys stays in
// the package's real on-disk format.
func psRewriteEntry(t *testing.T, path string, mutate func(doc map[string]any)) {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var doc map[string]any
	require.NoError(t, json.Unmarshal(data, &doc))
	mutate(doc)
	b, err := json.Marshal(doc)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, b, 0o600))
}

// psWriteSettings seeds the global settings file with the given slots.
func psWriteSettings(t *testing.T, dataDir string, slots map[string]psSlotModel) {
	t.Helper()
	b, err := json.Marshal(map[string]any{"models": slots})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dataDir, "rush.json"), b, 0o644))
}

// resetPsFlags resets the shared psCmd flag values AND their Changed state
// between runs (cobra commands are package-level vars).
func resetPsFlags(t *testing.T) {
	t.Helper()
	for _, fl := range []string{"watch", "json", "model", "all"} {
		if f := psCmd.Flags().Lookup(fl); f != nil {
			_ = f.Value.Set(f.DefValue)
			f.Changed = false
		}
	}
	psCmd.SetArgs(nil)
}

// runPsCmd drives `rush ps` through the real root command with stdout
// captured, resetting flags around the run.
func runPsCmd(t *testing.T, args ...string) (string, error) {
	root := NewPsCmd()
	t.Helper()
	resetPsFlags(t)
	var buf bytes.Buffer
	oldOut := os.Stdout
	r, w, err := os.Pipe()
	require.NoError(t, err)
	os.Stdout = w
	done := make(chan struct{})
	go func() { _, _ = io.Copy(&buf, r); close(done) }()
	t.Cleanup(func() {
		root.SetArgs(nil)
		resetPsFlags(t)
	})
	root.SetArgs(args)
	runErr := root.Execute()
	_ = w.Close()
	os.Stdout = oldOut
	<-done
	return buf.String(), runErr
}

func TestPsEmptyDir(t *testing.T) {
	psIsolateEnv(t)
	out, err := runPsCmd(t)
	require.NoError(t, err)
	assert.Contains(t, out, "no active rush processes")
}

// TestPsNoRushDirCreated proves `rush ps` opens neither the sessions DB nor
// the workspace store: run from a bare cwd, it must leave no .rush behind.
func TestPsNoRushDirCreated(t *testing.T) {
	psIsolateEnv(t)
	_, err := runPsCmd(t)
	require.NoError(t, err)
	_, statErr := os.Stat(filepath.Join(mustCwd(t), ".rush"))
	require.True(t, os.IsNotExist(statErr), "ps must not create a .rush directory in the cwd")
}

func mustCwd(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	require.NoError(t, err)
	return wd
}

func TestPsOneLiveRow(t *testing.T) {
	hbDir, _ := psIsolateEnv(t)
	psSeedLiveRow(t, hbDir, "ps-t-live1", "prov", "m-live", "", heartbeat.PurposeTurn)
	out, err := runPsCmd(t)
	require.NoError(t, err)
	assert.Contains(t, out, "running")
	assert.Contains(t, out, "m-live")
	assert.Contains(t, out, "ps-t-liv")
	assert.Contains(t, out, "MODELS (shown rows)")
	assert.Contains(t, out, "SLOTS: unknown")
	assert.NotContains(t, out, "slot@start")
}

// Revert-check: pass showAll=true to psScanFunc.
func TestPsCountsOldSnapshotsOfEndedProcesses(t *testing.T) {
	hbDir, _ := psIsolateEnv(t)
	psSeedLiveRow(t, hbDir, "ps-t-live2", "prov", "m-live", "", heartbeat.PurposeTurn)
	old := time.Now().Add(-time.Hour)
	for i := range 3 {
		path := filepath.Join(hbDir, fmt.Sprintf("dir-12345678--old%d-12345678--4000000000.json", i))
		require.NoError(t, os.WriteFile(path, []byte(`{"pid":4000000000,"last_beat":"2026-01-01T00:00:00Z"}`), 0o600))
		require.NoError(t, os.Chtimes(path, old, old))
	}
	out, err := runPsCmd(t)
	require.NoError(t, err)
	require.Contains(t, out, "m-live")
	require.Contains(t, out, "3 old snapshot(s) of ended processes not read; rerun with --all")
	out, err = runPsCmd(t, "--all")
	require.NoError(t, err)
	require.NotContains(t, out, "not read")
}

func TestPsStoppedAndStaleHiddenByDefault(t *testing.T) {
	hbDir, _ := psIsolateEnv(t)
	psSeedLiveRow(t, hbDir, "ps-t-a-live", "prov", "m-alpha", "", heartbeat.PurposeTurn)
	psSeedStoppedRow(t, hbDir, "ps-t-b-stop", "prov", "m-beta")
	oldStop := psSeedStoppedRow(t, hbDir, "ps-t-c-old", "prov", "m-gamma")
	psRewriteEntry(t, oldStop, func(doc map[string]any) {
		doc["last_beat"] = time.Now().Add(-20 * time.Minute).UTC().Format(time.RFC3339)
	})
	stale := psSeedLiveRow(t, hbDir, "ps-t-d-stale", "prov", "m-delta", "", heartbeat.PurposeTurn)
	psRewriteEntry(t, stale, func(doc map[string]any) {
		doc["pid"] = float64(4000000000)
	})
	out, err := runPsCmd(t)
	require.NoError(t, err)
	assert.Contains(t, out, "m-alpha", "the live row must show by default")
	assert.Contains(t, out, "m-beta", "a freshly stopped row shows within the default window")
	assert.Contains(t, out, "2 row(s) hidden")
	assert.NotContains(t, out, "m-gamma", "a 20-minute-old stopped row must be hidden")
	assert.NotContains(t, out, "m-delta", "a stale row must be hidden")
}

func TestPsStoppedAndStaleShownWithAll(t *testing.T) {
	hbDir, _ := psIsolateEnv(t)
	psSeedLiveRow(t, hbDir, "ps-t-a2-live", "prov", "m-alpha2", "", heartbeat.PurposeTurn)
	psSeedStoppedRow(t, hbDir, "ps-t-b2-stop", "prov", "m-beta2")
	oldStop := psSeedStoppedRow(t, hbDir, "ps-t-c2-old", "prov", "m-gamma2")
	psRewriteEntry(t, oldStop, func(doc map[string]any) {
		doc["last_beat"] = time.Now().Add(-20 * time.Minute).UTC().Format(time.RFC3339)
	})
	stale := psSeedLiveRow(t, hbDir, "ps-t-d2-stale", "prov", "m-delta2", "", heartbeat.PurposeTurn)
	psRewriteEntry(t, stale, func(doc map[string]any) {
		doc["pid"] = float64(4000000000)
	})
	out, err := runPsCmd(t, "--all")
	require.NoError(t, err)
	for _, model := range []string{"m-alpha2", "m-beta2", "m-gamma2", "m-delta2"} {
		assert.Contains(t, out, model, "--all must show %s", model)
	}
	assert.Contains(t, out, "stale")
	assert.Contains(t, out, "stopped")
}

func TestPsIdleAfterTwoMinutesQuiet(t *testing.T) {
	hbDir, _ := psIsolateEnv(t)
	p := psSeedLiveRow(t, hbDir, "ps-t-idle", "prov", "m-idle", "", heartbeat.PurposeTurn)
	psRewriteEntry(t, p, func(doc map[string]any) {
		doc["last_request_at"] = time.Now().Add(-5 * time.Minute).UTC().Format(time.RFC3339)
	})
	out, err := runPsCmd(t, "--model", "m-idle")
	require.NoError(t, err)
	assert.Contains(t, out, "idle")
}

func TestPsModelFilterIsCaseInsensitive(t *testing.T) {
	hbDir, _ := psIsolateEnv(t)
	psSeedLiveRow(t, hbDir, "ps-t-f1", "prov", "m-alpha", "", heartbeat.PurposeTurn)
	psSeedLiveRow(t, hbDir, "ps-t-f2", "ant", "m-claude", "", heartbeat.PurposeTurn)
	out, err := runPsCmd(t, "--model", "M-AL")
	require.NoError(t, err)
	assert.Contains(t, out, "m-alpha")
	assert.NotContains(t, out, "m-claude", "the filtered-out row must not render")
}

func TestPsJSONStableKeys(t *testing.T) {
	hbDir, dataDir := psIsolateEnv(t)
	psSeedLiveRow(t, hbDir, "ps-t-json", "prov", "m-live", "", heartbeat.PurposeTurn)
	psWriteSettings(t, dataDir, map[string]psSlotModel{
		"smart": {Provider: "prov", Model: "m-live"},
	})
	out, err := runPsCmd(t, "--json")
	require.NoError(t, err)
	var doc struct {
		SlotsKnown bool           `json:"slots_known"`
		Slots      map[string]any `json:"slots"`
		Entries    []struct {
			PID        int    `json:"pid"`
			State      string `json:"state"`
			Session    string `json:"session"`
			BeatAgeSec int64  `json:"beat_age_sec"`
			Totals     struct {
				Requests int64 `json:"requests"`
			} `json:"totals"`
			Models []struct {
				Provider string         `json:"provider"`
				Model    string         `json:"model"`
				Purposes map[string]any `json:"purposes"`
			} `json:"models"`
			StaleModels []any `json:"stale_models"`
			Agents      []any `json:"agents"`
		} `json:"entries"`
		Summary []struct {
			Model    string `json:"model"`
			Live     int    `json:"live"`
			Requests int64  `json:"requests"`
			LastAt   string `json:"last_at"`
		} `json:"summary"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &doc))
	assert.True(t, doc.SlotsKnown)
	require.Contains(t, doc.Slots, "smart")
	require.NotNil(t, doc.Slots["smart"])
	// Match this test's session explicitly: the heartbeat worker may have
	// re-flushed older tests' rows into this dir mid-run.
	var e *struct {
		PID        int    `json:"pid"`
		State      string `json:"state"`
		Session    string `json:"session"`
		BeatAgeSec int64  `json:"beat_age_sec"`
		Totals     struct {
			Requests int64 `json:"requests"`
		} `json:"totals"`
		Models []struct {
			Provider string         `json:"provider"`
			Model    string         `json:"model"`
			Purposes map[string]any `json:"purposes"`
		} `json:"models"`
		StaleModels []any `json:"stale_models"`
		Agents      []any `json:"agents"`
	}
	for i := range doc.Entries {
		if doc.Entries[i].Session == "ps-t-json" {
			require.Nil(t, e, "session must appear exactly once")
			e = &doc.Entries[i]
		}
	}
	require.NotNil(t, e, "this test's session must be present")
	assert.Equal(t, "running", e.State)
	assert.Equal(t, int64(1), e.Totals.Requests)
	require.Len(t, e.Models, 1)
	assert.Equal(t, "prov", e.Models[0].Provider)
	assert.Equal(t, "m-live", e.Models[0].Model)
	assert.Contains(t, e.Models[0].Purposes, "turn")
	assert.Empty(t, e.StaleModels, "the row's model matches the current smart slot")
	var sum *struct {
		Model    string `json:"model"`
		Live     int    `json:"live"`
		Requests int64  `json:"requests"`
		LastAt   string `json:"last_at"`
	}
	for i := range doc.Summary {
		if doc.Summary[i].Model == "prov/m-live" {
			require.Nil(t, sum, "model must appear exactly once in the summary")
			sum = &doc.Summary[i]
		}
	}
	require.NotNil(t, sum, "the model must be summarised")
	assert.Equal(t, 1, sum.Live)
	assert.Equal(t, int64(1), sum.Requests)
	assert.NotEmpty(t, sum.LastAt)
}

func TestPsStaleModelCauseSessionOverride(t *testing.T) {
	hbDir, dataDir := psIsolateEnv(t)
	psWriteSettings(t, dataDir, map[string]psSlotModel{
		"smart": {Provider: "prov", Model: "m-other"},
	})
	psSeedLiveRow(t, hbDir, "ps-t-ovr", "prov", "m-solo", "", heartbeat.PurposeTurn)
	// --model scopes the assertions to this test's row: the heartbeat worker
	// re-flushes earlier tests' rows into whatever dir is current.
	out, err := runPsCmd(t, "--model", "m-solo")
	require.NoError(t, err)
	assert.Contains(t, out, "session-override")
	assert.NotContains(t, out, "slot@start")
	assert.NotContains(t, out, "per-call")
}

func TestPsStaleModelCausePerCall(t *testing.T) {
	hbDir, dataDir := psIsolateEnv(t)
	psWriteSettings(t, dataDir, map[string]psSlotModel{
		"smart": {Provider: "prov", Model: "m-other"},
	})
	psSeedLiveRow(t, hbDir, "ps-t-pc", "prov", "m-pc", "title", heartbeat.PurposeTitle)
	out, err := runPsCmd(t, "--model", "m-pc")
	require.NoError(t, err)
	assert.Contains(t, out, "per-call")
	assert.NotContains(t, out, "slot@start")
	assert.NotContains(t, out, "session-override")
}

func TestPsStaleModelAbsentWhenSlotMatches(t *testing.T) {
	hbDir, dataDir := psIsolateEnv(t)
	psWriteSettings(t, dataDir, map[string]psSlotModel{
		"smart": {Provider: "prov", Model: "m-match"},
	})
	psSeedLiveRow(t, hbDir, "ps-t-match", "prov", "m-match", "", heartbeat.PurposeTurn)
	// A dead row with an odd model must not flag either: only live rows do.
	psSeedStoppedRow(t, hbDir, "ps-t-dead", "prov", "m-odd")
	out, err := runPsCmd(t, "--model", "m-match")
	require.NoError(t, err)
	assert.NotContains(t, out, "session-override")
	assert.NotContains(t, out, "slot@start")
	assert.NotContains(t, out, "per-call")
	out, err = runPsCmd(t, "--model", "m-odd")
	require.NoError(t, err)
	assert.NotContains(t, out, "session-override")
	assert.NotContains(t, out, "slot@start")
	assert.NotContains(t, out, "per-call")
}

func TestPsPurposeLinesOnlyWhenMultiple(t *testing.T) {
	hbDir, _ := psIsolateEnv(t)
	psSeedLiveRow(t, hbDir, "ps-t-p1", "prov", "m-one", "", heartbeat.PurposeTurn)
	out, err := runPsCmd(t, "--model", "m-one")
	require.NoError(t, err)
	assert.NotContains(t, out, "turn ", "a single-purpose row must not print a split line")

	psSeedLiveRow(t, hbDir, "ps-t-p2", "prov", "m-two", "title", heartbeat.PurposeTitle)
	heartbeat.RecordRequest(psCtx("ps-t-p2", "", heartbeat.PurposeTurn), "prov", "m-two", nil)
	psWaitRequests(t, hbDir, "ps-t-p2", 2)
	out, err = runPsCmd(t, "--model", "m-two")
	require.NoError(t, err)
	assert.Contains(t, out, "title 1req")
	assert.Contains(t, out, "turn 1req")
}

func TestPsFooterSumsRows(t *testing.T) {
	hbDir, _ := psIsolateEnv(t)
	psSeedLiveRow(t, hbDir, "ps-t-s1", "prov", "m-sum", "", heartbeat.PurposeTurn)
	psSeedLiveRow(t, hbDir, "ps-t-s2", "prov", "m-sum", "", heartbeat.PurposeTurn)
	out, err := runPsCmd(t)
	require.NoError(t, err)
	// Each row: 1 request and 1250 tokens → summed: 2 requests, 2.5k tokens.
	assert.Regexp(t, `(?m)^prov/m-sum\s+2\s+2\s`, out)
	assert.Contains(t, out, "2.5k")
}

func TestPsSlotsUnreadableStillSucceeds(t *testing.T) {
	psIsolateEnv(t)
	out, err := runPsCmd(t, "--json")
	require.NoError(t, err)
	var doc struct {
		SlotsKnown bool           `json:"slots_known"`
		Slots      map[string]any `json:"slots"`
		Entries    []any          `json:"entries"`
		Summary    []any          `json:"summary"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &doc))
	assert.False(t, doc.SlotsKnown, "a missing settings file must degrade to slots unknown")
	assert.Nil(t, doc.Slots)
	assert.NotNil(t, doc.Entries)
	assert.NotNil(t, doc.Summary)
}

func TestPsWatchFrameDirect(t *testing.T) {
	row := psRow{
		entry:      heartbeat.Entry{PID: 42, Session: "sess-1234", LaunchCwd: filepath.Join("machine", "dir")},
		state:      "running",
		beatAgeSec: 5,
		modelKey:   "prov/m-x",
		requests:   3,
		tokens:     1500,
		costUSD:    0.5,
		roles:      []string{"smart"},
		purposes: []psPurpose{
			{Name: "turn", Requests: 2, Tokens: 900, CostUSD: 0.3},
			{Name: "title", Requests: 1, Tokens: 600, CostUSD: 0.2},
		},
	}
	frame := psFrameText([]psRow{row}, 0, psSlots{known: true, bySlot: map[string]psSlotModel{
		"smart": {Provider: "prov", Model: "m-x"},
	}}, time.Now())
	assert.Regexp(t, `STATE\s+AGE\s+MODEL`, frame)
	assert.Contains(t, frame, "running")
	assert.Contains(t, frame, "prov/m-x")
	assert.Contains(t, frame, "title 1req 600 tok $0.2000", "two purposes must print the split lines")
	assert.Contains(t, frame, "MODELS (shown rows)")
	assert.Contains(t, frame, "SLOTS: smart=prov/m-x")
	assert.Contains(t, frame, "42")

	one := row
	one.purposes = row.purposes[:1]
	frame = psFrameText([]psRow{one}, 0, psSlots{}, time.Now())
	assert.NotContains(t, frame, "turn ", "a single-purpose row must not print a split line")
	assert.Contains(t, frame, "SLOTS: unknown")
}

// TestPsStaleModelCauseSlotAtStart seeds slots_at_start through the real
// writer path (heartbeat.Init) so the slot value format is the package's
// own. Kept LAST in this file: Init re-dirties every registry row, and
// those rows flush into whatever heartbeat dir is current, so earlier
// tests must not run after it (they scope with --model regardless).
func TestPsStaleModelCauseSlotAtStart(t *testing.T) {
	hbDir, dataDir := psIsolateEnv(t)
	heartbeat.Init("ps-t-ws", map[string]string{"smart": "prov/m-atstart"})
	psSeedLiveRow(t, hbDir, "ps-t-atstart", "prov", "m-atstart", "", heartbeat.PurposeTurn)
	psWriteSettings(t, dataDir, map[string]psSlotModel{
		"smart": {Provider: "prov", Model: "m-current"},
	})
	out, err := runPsCmd(t, "--model", "m-atstart")
	require.NoError(t, err)
	assert.Contains(t, out, "slot@start")
	assert.Contains(t, out, "smart:slot@start")
	assert.NotContains(t, out, "session-override")
}

// TestPsHelp_ScopeAndCrossStorePointer pins the help-only change: `rush ps`
// documents that it lists process-heartbeat rows from the global heartbeat
// dir (not the sessions DB) and points operators at
// "rush sessions list --all-stores" for a cross-store session listing.
func TestPsHelp_ScopeAndCrossStorePointer(t *testing.T) {
	t.Parallel()
	help := psCmd.Long
	require.Contains(t, help, "last 10 minutes")
	require.Contains(t, help, "heartbeat", "help must state the heartbeat scope")
	require.Contains(t, help, "sessions list --all-stores",
		"help must point at the cross-store session listing")
	require.NotContains(t, help, "cannot map",
		"the unmeasured causal clause must not be asserted in the help")
	require.NotContains(t, help, "does not appear",
		"the help must not claim a causal reason for missing sessions")
}

func psLiveEntry(session string, pid int) heartbeat.Entry {
	return heartbeat.Entry{
		Session:       session,
		PID:           pid,
		Alive:         true,
		State:         "running",
		LastRequestAt: time.Now().UTC().Format(time.RFC3339),
	}
}

func psAwait[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatalf("deadlock guard fired waiting for %s", what)
		var zero T
		return zero
	}
}

// psAttemptDone fences on a source's in-flight attempt: nil means it
// already completed; otherwise block on its done channel (guarded).
func psAttemptDone(t *testing.T, s *psSource, what string) {
	t.Helper()
	s.mu.Lock()
	a := s.attempt
	s.mu.Unlock()
	if a == nil {
		return
	}
	psAwait(t, a.done, what)
}

func psSmartSlot(t *testing.T, f psFrame) string {
	t.Helper()
	m, ok := f.slots.bySlot["smart"]
	require.True(t, ok, "smart slot must be present")
	return m.Model
}

func TestPsLoadFrameFlakySourceThenHealthy(t *testing.T) {
	var mu sync.Mutex
	hbAttempts, slAttempts := 0, 0
	published := make(chan struct{})
	slReady := make(chan struct{})
	var releaseOnce sync.Once
	release := make(chan struct{})
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })

	hb := newPsSource(func(ctx context.Context, publish func(psSourceOut)) {
		mu.Lock()
		hbAttempts++
		n := hbAttempts
		mu.Unlock()
		if n == 1 {
			publish(psSourceOut{entries: []heartbeat.Entry{psLiveEntry("ps-wedge", 4321)}})
			close(published)
			<-release // wedged: ignores ctx, only the gate frees the worker
		}
		publish(psSourceOut{entries: []heartbeat.Entry{
			psLiveEntry("ps-wedge", 4321),
			psLiveEntry("ps-healthy", 4322),
		}})
	})
	sl := newPsSource(func(ctx context.Context, publish func(psSourceOut)) {
		mu.Lock()
		slAttempts++
		n := slAttempts
		mu.Unlock()
		publish(psSourceOut{slots: psSlots{known: true, bySlot: map[string]psSlotModel{
			"smart": {Provider: "prov", Model: fmt.Sprintf("m-slot-%d", n)},
		}}})
		if n == 1 {
			close(slReady)
		}
	})

	f1c := make(chan psFrame, 1)
	go func() { f1c <- psLoadFrame(context.Background(), hb, sl, true, "") }()
	psAwait(t, published, "heartbeat prefix")
	psAwait(t, slReady, "first slots result")
	psAttemptDone(t, sl, "first slots attempt")

	f1 := psAwait(t, f1c, "wedged frame")
	require.Len(t, f1.rows, 1, "the wedged attempt must still contribute its prefix")
	assert.Equal(t, "ps-wedge", f1.rows[0].entry.Session)
	assert.True(t, f1.slots.known, "slots must be delivered despite the heartbeat wedge")
	assert.Equal(t, "m-slot-1", psSmartSlot(t, f1))
	assert.Contains(t, strings.Join(f1.warnings, "\n"), "heartbeat incomplete")
	var hbSkip bool
	for _, s := range f1.skips {
		if s.Source == "heartbeat" && s.Reason != "" {
			hbSkip = true
		}
	}
	assert.True(t, hbSkip, "the wedged frame must carry a heartbeat skip reason")

	f2 := psLoadFrame(context.Background(), hb, sl, true, "")
	assert.Empty(t, f2.rows, "a stuck attempt must not serve stale rows")
	assert.Contains(t, strings.Join(f2.warnings, "\n"), "previous heartbeat scan still running")
	assert.True(t, f2.slots.known, "slots must stay healthy with the heartbeat omitted")
	assert.Equal(t, "m-slot-2", psSmartSlot(t, f2), "each frame must get a fresh slots result")

	releaseOnce.Do(func() { close(release) })
	psAttemptDone(t, hb, "wedged heartbeat attempt")

	f3 := psLoadFrame(context.Background(), hb, sl, true, "")
	require.Len(t, f3.rows, 2)
	sessions := []string{f3.rows[0].entry.Session, f3.rows[1].entry.Session}
	assert.Contains(t, sessions, "ps-wedge")
	assert.Contains(t, sessions, "ps-healthy")
	assert.Empty(t, f3.warnings)
	assert.True(t, f3.slots.known)
	assert.Equal(t, "m-slot-3", psSmartSlot(t, f3))

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, 2, hbAttempts, "no duplicate heartbeat worker attempts")
}

func TestPsPartialScanNotDefinitiveNoActive(t *testing.T) {
	hb := psSourceOut{err: errors.New("heartbeat scan failed"), entries: nil}
	sl := psSourceOut{slots: psSlots{known: true, bySlot: map[string]psSlotModel{
		"smart": {Provider: "prov", Model: "m-slot"},
	}}}
	frame := psBuildFrame(hb, sl, true, "")
	text := psFrameFullText(frame)
	assert.Contains(t, text, "no active rush processes (listing incomplete)",
		"an empty listing after a scan failure must be marked incomplete")
	assert.Contains(t, text, "note: heartbeat incomplete")
	assert.Contains(t, text, "SLOTS: smart=prov/m-slot",
		"healthy slots must survive an empty heartbeat")

	var buf bytes.Buffer
	require.NoError(t, psEncodeJSON(&buf, frame.rows, frame.slots, frame.skips, frame.requestWaiters))
	var doc struct {
		SlotsKnown bool         `json:"slots_known"`
		Entries    []any        `json:"entries"`
		Skipped    []psJSONSkip `json:"skipped"`
	}
	require.NoError(t, json.Unmarshal(buf.Bytes(), &doc))
	assert.True(t, doc.SlotsKnown, "known slots must be reported even on scan failure")
	assert.Empty(t, doc.Entries)
	require.NotEmpty(t, doc.Skipped,
		"a scan failure must be reported as a skip, not omitted")
	var hbSkip *psJSONSkip
	for i := range doc.Skipped {
		if doc.Skipped[i].Source == "heartbeat" {
			require.Nil(t, hbSkip, "heartbeat skip must appear exactly once")
			hbSkip = &doc.Skipped[i]
		}
	}
	require.NotNil(t, hbSkip, "a heartbeat-source skip must be present")
	assert.NotEmpty(t, hbSkip.Reason,
		"the skip must state a reason, not just that something was skipped")
}

type psGatedWriter struct {
	entered chan struct{}
	release chan struct{}
}

func (g *psGatedWriter) Write(p []byte) (int, error) {
	g.entered <- struct{}{}
	<-g.release
	return len(p), nil
}

func TestPsWriteOutBlockedWriterProductionTimeout(t *testing.T) {
	gw := &psGatedWriter{entered: make(chan struct{}, 1), release: make(chan struct{})}
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(gw.release) }) }
	t.Cleanup(unblock) // the gated writer goroutine must finish even on t.Fatal

	assert.NoError(t, psWriteOut(context.Background(), gw, ""),
		"empty output must return without touching the writer")
	select {
	case <-gw.entered:
		t.Fatal("empty output must not enter the writer")
	default:
	}

	done := make(chan error, 1)
	go func() { done <- psWriteOut(context.Background(), gw, "frame") }()
	psAwait(t, gw.entered, "writer entry")
	err := psAwait(t, done, "psWriteOut result after the production write timeout")
	require.ErrorContains(t, err, "did not finish within",
		"a blocked sink must hit the production write timeout, not hang")
	unblock()
}

func TestPsLoadFrameBlockedSlotsKeepsRows(t *testing.T) {
	var releaseOnce sync.Once
	release := make(chan struct{})
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	hb := newPsSource(func(ctx context.Context, publish func(psSourceOut)) {
		publish(psSourceOut{entries: []heartbeat.Entry{psLiveEntry("ps-slot-inv", 4331)}})
	})
	sl := newPsSource(func(ctx context.Context, publish func(psSourceOut)) {
		<-release
		publish(psSourceOut{slots: psSlots{known: true, bySlot: map[string]psSlotModel{
			"smart": {Provider: "prov", Model: "m-late"},
		}}})
	})
	f1c := make(chan psFrame, 1)
	go func() { f1c <- psLoadFrame(context.Background(), hb, sl, true, "") }()
	f := psAwait(t, f1c, "frame with a blocked slot lookup")
	require.Len(t, f.rows, 1, "healthy heartbeat rows must survive a blocked slot lookup")
	assert.False(t, f.slots.known, "a blocked slot lookup must degrade to slots unknown")
	assert.Contains(t, strings.Join(f.warnings, "\n"), "slots unavailable")
	assert.True(t, slices.ContainsFunc(f.skips, func(s psJSONSkip) bool { return s.Source == "slots" && s.Reason != "" }), "the blocked slot lookup must carry a slots skip reason")
}

func TestPsRefreshRenderGateFallbackJSONSkip(t *testing.T) {
	var releaseOnce sync.Once
	release := make(chan struct{})
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	entered := make(chan struct{})
	saved := psRenderFunc
	t.Cleanup(func() { unblock(); psRenderFunc = saved })
	psRenderFunc = func(f psFrame, asJSON bool) (string, error) {
		close(entered)
		<-release
		return psRenderFrame(f, asJSON)
	}
	hb := newPsSource(func(ctx context.Context, publish func(psSourceOut)) {
		publish(psSourceOut{entries: []heartbeat.Entry{psLiveEntry("ps-render-skip", 4341)}})
	})
	sl := newPsSource(func(ctx context.Context, publish func(psSourceOut)) {})
	var b bytes.Buffer
	r := newPsRenderer()
	errc := make(chan error, 1)
	go func() { errc <- psRefresh(context.Background(), &b, hb, sl, true, "", true, false, r) }()
	psAwait(t, entered, "gated render entry")
	require.NoError(t, psAwait(t, errc, "bounded refresh with a gated render"))
	unblock()
	r.mu.Lock()
	pending := r.pending
	r.mu.Unlock()
	if pending != nil {
		psAwait(t, pending, "gated renderer goroutine exit")
	}
	var doc struct {
		Entries []any        `json:"entries"`
		Skipped []psJSONSkip `json:"skipped"`
	}
	require.NoError(t, json.Unmarshal(b.Bytes(), &doc))
	assert.Empty(t, doc.Entries, "an overridden render must hold back rows")
	assert.True(t, slices.ContainsFunc(doc.Skipped, func(s psJSONSkip) bool { return s.Source == "render" && s.Reason != "" }), "the fallback JSON must carry a render skip reason")
}

func TestPsScanSourceRetentionCompactTable(t *testing.T) {
	psIsolateEnv(t)
	now := time.Now().UTC().Format(time.RFC3339)
	soon := time.Now().Add(time.Minute).UTC().Format(time.RFC3339)
	psEntry := func(t *testing.T, pid int, session, state, beat, model string, alive bool) heartbeat.Entry {
		var e heartbeat.Entry
		require.NoError(t, json.Unmarshal([]byte(fmt.Sprintf(
			`{"pid":%d,"session":"%s","state":"%s","last_beat":"%s","models":{"prov/%[5]s":{"provider":"prov","model":"%[5]s"}}}`,
			pid, session, state, beat, model)), &e))
		e.Alive = alive
		e.State = "running"
		return e
	}
	saved := psScanFunc
	t.Cleanup(func() { psScanFunc = saved })
	var entries []heartbeat.Entry
	psScanFunc = func(ctx context.Context, dir string, showAll bool, visit func(heartbeat.Entry), skip, hidden func()) error {
		for _, e := range entries {
			visit(e)
		}
		return nil
	}
	for _, c := range []struct {
		name     string
		showAll  bool
		model    string
		beat     string
		alive    bool
		wantLen  int
		wantOver int
	}{
		{"old-stopped-default", false, "", "2020-01-01T00:00:00Z", false, 1, 0},
		{"live-filtered", false, "m-wanted", now, true, 1, 0},
		{"recent-stopped-all", true, "", soon, false, psMaxRows, 1},
	} {
		state := "running"
		if !c.alive {
			state = "stopped"
		}
		entries = nil
		for i := 0; i < psMaxRows; i++ {
			entries = append(entries, psEntry(t, 100+i, fmt.Sprintf("s-block-%d", i), state, c.beat, "m-block", c.alive))
		}
		entries = append(entries, psEntry(t, 7, "s-wanted", "running", now, "m-wanted", true))
		var out psSourceOut
		psScanSource(c.showAll, c.model)(context.Background(), func(o psSourceOut) { out = o })
		assert.True(t, slices.ContainsFunc(out.entries, func(e heartbeat.Entry) bool { return e.PID == 7 }), c.name+": the fresh wanted row must be retained")
		assert.Equal(t, c.wantOver, out.rowCapOver, c.name+": cap omission count")
		assert.Len(t, out.entries, c.wantLen, c.name+": retained row count")
	}
}
