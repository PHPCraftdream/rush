package agent

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/contract/agentcall"
	usagepolicy "github.com/PHPCraftdream/rush/internal/agent/runtime/policy/usage"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/kit/sys/machinelock"
	"github.com/stretchr/testify/require"
)

// Revert check: change `if m.postAcquire != nil` to `if false` in acquire.
func TestPeakRequestGateRechecksAfterSlotGrantAllMethods(t *testing.T) {
	hbIsolate(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	coord, _ := newControlCoordinator(t)
	start := time.Date(2027, time.January, 1, 11, 59, 0, 0, time.UTC)
	var clock atomic.Int64
	clock.Store(start.UnixNano())
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer server.Close()
	// On disk: the slot files change the folder, so the check reloads the config.
	require.NoError(t, os.MkdirAll(filepath.Dir(config.GlobalConfigData()), 0o700))
	require.NoError(t, os.WriteFile(config.GlobalConfigData(), fmt.Appendf(nil, `{
		"options": {"max_concurrent_requests": {"peak-queue-probe": 1}},
		"providers": {"peak-queue-probe": {
			"type": "openai", "api_key": "fixture", "base_url": %q, "models": [{"id": "fixture"}],
			"peak_hours": {"timezone": "UTC", "windows": [{"start": "12:00", "end": "13:00"}]}
		}}
	}`, server.URL), 0o600))
	require.NoError(t, coord.cfg.ReloadFromDisk(ctx))
	providerCfg, ok := coord.cfg.Config().Providers.Get("peak-queue-probe")
	require.True(t, ok)
	provider, err := coord.buildProviderWithValuesAndAuth(coord.cfg.Config(), providerCfg, config.SelectedModel{Model: "fixture"}, false, "fixture", server.URL, false, providerCfg.ID, func() time.Time { return time.Unix(0, clock.Load()) })
	require.NoError(t, err)
	model, err := provider.LanguageModel(ctx, "fixture")
	require.NoError(t, err)

	for _, tc := range []struct {
		name string
		run  func(context.Context, fantasy.LanguageModel) error
	}{
		{"generate", func(ctx context.Context, m fantasy.LanguageModel) error {
			_, err := m.Generate(ctx, fantasy.Call{})
			return err
		}},
		{"stream", func(ctx context.Context, m fantasy.LanguageModel) error {
			_, err := m.Stream(ctx, fantasy.Call{})
			return err
		}},
		{"generate object", func(ctx context.Context, m fantasy.LanguageModel) error {
			_, err := m.GenerateObject(ctx, fantasy.ObjectCall{})
			return err
		}},
		{"stream object", func(ctx context.Context, m fantasy.LanguageModel) error {
			_, err := m.StreamObject(ctx, fantasy.ObjectCall{})
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock.Store(start.UnixNano())
			held, err := machinelock.AcquireRequestSlot(ctx, filepath.Dir(config.GlobalConfigData()), providerCfg.ID, 1, nil, nil)
			require.NoError(t, err)
			defer func() {
				if held != nil {
					held()
				}
			}()
			waiting := make(chan struct{}, 1)
			finished := make(chan error, 1)
			modelCtx := agentcall.WithRateLimitNotifySink(ctx, peakWaitSink(waiting))
			go func() { finished <- tc.run(modelCtx, model) }()
			select {
			case <-waiting:
			case <-ctx.Done():
				t.Fatal("request did not wait for the occupied provider slot")
			}
			clock.Store(start.Add(2 * time.Minute).UnixNano())
			held()
			held = nil
			select {
			case err := <-finished:
				require.ErrorIs(t, err, errProviderPeakHours)
			case <-ctx.Done():
				t.Fatal("request did not finish after the held slot was released")
			}
			release, err := machinelock.AcquireRequestSlot(ctx, filepath.Dir(config.GlobalConfigData()), providerCfg.ID, 1, nil, nil)
			require.NoError(t, err, "a refused request must release its slot")
			if release != nil {
				release()
			}
		})
	}
	require.Zero(t, requests.Load(), "queued requests denied by peak hours must not reach the local endpoint")
}

type peakWaitWriter chan struct{}

func peakWaitSink(ch chan struct{}) io.Writer { return peakWaitWriter(ch) }

func (w peakWaitWriter) Write(p []byte) (int, error) {
	select {
	case w <- struct{}{}:
	default:
	}
	return len(p), nil
}

func TestPeakRequestGateRejectsEveryNewModelCallBeforeUpstream(t *testing.T) {
	hbIsolate(t)
	coord, _ := newControlCoordinator(t)
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer server.Close()

	providerCfg := config.ProviderConfig{
		ID: "control-probe", Type: "openai", APIKey: "fixture", BaseURL: server.URL,
	}
	storedCfg := providerCfg
	storedCfg.PeakHours = &config.ProviderPeakHours{Policy: &config.PeakHoursPolicy{
		Timezone: "UTC", Windows: []config.PeakHoursWindowSpec{{Start: "00:00", End: "24:00"}},
	}}
	coord.cfg.Config().Providers.Set(storedCfg.ID, storedCfg)
	provider, err := coord.buildProvider(coord.cfg.Config(), providerCfg, config.SelectedModel{Model: "fixture"}, false)
	require.NoError(t, err)
	model, err := provider.LanguageModel(t.Context(), "fixture")
	require.NoError(t, err)

	for _, tc := range []struct {
		name string
		run  func(fantasy.LanguageModel) error
	}{
		{"generate", func(m fantasy.LanguageModel) error { _, err := m.Generate(t.Context(), fantasy.Call{}); return err }},
		{"stream", func(m fantasy.LanguageModel) error { _, err := m.Stream(t.Context(), fantasy.Call{}); return err }},
		{"generate object", func(m fantasy.LanguageModel) error {
			_, err := m.GenerateObject(t.Context(), fantasy.ObjectCall{})
			return err
		}},
		{"stream object", func(m fantasy.LanguageModel) error {
			_, err := m.StreamObject(t.Context(), fantasy.ObjectCall{})
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.ErrorIs(t, tc.run(model), errProviderPeakHours)
		})
	}
	require.Zero(t, requests.Load(), "the production provider factory must deny every method before network admission")
}

func TestPeakRequestGateDoesNotCancelAnAlreadyStartedStream(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var blocked atomic.Bool
	inner := &hbFakeModel{provider: "peak-probe", model: "fixture", parts: []fantasy.StreamPart{
		{Type: fantasy.StreamPartTypeTextDelta, Delta: "before"},
		{Type: fantasy.StreamPartTypeTextDelta, Delta: "after"},
	}}
	model := usagepolicy.NewPeakHoursRequestModel(inner, func(context.Context) error {
		if blocked.Load() {
			return errProviderPeakHours
		}
		return nil
	})
	stream, err := model.Stream(ctx, fantasy.Call{})
	require.NoError(t, err)
	var text string
	stream(func(part fantasy.StreamPart) bool {
		text += part.Delta
		blocked.Store(true)
		return true
	})
	require.Equal(t, "beforeafter", text)
	require.NoError(t, ctx.Err(), "entering peak hours must not cancel the admitted stream")
	_, err = model.Stream(ctx, fantasy.Call{})
	require.ErrorIs(t, err, errProviderPeakHours)
	require.EqualValues(t, 1, inner.streamCalls.Load(), "the next request must not reach upstream")
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("peak admission: blocked=%v upstream_streams=%d text=%q", blocked.Load(), inner.streamCalls.Load(), text)
		}
	})
}

