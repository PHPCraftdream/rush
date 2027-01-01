package drainctl

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/agent/runtime/contract/agentcall"
	"github.com/PHPCraftdream/rush/internal/kit/dev/testguard"
	"github.com/PHPCraftdream/rush/internal/kit/diag/log"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	slog.SetLogLoggerLevel(slog.LevelError)
	testguard.Main(m)
}

// installStallTestPolicy swaps the turn-stall policy for fn and restores the
// previous one on cleanup.
func installStallTestPolicy(t *testing.T, fn func(string, turnPhase, time.Duration, time.Duration)) {
	t.Helper()
	prev := turnStallPolicy.Load()
	setTurnStallPolicy(fn)
	t.Cleanup(func() {
		if prev == nil {
			turnStallPolicy.Store(func(string, turnPhase, time.Duration, time.Duration) {})
			return
		}
		turnStallPolicy.Store(prev)
	})
}

// newArmedZeroClock builds an armed clock exactly like ArmTurnStall does for
// CallOptions{TurnStallTimeout: 0}, without starting the process-wide
// sampler goroutine.
func newArmedZeroClock(t *testing.T, sessionID string, call *agentcall.CallOptions) (*StallClock, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	sc := &StallClock{}
	if call != nil {
		sc.abortTimeout = call.TurnStallTimeout
	}
	now := stallNow()
	sc.lastProgress.Store(now.UnixNano())
	sc.lastByte.Store(now.UnixNano())
	sc.SetPhase("internal", "preamble", "")
	armedStallClocks.Store(sessionID, sc)
	t.Cleanup(func() { armedStallClocks.Delete(sessionID) })

	var cancels, aborts atomic.Int32
	sc.ArmAttemptCancel(context.CancelFunc(func() { cancels.Add(1) }))
	sc.ArmStallAbort(func(time.Duration) { aborts.Add(1) })
	return sc, &cancels, &aborts
}

// restoreTurnStallPolicy puts back a value read by turnStallPolicy.Load.
func restoreTurnStallPolicy(prev any) {
	if prev == nil {
		return
	}
	turnStallPolicy.Store(prev)
}

// newStallPolicyClock arms a clock under sessionID with fake-clock
// control, an attempt-cancel holder and an abort recorder; restores the
// global registry and policy on cleanup.
func newStallPolicyClock(t *testing.T, abortTimeout time.Duration) (*StallClock, *context.Context, *[]time.Duration, func(time.Time)) {
	t.Helper()
	prev := turnStallPolicy.Load()
	setTurnStallPolicy(turnStallAbortPolicy)
	t.Cleanup(func() { restoreTurnStallPolicy(prev) })
	t0 := time.Now()
	set := InstallFakeStallNow(t)
	set(t0)
	sc := &StallClock{abortTimeout: abortTimeout}
	sc.MarkProgress()
	sessionID := "stall-policy-test"
	armedStallClocks.Store(sessionID, sc)
	t.Cleanup(func() { armedStallClocks.Delete(sessionID) })
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	sc.ArmAttemptCancel(cancel)
	var aborts []time.Duration
	sc.ArmStallAbort(func(elapsed time.Duration) { aborts = append(aborts, elapsed) })
	return sc, &ctx, &aborts, set
}

// fireStallSampler advances the fake clock past both the warn threshold
// and the clock's abortTimeout and runs one sampler tick.
func fireStallSampler(t *testing.T, set func(time.Time), from time.Time, advance time.Duration) {
	t.Helper()
	set(from.Add(advance))
	stallSamplerTickOnce()
}

func TestTurnStallReasoningDeltaDoesNotMoveProgress(t *testing.T) {
	t0 := time.Now()
	set := InstallFakeStallNow(t)
	set(t0)
	sc := &StallClock{}
	sc.MarkProgress()
	set(t0.Add(time.Hour))
	sc.AddReasoning(42)
	if got := time.Duration(stallNow().UnixNano() - sc.lastProgress.Load()); got != time.Hour {
		t.Fatalf("sinceProgress = %s, want 1h (reasoning must not move lastProgress)", got)
	}
	StallSamplerCheck("sess-1", sc)
	if sc.lastWarnNanos.Load() == 0 {
		t.Fatal("sampler did not warn despite reasoning-only traffic")
	}
}

