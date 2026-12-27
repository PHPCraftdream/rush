package diag

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/PHPCraftdream/rush/internal/session/heartbeat"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func psBoundSources(session string, pid int) (hb, sl *psSource) {
	hb = newPsSource(func(ctx context.Context, publish func(psSourceOut)) {
		publish(psSourceOut{entries: []heartbeat.Entry{psLiveEntry(session, pid)}})
	})
	sl = newPsSource(func(ctx context.Context, publish func(psSourceOut)) {})
	return hb, sl
}

// The slot name is repeated once per matching model, so an oversized one
// would multiply the output.
func TestPsStaleModelSlotNameIsBounded(t *testing.T) {
	// The model record type is unexported, so the entry is decoded.
	var e heartbeat.Entry
	require.NoError(t, json.Unmarshal([]byte(`{"models":{"k":{"provider":"prov","model":"old-model"}}}`), &e))
	e.State = "running"
	e.SlotsAtStart = map[string]string{strings.Repeat("s", 100_000): "old-model"}
	slots := psSlots{known: true, bySlot: map[string]psSlotModel{"smart": {Provider: "other", Model: "other"}}}

	stale := psStaleModels(e, slots)

	require.Len(t, stale, 1)
	assert.Equal(t, psCauseSlotAtStart, stale[0].Cause)
	assert.LessOrEqual(t, utf8.RuneCountInString(stale[0].Slot), psMaxTextRunes+1)
}

// The write shares the frame's deadline, not only its own timeout.
func TestPsRefreshBlockedWriterStopsAtFrameDeadline(t *testing.T) {
	gw := &psGatedWriter{entered: make(chan struct{}, 1), release: make(chan struct{})}
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(gw.release) }) }
	savedWrite := psWriteTimeout
	t.Cleanup(func() { unblock(); psWriteTimeout = savedWrite })
	psWriteTimeout = time.Hour
	hb, sl := psBoundSources("ps-write-deadline", 4352)

	errc := make(chan error, 1)
	go func() {
		errc <- psRefresh(context.Background(), gw, hb, sl, true, "", false, false, newPsRenderer())
	}()

	psAwait(t, gw.entered, "writer entry")
	require.Error(t, psAwait(t, errc, "refresh with a blocked sink"))
}

// Frame construction runs off the caller, under the render cutoff.
func TestPsRefreshHeldFrameConstructionFallsBack(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	saved := psBuildFunc
	t.Cleanup(func() { unblock(); psBuildFunc = saved })
	psBuildFunc = func(hb, sl psSourceOut, showAll bool, modelFilter string) psFrame {
		close(entered)
		<-release
		return saved(hb, sl, showAll, modelFilter)
	}
	hb, sl := psBoundSources("ps-build-held", 4353)

	var out bytes.Buffer
	r := newPsRenderer()
	errc := make(chan error, 1)
	go func() {
		errc <- psRefresh(context.Background(), &out, hb, sl, true, "", false, false, r)
	}()

	psAwait(t, entered, "gated frame construction")
	require.NoError(t, psAwait(t, errc, "refresh with held frame construction"))
	assert.Contains(t, out.String(), "held back")
	unblock()
}