func TestPeakRequestGateHonorsPerCallBypass(t *testing.T) {
	coord := &coordinator{}
	inner := &hbFakeModel{provider: "peak-probe", model: "fixture"}
	provider := coord.withPeakHoursRequestGate(&hbFakeProvider{m: inner}, config.ProviderConfig{
		PeakHours: &config.ProviderPeakHours{Policy: &config.PeakHoursPolicy{
			Timezone: "UTC", Windows: []config.PeakHoursWindowSpec{{Start: "00:00", End: "24:00"}},
		}},
	})
	model, err := provider.LanguageModel(t.Context(), "fixture")
	require.NoError(t, err)
	_, err = model.Generate(t.Context(), fantasy.Call{})
	require.ErrorIs(t, err, errProviderPeakHours)
	allowed := WithCallOptions(t.Context(), &CallOptions{AllowPeakHours: true})
	_, err = model.Generate(allowed, fantasy.Call{})
	require.NoError(t, err)
	denied := WithCallOptions(t.Context(), &CallOptions{AllowPeakHours: false})
	_, err = model.Generate(denied, fantasy.Call{})
	require.ErrorIs(t, err, errProviderPeakHours)
	require.EqualValues(t, 1, inner.genCalls.Load())
}

func TestBuiltProviderGateUsesLiveStoredPolicy(t *testing.T) {
	hbIsolate(t)
	coord, _ := newControlCoordinator(t)
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer server.Close()

	providerCfg := config.ProviderConfig{
		ID: "live-lookup-probe", Type: "openai", APIKey: "fixture", BaseURL: server.URL,
	}
	closed := &config.ProviderPeakHours{Policy: &config.PeakHoursPolicy{
		Timezone: "UTC", Windows: []config.PeakHoursWindowSpec{{Start: "00:00", End: "24:00"}},
	}}
	openCfg := providerCfg
	closedCfg := providerCfg
	closedCfg.PeakHours = closed
	coord.cfg.Config().Providers.Set(providerCfg.ID, openCfg)
	provider, err := coord.buildProvider(coord.cfg.Config(), providerCfg, config.SelectedModel{Model: "fixture"}, false)
	require.NoError(t, err)
	model, err := provider.LanguageModel(t.Context(), "fixture")
	require.NoError(t, err)

	// Stored policy open: the call passes the gate and reaches upstream.
	_, _ = model.Generate(t.Context(), fantasy.Call{})
	require.EqualValues(t, 1, requests.Load(), "open stored policy must admit the request to upstream")

	// Stored policy closed: the next call is rejected before upstream.
	coord.cfg.Config().Providers.Set(providerCfg.ID, closedCfg)
	_, err = model.Generate(t.Context(), fantasy.Call{})
	require.ErrorIs(t, err, errProviderPeakHours)
	require.EqualValues(t, 1, requests.Load(), "closed stored policy must reject before network admission")

	// Reopened (no peak-hours restriction): the next call reaches upstream again.
	coord.cfg.Config().Providers.Set(providerCfg.ID, openCfg)
	_, _ = model.Generate(t.Context(), fantasy.Call{})
	require.EqualValues(t, 2, requests.Load(), "reopened stored policy must admit the next request to upstream")
}

func TestBuiltProviderInstallsRequestGateBeforeHTTP(t *testing.T) {
	hbIsolate(t)
	coord, _ := newControlCoordinator(t)
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer server.Close()
	providerCfg := config.ProviderConfig{
		ID: "control-probe", Type: "openai", APIKey: "fixture", BaseURL: server.URL,
	}
	storedCfg := providerCfg
	storedCfg.PeakHours = &config.ProviderPeakHours{Policy: &config.PeakHoursPolicy{
		Timezone: "UTC", Windows: []config.PeakHoursWindowSpec{{Start: "00:00", End: "24:00"}},
	}}
	coord.cfg.Config().Providers.Set(providerCfg.ID, storedCfg)
	provider, err := coord.buildProvider(coord.cfg.Config(), providerCfg, config.SelectedModel{Model: "fixture"}, false)
	require.NoError(t, err)
	model, err := provider.LanguageModel(t.Context(), "fixture")
	require.NoError(t, err)
	_, err = model.Stream(t.Context(), fantasy.Call{})
	require.ErrorIs(t, err, errProviderPeakHours)
	require.Zero(t, requests.Load(), "the production provider factory must install the gate before network admission")
}