func TestTurnStallSamplerWarnsOncePerWindow(t *testing.T) {
	t0 := time.Now()
	set := InstallFakeStallNow(t)
	set(t0)
	sc := &StallClock{abortTimeout: time.Minute}
	sc.MarkProgress()
	sessionID := "abcdef1234567890"
	armedStallClocks.Store(sessionID, sc)
	t.Cleanup(func() { armedStallClocks.Delete(sessionID) })
	t.Cleanup(stallDumpWrites.Wait)

	set(t0.Add(11 * time.Minute))
	stallSamplerTickOnce()
	firstWarn := sc.lastWarnNanos.Load()
	if firstWarn == 0 {
		t.Fatal("first crossing did not warn")
	}
	set(t0.Add(11*time.Minute + 5*time.Second))
	stallSamplerTickOnce()
	if sc.lastWarnNanos.Load() != firstWarn {
		t.Fatal("warned again inside the warn window")
	}
	set(t0.Add(45 * time.Minute))
	stallSamplerTickOnce()
	if sc.lastWarnNanos.Load() == firstWarn {
		t.Fatal("warn window did not open after 30 min")
	}
}

func TestTurnStallDumpFileModeAndPrefix(t *testing.T) {
	dir := t.TempDir()
	log.SetLogDirForTest(t, dir)
	buf := log.CaptureGoroutineStack("test stall dump")
	path, err := log.WriteGoroutineDumpNamed(buf, stallDumpPrefix("abcdef1234567890"))
	if err != nil {
		t.Fatalf("WriteGoroutineDumpNamed: %v", err)
	}
	base := path[len(dir)+1:]
	if len(base) < 15 || base[:14] != "stall-abcdef12" {
		t.Fatalf("dump name = %q, want stall-abcdef12-... prefix", base)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if runtime.GOOS != "windows" {
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("dump mode = %o, want 600", perm)
		}
	}
}

// Breaking changes: restore the 10m gate and this 1m request no longer retries;
// drop the restart of the window in ArmAttemptCancel and it retries too early.
func TestTurnStallOneMinuteTimeoutActsBeforeWarning(t *testing.T) {
	sc, _, aborts, set := newStallPolicyClock(t, time.Minute)
	sc.SetPhase("provider", "test-model", "")
	attemptCtx, attemptCancel := context.WithCancel(context.Background())
	t.Cleanup(attemptCancel)
	sc.ArmAttemptCancel(attemptCancel)
	t0 := stallNow()

	fireStallSampler(t, set, t0, time.Minute-stallSamplerTick)
	require.NoError(t, attemptCtx.Err())
	require.Zero(t, sc.stallRetries.Load())
	fireStallSampler(t, set, t0, time.Minute)
	require.ErrorIs(t, attemptCtx.Err(), context.Canceled)
	require.Equal(t, int32(1), sc.stallRetries.Load())
	// Half a minute passes before the new request is on its way.
	set(t0.Add(90 * time.Second))
	sc.ArmAttemptCancel(attemptCancel)
	fireStallSampler(t, set, t0, 150*time.Second-stallSamplerTick)
	require.Equal(t, int32(1), sc.stallRetries.Load(), "the reissued request gets a full minute")
	fireStallSampler(t, set, t0, 150*time.Second)
	require.Equal(t, int32(2), sc.stallRetries.Load())
	require.Empty(t, *aborts)
	require.Zero(t, sc.lastWarnNanos.Load(), "short policy timeout must not trigger the 10m warning")
}

