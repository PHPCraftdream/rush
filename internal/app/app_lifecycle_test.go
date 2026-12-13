package app

import (
	"context"
	"encoding/json"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/kit/sync/pubsub"
	runq "github.com/PHPCraftdream/rush/internal/session/run/sessionrun"
	coresession "github.com/PHPCraftdream/rush/internal/session/service"
	"github.com/PHPCraftdream/rush/internal/store/db"
	"github.com/stretchr/testify/require"
)

type shutdownPumpCoordinator struct {
	broker   *pubsub.Broker[any]
	entered  chan struct{}
	terminal chan struct{}
	finished chan struct{}
	release  <-chan struct{}
}

func (c *shutdownPumpCoordinator) Run(ctx context.Context, _ coresession.SessionAgentCallData) (*any, error) {
	close(c.entered)
	<-ctx.Done()
	c.broker.Publish(pubsub.CreatedEvent, "pump terminal event")
	close(c.terminal)
	if c.release != nil {
		<-c.release
	}
	close(c.finished)
	return nil, nil
}

// shutdownDiag keeps a timeline of the shutdown test and prints it only when
// the test failed, so a flake brings its own evidence and a green run is silent.
type shutdownDiag struct {
	mu      sync.Mutex
	start   time.Time
	entries []map[string]any
}

func newShutdownDiag(t *testing.T) *shutdownDiag {
	d := &shutdownDiag{start: time.Now()}
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		d.note("env", map[string]any{"gomaxprocs": runtime.GOMAXPROCS(0), "numcpu": runtime.NumCPU(), "goroutines": runtime.NumGoroutine()})
		d.mu.Lock()
		defer d.mu.Unlock()
		out, _ := json.MarshalIndent(d.entries, "", "  ")
		t.Logf("[failure diagnostics] %s", out)
	})
	return d
}

func (d *shutdownDiag) note(label string, v any) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.entries = append(d.entries, map[string]any{"at_ms": time.Since(d.start).Milliseconds(), "label": label, "value": v})
}

// TestAppShutdown_PumpStopPrecedesBrokerEOF proves both shutdown paths leave
// App brokers open for the pump's bounded Stop window. The coordinator emits
// its terminal event only after Stop cancels the worker context, so closing a
// broker first would make the event disappear.
func TestAppShutdown_PumpStopPrecedesBrokerEOF(t *testing.T) {
	for _, test := range []struct {
		name   string
		forced bool
	}{
		{name: "graceful"},
		{name: "forced", forced: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			isolateAppNewTestEnv(t)

			dataDir := t.TempDir()
			store, err := config.Init(dataDir, dataDir, false)
			require.NoError(t, err)
			conn, err := db.Connect(context.Background(), dataDir)
			require.NoError(t, err)
			application, err := New(context.Background(), conn, store, SkipAgentSetup())
			require.NoError(t, err)
			t.Cleanup(application.Shutdown)

			events := application.Events(context.Background())
			release := make(chan struct{})
			coordinator := &shutdownPumpCoordinator{
				broker:   application.events,
				entered:  make(chan struct{}),
				terminal: make(chan struct{}),
				finished: make(chan struct{}),
				release:  release,
			}
			if !test.forced {
				close(release)
			}
			pumpConfig := runq.RunQueuePumpConfig{
				Sessions:    application.Sessions,
				Coordinator: coordinator,
				TestTick:    func() time.Duration { return time.Millisecond },
			}
			diag := newShutdownDiag(t)
			var stopGrace atomic.Int64
			stopGrace.Store(int64(time.Millisecond))
			if test.forced {
				// Only the FIRST Stop of the forced variant waits out a short grace; the
				// graceful one keeps the production grace, and the join Stop below gets a
				// long one (a loaded runner needs more than 1 ms to finish the worker).
				pumpConfig.TestStopGrace = func() time.Duration {
					grace := time.Duration(stopGrace.Load())
					diag.note("stop_grace_read", grace.String())
					return grace
				}
			}
			pump := runq.NewRunQueuePump(pumpConfig)
			application.RunQueuePump = pump
			pump.Start()

			sess, err := application.Sessions.Create(context.Background(), "shutdown-order")
			require.NoError(t, err)
			callData, err := json.Marshal(map[string]any{
				"SessionID": sess.ID,
				"Prompt":    "shutdown-order",
			})
			require.NoError(t, err)
			require.NoError(t, application.Sessions.EnqueueRunQueueEntry(
				context.Background(), "shutdown-order", sess.ID, callData))

			select {
			case <-coordinator.entered:
			case <-time.After(3 * time.Second):
				t.Fatal("pump did not start the test call")
			}

			shutdownStart := time.Now()
			result := application.ShutdownWithResult()
			diag.note("shutdown", map[string]any{"ms": time.Since(shutdownStart).Milliseconds(), "forced": result.Forced})
			require.Equal(t, test.forced, result.Forced)

			select {
			case event, ok := <-events:
				require.True(t, ok, "terminal event must arrive before broker EOF")
				require.Equal(t, "pump terminal event", event.Payload)
			case <-time.After(time.Second):
				t.Fatal("pump terminal event was lost before broker EOF")
			}
			requireClosed(t, events)

			if test.forced {
				releasedAt := time.Now()
				close(release)
				select {
				case <-coordinator.finished:
					diag.note("worker_finished_after_release_ms", time.Since(releasedAt).Milliseconds())
				case <-time.After(time.Second):
					t.Fatal("forced pump worker did not finish after release")
				}
				// Join the worker before forcibly reclaiming the pooled DB handle.
				// The first Stop returned forced while this worker was intentionally
				// blocked; the second Stop is now a bounded, already-unblocked join.
				stopGrace.Store(int64(10 * time.Second))
				joinStart := time.Now()
				joinForced := pump.Stop()
				diag.note("join_stop", map[string]any{"ms": time.Since(joinStart).Milliseconds(), "forced": joinForced})
				require.False(t, joinForced)
				require.NoError(t, db.ReleaseAll(dataDir))
			}
		})
	}
}