// Breaking change: remove both positive-timeout guards and zero starts retrying.
func TestTurnStallZeroTimeoutSkipsPolicyButStillWarns(t *testing.T) {
	sc, ctx, aborts, set := newStallPolicyClock(t, 0)
	sc.SetPhase("provider", "test-model", "")
	log.SetLogDirForTest(t, t.TempDir())
	t.Cleanup(stallDumpWrites.Wait)
	t0 := stallNow()
	set(t0.Add(11 * time.Minute))
	stallSamplerTickOnce()

	require.NoError(t, (*ctx).Err())
	require.Zero(t, sc.stallRetries.Load())
	require.Empty(t, *aborts)
	require.NotZero(t, sc.lastWarnNanos.Load())
}

// Breaking change: gate tool dispatch on abortTimeout and the 10m detach disappears.
func TestTurnStallToolDispatchKeepsTenMinuteGate(t *testing.T) {
	sc, _, _, set := newStallPolicyClock(t, 0)
	sc.SetPhase("tool", "bash", "call-tool")
	log.SetLogDirForTest(t, t.TempDir())
	t.Cleanup(stallDumpWrites.Wait)
	var detached atomic.Int32
	sc.toolStalled.Store(func(string, string, time.Duration) string {
		detached.Add(1)
		return "detached"
	})
	t0 := stallNow()

	fireStallSampler(t, set, t0, 10*time.Minute-stallSamplerTick)
	require.Zero(t, detached.Load())
	fireStallSampler(t, set, t0, 10*time.Minute)
	require.Equal(t, int32(1), detached.Load())
}

// Breaking change: restore 10m retry spacing instead of the call timeout.
func TestTurnStallProviderRetriesUseTheCallTimeout(t *testing.T) {
	sc, _, aborts, set := newStallPolicyClock(t, 5*time.Minute)
	sc.SetPhase("provider", "test-model", "")
	t0 := time.Now()

	fireStallSampler(t, set, t0, 11*time.Minute)
	require.Equal(t, int32(1), sc.stallRetries.Load())

	fireStallSampler(t, set, t0, 11*time.Minute+stallSamplerTick)
	require.Equal(t, int32(1), sc.stallRetries.Load(), "a retry needs its full call timeout")
	fireStallSampler(t, set, t0, 16*time.Minute-stallSamplerTick)
	require.Equal(t, int32(1), sc.stallRetries.Load())
	fireStallSampler(t, set, t0, 16*time.Minute)
	require.Equal(t, int32(2), sc.stallRetries.Load())
	require.Empty(t, *aborts)
}

func TestTurnStallPolicyFiresEveryCrossing(t *testing.T) {
	t0 := time.Now()
	set := InstallFakeStallNow(t)
	set(t0)
	sc := &StallClock{abortTimeout: time.Minute}
	sc.MarkProgress()
	sc.SetPhase("tool", "slow_tool", "call-x")
	sessionID := "sess-crossing"
	armedStallClocks.Store(sessionID, sc)
	t.Cleanup(func() { armedStallClocks.Delete(sessionID) })

	var fires atomic.Int64
	prev, _ := turnStallPolicy.Load().(func(string, turnPhase, time.Duration, time.Duration))
	t.Cleanup(func() {
		turnStallPolicy.Store(prev)
	})
	setTurnStallPolicy(func(sid string, phase turnPhase, sp, sb time.Duration) {
		if phase.kind != "tool" || phase.callID != "call-x" {
			t.Errorf("policy phase = %s/%s, want tool/call-x", phase.kind, phase.callID)
		}
		fires.Add(1)
	})

	set(t0.Add(11 * time.Minute))
	stallSamplerTickOnce()
	firstWarn := sc.lastWarnNanos.Load()
	set(t0.Add(11*time.Minute + 5*time.Second))
	stallSamplerTickOnce()
	if fires.Load() != 2 {
		t.Fatalf("policy fires = %d, want 2 inside the warn window", fires.Load())
	}
	if sc.lastWarnNanos.Load() != firstWarn {
		t.Fatal("warn+dump was not rate-limited inside the window")
	}
	set(t0.Add(45 * time.Minute))
	stallSamplerTickOnce()
	if fires.Load() != 3 {
		t.Fatalf("policy fires = %d, want 3", fires.Load())
	}
	if sc.lastWarnNanos.Load() == firstWarn {
		t.Fatal("warn did not fire after the window opened")
	}
}

func TestTurnStallPolicyProviderStallRetriesThenAborts(t *testing.T) {
	sc, ctx, aborts, set := newStallPolicyClock(t, 5*time.Minute)
	sc.SetPhase("provider", "test-model", "")
	t0 := time.Now()

	fireStallSampler(t, set, t0, 11*time.Minute)
	select {
	case <-(*ctx).Done():
	default:
		t.Fatal("policy did not cancel the stalled provider attempt on fire 1")
	}
	require.Equal(t, int32(1), sc.stallRetries.Load())
	require.Empty(t, *aborts)

	fireStallSampler(t, set, t0, 11*time.Minute+stallWarnWindow)
	require.Equal(t, int32(2), sc.stallRetries.Load())
	require.Empty(t, *aborts)

	fireStallSampler(t, set, t0, 11*time.Minute+2*stallWarnWindow)
	require.Len(t, *aborts, 1)
}

func TestTurnStallPolicyInternalPhaseAbortsImmediately(t *testing.T) {
	sc, ctx, aborts, set := newStallPolicyClock(t, 5*time.Minute)
	sc.SetPhase("internal", "compaction", "")
	t0 := time.Now()

	fireStallSampler(t, set, t0, 11*time.Minute)

	require.Len(t, *aborts, 1)
	require.Equal(t, int32(0), sc.stallRetries.Load(), "internal phases must never retry")
	select {
	case <-(*ctx).Done():
		t.Fatal("attempt cancel must not fire for internal phases")
	default:
	}
}

func TestTurnStallPolicyAbortDisabled(t *testing.T) {
	sc, ctx, aborts, set := newStallPolicyClock(t, 0)
	sc.SetPhase("internal", "persist", "")
	t0 := time.Now()

	fireStallSampler(t, set, t0, time.Hour)
	fireStallSampler(t, set, t0, time.Hour+stallWarnWindow)

	require.Empty(t, *aborts)
	require.Equal(t, int32(0), sc.stallRetries.Load())
	select {
	case <-(*ctx).Done():
		t.Fatal("abort must be disabled when abortTimeout is 0")
	default:
	}
	require.NotZero(t, sc.lastWarnNanos.Load())
}

func TestTurnStallPolicyProgressPreventsAbort(t *testing.T) {
	sc, _, aborts, set := newStallPolicyClock(t, 5*time.Minute)
	t0 := time.Now()

	set(t0.Add(11 * time.Minute))
	sc.MarkProgress()
	stallSamplerTickOnce()

	require.Empty(t, *aborts)
	require.Equal(t, int32(0), sc.stallRetries.Load())
	require.Zero(t, sc.lastWarnNanos.Load())
}

// TestTurnStallSamplerRaceWithHooks: the sampler tick and the turn's hooks
// run on different goroutines in production; every hook and the tick itself
// must be race-clean on shared and separate clocks.
func TestTurnStallSamplerRaceWithHooks(t *testing.T) {
	set := InstallFakeStallNow(t)
	set(time.Now())
	log.SetLogDirForTest(t, t.TempDir())
	t.Cleanup(stallDumpWrites.Wait)
	installStallTestPolicy(t, func(string, turnPhase, time.Duration, time.Duration) {})

	shared := &StallClock{}
	shared.abortTimeout = time.Minute
	separate := &StallClock{}
	separate.abortTimeout = time.Minute
	armedStallClocks.Store("race-shared", shared)
	armedStallClocks.Store("race-separate", separate)
	t.Cleanup(func() {
		armedStallClocks.Delete("race-shared")
		armedStallClocks.Delete("race-separate")
	})

	set(time.Now().Add(11 * time.Minute))

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				stallSamplerTickOnce()
			}
		}()
	}
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			clock := shared
			if n%2 == 1 {
				clock = separate
			}
			for j := 0; j < 200; j++ {
				clock.MarkProgress()
				clock.MarkByte()
				clock.ToolEnter("bash", "call-race")
				clock.ToolExit()
				clock.SetPhase("internal", "persist", "")
				clock.AddReasoning(1)
			}
		}(i)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < 100; j++ {
			ArmTurnStall("race-churn", &agentcall.CallOptions{TurnStallTimeout: time.Minute}, nil)
			DisarmTurnStall("race-churn")
		}
	}()
	wg.Wait()
}

func TestRunStallRetriedAttributesOnlyPolicyCancels(t *testing.T) {
	sc := &StallClock{}
	attempts := 0
	err := RunStallRetried(sc, func() error {
		attempts++
		if attempts <= 2 {
			sc.reissues.Add(1)
			return context.Canceled
		}
		return nil
	}, func(retry int) {})
	require.NoError(t, err)
	require.Equal(t, 3, attempts)

	attempts = 0
	err = RunStallRetried(sc, func() error {
		attempts++
		return context.Canceled
	}, func(retry int) {})
	require.True(t, errors.Is(err, context.Canceled))
	require.Equal(t, 1, attempts)
}

func TestTurnStallZeroTimeoutWarnsButNeverAborts(t *testing.T) {
	t0 := time.Now()
	set := InstallFakeStallNow(t)
	set(t0)
	log.SetLogDirForTest(t, t.TempDir())
	t.Cleanup(stallDumpWrites.Wait)
	installStallTestPolicy(t, turnStallAbortPolicy)

	sc, cancels, aborts := newArmedZeroClock(t, "sess-zero", &agentcall.CallOptions{TurnStallTimeout: 0})

	set(t0.Add(11 * time.Minute))
	for _, phase := range []struct {
		kind, name, callID string
	}{
		{"provider", "", ""},
		{"tool", "bash", "call-1"},
		{"internal", "compaction", ""},
	} {
		sc.SetPhase(phase.kind, phase.name, phase.callID)
		stallSamplerTickOnce()
		require.Zero(t, cancels.Load(), "phase %s: attempt cancel fired despite TurnStallTimeout==0", phase.kind)
		require.Zero(t, sc.stallRetries.Load(), "phase %s: stall retry recorded despite TurnStallTimeout==0", phase.kind)
		require.Zero(t, aborts.Load(), "phase %s: turn abort (causeStall) fired despite TurnStallTimeout==0", phase.kind)
		require.NotZero(t, sc.lastWarnNanos.Load(), "phase %s: sampler did not warn+dump at the no-progress mark", phase.kind)
	}
}

// TestTurnStallWarningCarriesStreamEventCounters drives known event kinds and
// a fake clock through the sampler and asserts the REAL JSON slog warning
// carries the per-kind counts, last-seen ages and the stream-open age.
// Determinized: the clock is NOT registered in the armed map, so the
// process-wide sampler goroutine can never race or pre-set lastWarnNanos —
// the warning is produced by the synchronous direct StallSamplerCheck below,
// and the captured output is read only after StallWaitDumps returns.
// Revert checks (DO NOT RUN): this test drives StallClock directly, so
// removing production callback hook call-sites or omitting the
// MarkStreamOpened call-site will NOT make it fail. The real intended
// checks: remove the counter Add / last-seen stamp Store inside
// RecordStreamEvent and the count / last-seen assertions fail; remove the
// streamOpenedNanos Store inside MarkStreamOpened and the
// provider_stream_age_ms assertion fails; omit MarkTurnOpened and the
// turn_age_ms assertion fails (-1 = never opened); drop the observed flag
// from RecordWebSocketConnectionAge and the zero-age case in
// TestTurnStallWebSocketConnectionAgeZeroVsUnreported fails (-1 instead of
// 0), while this test's unreported -1 assertion stays valid.
func TestTurnStallWarningCarriesStreamEventCounters(t *testing.T) {
	t0 := time.Now()
	set := InstallFakeStallNow(t)
	set(t0)
	log.SetLogDirForTest(t, t.TempDir())
	t.Cleanup(stallDumpWrites.Wait)
	installStallTestPolicy(t, func(string, turnPhase, time.Duration, time.Duration) {})

	sc := &StallClock{}
	sc.MarkProgress()
	sc.MarkByte()
	sc.SetPhase("internal", "preamble", "")
	sc.MarkTurnOpened()
	sc.MarkStreamOpened()
	sc.RecordStreamEvent("text_delta")
	sc.RecordStreamEvent("text_delta")
	sc.RecordStreamEvent("tool_call")
	sc.RecordStreamEvent("reasoning_delta")
	sc.RecordStreamEvent("provider_response_created")
	sc.RecordStreamEvent("provider_response_in_progress")
	sc.RecordStreamEvent("provider_response_in_progress")
	sc.RecordStreamEvent("provider_response_queued")
	sc.RecordStreamEvent("no_such_kind") // lands in the "other" bucket
	set(t0.Add(time.Minute))
	sc.RecordStreamEvent("tool_result")

	var buf bytes.Buffer
	prevHandler := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prevHandler) })

	set(t0.Add(11 * time.Minute))
	StallSamplerCheck("sess-counters", sc)
	StallWaitDumps()

	var rec map[string]any
	found := false
	for _, line := range bytes.Split(bytes.TrimRight(buf.Bytes(), "\n"), []byte("\n")) {
		var m map[string]any
		if err := json.Unmarshal(line, &m); err != nil {
			continue
		}
		if m["session_id"] == "sess-counters" && m["stream_text_delta_count"] != nil {
			rec, found = m, true
		}
	}
	if !found {
		t.Fatalf("no structured turn-stall warning captured, got:\n%s", buf.String())
	}
	// The clock is standalone and the check above is synchronous, so this is
	// the only warning record for this session and it carries the exact
	// counters.
	require.Equal(t, float64(2), rec["stream_text_delta_count"])
	require.Equal(t, float64(1), rec["stream_tool_call_count"])
	require.Equal(t, float64(1), rec["stream_reasoning_delta_count"])
	require.Equal(t, float64(1), rec["stream_other_count"])
	require.Equal(t, float64(1), rec["stream_tool_result_count"])
	require.Equal(t, float64(0), rec["stream_usage_count"])
	require.Equal(t, float64(-1), rec["stream_usage_since_ms"], "never-observed kinds must report -1")
	require.Equal(t, float64(1), rec["stream_provider_response_created_count"])
	require.Equal(t, float64(2), rec["stream_provider_response_in_progress_count"])
	require.Equal(t, float64(1), rec["stream_provider_response_queued_count"])
	require.Equal(t, float64(11*time.Minute/time.Millisecond), rec["stream_text_delta_since_ms"])
	require.Equal(t, float64(10*time.Minute/time.Millisecond), rec["stream_tool_result_since_ms"])
	require.Equal(t, float64(11*time.Minute/time.Millisecond), rec["provider_stream_age_ms"])
	require.Equal(t, float64(11*time.Minute/time.Millisecond), rec["turn_age_ms"], "turn age runs from the MarkTurnOpened stamp at t0")
	require.Equal(t, float64(-1), rec["websocket_connection_age_ms"], "no websocket age reported on this clock")
	require.GreaterOrEqual(t, rec["provider_stream_age_ms"].(float64), float64(0), "provider stream age must be known after MarkStreamOpened")
}

// TestTurnStallWebSocketConnectionAgeZeroVsUnreported pins the never-vs-zero
// encoding of websocket_connection_age_ms: a clock that never received
// RecordWebSocketConnectionAge must report -1, while a clock that reported a
// zero (sub-millisecond) connection age must report 0, not -1. The clocks are
// standalone and unregistered; both warnings come from direct synchronous
// StallSamplerCheck calls.
//
// Revert check (DO NOT RUN): remove the webSocketConnAgeObserved flag Store
// inside RecordWebSocketConnectionAge (encoding a report back into the
// nanos-only 0-sentinel) and the reported-zero half fails — the warning
// shows -1 instead of 0 for the second clock.
func TestTurnStallWebSocketConnectionAgeZeroVsUnreported(t *testing.T) {
	t0 := time.Now()
	set := InstallFakeStallNow(t)
	set(t0)
	log.SetLogDirForTest(t, t.TempDir())
	t.Cleanup(stallDumpWrites.Wait)
	installStallTestPolicy(t, func(string, turnPhase, time.Duration, time.Duration) {})

	never := &StallClock{}
	never.MarkProgress()
	never.MarkByte()
	never.SetPhase("internal", "preamble", "")
	never.MarkTurnOpened()
	never.MarkStreamOpened()

	reported := &StallClock{}
	reported.MarkProgress()
	reported.MarkByte()
	reported.SetPhase("internal", "preamble", "")
	reported.MarkTurnOpened()
	reported.MarkStreamOpened()
	reported.RecordWebSocketConnectionAge(0)

	// Step 1 ran on a websocket, step 2 (an HTTP stream) opens afterwards and
	// never reports an age: the warning must not show step 1's age.
	fellBack := &StallClock{}
	fellBack.MarkProgress()
	fellBack.MarkByte()
	fellBack.SetPhase("internal", "preamble", "")
	fellBack.MarkTurnOpened()
	fellBack.MarkStreamOpened()
	fellBack.RecordWebSocketConnectionAge(7 * time.Second)
	fellBack.MarkStreamOpened()

	set(t0.Add(11 * time.Minute))
	var buf bytes.Buffer
	prevHandler := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prevHandler) })
	StallSamplerCheck("sess-ws-age-never", never)
	StallSamplerCheck("sess-ws-age-zero", reported)
	StallSamplerCheck("sess-ws-age-fallback", fellBack)
	StallWaitDumps()

	ages := map[string]float64{}
	for _, line := range bytes.Split(bytes.TrimRight(buf.Bytes(), "\n"), []byte("\n")) {
		var m map[string]any
		if err := json.Unmarshal(line, &m); err != nil {
			continue
		}
		sid, _ := m["session_id"].(string)
		if age, ok := m["websocket_connection_age_ms"].(float64); ok && (sid == "sess-ws-age-never" || sid == "sess-ws-age-zero" || sid == "sess-ws-age-fallback") {
			ages[sid] = age
		}
	}
	require.Equal(t, float64(-1), ages["sess-ws-age-fallback"], "an HTTP stream after a websocket step must not inherit the earlier connection age")
	require.Equal(t, float64(-1), ages["sess-ws-age-never"], "a clock with no reported websocket age must show -1")
	require.Equal(t, float64(0), ages["sess-ws-age-zero"], "a reported zero (sub-millisecond) websocket age must stay 0, not -1")
}

// Breaking lines: `n >= sc.idleRetryMax.Load()` (budget), the phase check and
// `sc.idleRetries.Store(0)` in StepFinished (renewal).
func TestRetryIdleSpendsItsBudgetPerStep(t *testing.T) {
	sc := &StallClock{}
	cancelled := 0
	sc.ArmAttemptCancel(func() { cancelled++ })
	sc.SetPhase("provider", "test-model", "")
	_, ok := sc.RetryIdle()
	require.False(t, ok, "without a budget silence is final")
	require.False(t, sc.IdleRetriesSpent(), "nothing was retried")

	sc.ArmIdleRetries(2)
	for want := 1; want <= 2; want++ {
		n, ok := sc.RetryIdle()
		require.True(t, ok)
		require.Equal(t, want, n)
	}
	_, ok = sc.RetryIdle()
	require.False(t, ok)
	require.True(t, sc.IdleRetriesSpent())
	require.Equal(t, 2, cancelled)

	sc.StepFinished()
	require.False(t, sc.IdleRetriesSpent())
	sc.SetPhase("internal", "persist", "")
	_, ok = sc.RetryIdle()
	require.False(t, ok, "only a provider request can be issued again")
	sc.SetPhase("provider", "test-model", "")
	_, ok = sc.RetryIdle()
	require.True(t, ok)
	sc.ArmAttemptCancel(nil)
	_, ok = sc.RetryIdle()
	require.False(t, ok, "no request is in flight")
	require.Equal(t, 3, cancelled)
}
