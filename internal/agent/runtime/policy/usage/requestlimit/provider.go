package requestlimit

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"

	"charm.land/fantasy"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/contract/agentcall"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/exec/drainctl"
	"github.com/PHPCraftdream/rush/internal/agent/runtime/policy/provauth"
	"github.com/PHPCraftdream/rush/internal/config"
	cfgmodel "github.com/PHPCraftdream/rush/internal/config/model"
	"github.com/PHPCraftdream/rush/internal/kit/sys/machinelock"
)

// NewProvider gates provider calls using the limit from the caller's loaded config.
// Local CLI providers and unlimited providers are passed through unchanged.
func NewProvider(inner fantasy.Provider, providerID, providerType string, limit int, postAcquire ...func(context.Context) error) fantasy.Provider {
	if inner == nil || providerID == "" || cfgmodel.IsLocalCLIProvider(providerID, providerType) || limit <= 0 {
		return inner
	}
	var admission func(context.Context) error
	if len(postAcquire) > 0 {
		admission = postAcquire[0]
	}
	return &provider{
		inner: inner, id: providerID, root: filepath.Dir(config.GlobalConfigData()), limit: limit,
		postAcquire: admission,
		onWait: func(ctx context.Context, id string) {
			if sink := agentcall.RateLimitNotifySinkFrom(ctx); sink != nil {
				fmt.Fprintf(sink, "Waiting for provider %s request slot...\n", id)
			}
			provauth.NotifyActivity(ctx)
			provauth.NotifyWatchdog(ctx)
		},
		onPoll: func(ctx context.Context) {
			provauth.NotifyActivity(ctx)
			provauth.NotifyWatchdog(ctx)
		},
	}
}

type provider struct {
	inner       fantasy.Provider
	id          string
	root        string
	limit       int
	postAcquire func(context.Context) error
	onWait      func(context.Context, string)
	onPoll      func(context.Context)
}

func (p *provider) Name() string { return p.inner.Name() }

func (p *provider) LanguageModel(ctx context.Context, modelID string) (fantasy.LanguageModel, error) {
	model, err := p.inner.LanguageModel(ctx, modelID)
	if err != nil {
		return nil, err
	}
	return &languageModel{inner: model, id: p.id, root: p.root, limit: p.limit, postAcquire: p.postAcquire, onWait: p.onWait, onPoll: p.onPoll}, nil
}

type languageModel struct {
	inner       fantasy.LanguageModel
	id          string
	root        string
	limit       int
	postAcquire func(context.Context) error
	onWait      func(context.Context, string)
	onPoll      func(context.Context)
}

// PinnedConsentAdmission preserves the admission gate from the wrapped model.
func (m *languageModel) PinnedConsentAdmission() func(context.Context) error {
	if g, ok := m.inner.(interface {
		PinnedConsentAdmission() func(context.Context) error
	}); ok {
		return g.PinnedConsentAdmission()
	}
	return nil
}

func (m *languageModel) acquire(ctx context.Context) (func(), error) {
	var waiting bool
	onWait := func() {
		if !waiting {
			waiting = true
			drainctl.NotifyStallPause(ctx, true)
		}
		if m.onWait != nil {
			m.onWait(ctx, m.id)
		}
	}
	poll := func() {
		if m.onPoll != nil {
			m.onPoll(ctx)
		}
	}
	defer func() {
		if waiting {
			drainctl.NotifyStallPause(ctx, false)
		}
	}()
	release, err := machinelock.AcquireRequestSlot(ctx, m.root, m.id, m.limit, onWait, poll)
	if err != nil {
		return nil, err
	}
	if m.postAcquire != nil {
		if err := m.postAcquire(ctx); err != nil {
			if release != nil {
				release()
			}
			return nil, err
		}
	}
	return release, nil
}

func requestLease(ctx context.Context, release func()) func() {
	if release == nil {
		return func() {}
	}
	var once sync.Once
	done := func() { once.Do(release) }
	stop := context.AfterFunc(ctx, done)
	return func() {
		stop()
		done()
	}
}

func (m *languageModel) Generate(ctx context.Context, call fantasy.Call) (*fantasy.Response, error) {
	release, err := m.acquire(ctx)
	if err != nil {
		return nil, err
	}
	done := requestLease(ctx, release)
	defer done()
	return m.inner.Generate(ctx, call)
}

func (m *languageModel) Stream(ctx context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
	release, err := m.acquire(ctx)
	if err != nil {
		return nil, err
	}
	done := requestLease(ctx, release)
	transferred := false
	defer func() {
		if !transferred {
			done()
		}
	}()
	stream, err := m.inner.Stream(ctx, call)
	if err != nil {
		return nil, err
	}
	transferred = true
	return func(yield func(fantasy.StreamPart) bool) {
		defer done()
		stream(yield)
	}, nil
}

func (m *languageModel) GenerateObject(ctx context.Context, call fantasy.ObjectCall) (*fantasy.ObjectResponse, error) {
	release, err := m.acquire(ctx)
	if err != nil {
		return nil, err
	}
	done := requestLease(ctx, release)
	defer done()
	return m.inner.GenerateObject(ctx, call)
}

func (m *languageModel) StreamObject(ctx context.Context, call fantasy.ObjectCall) (fantasy.ObjectStreamResponse, error) {
	release, err := m.acquire(ctx)
	if err != nil {
		return nil, err
	}
	done := requestLease(ctx, release)
	transferred := false
	defer func() {
		if !transferred {
			done()
		}
	}()
	stream, err := m.inner.StreamObject(ctx, call)
	if err != nil {
		return nil, err
	}
	transferred = true
	return func(yield func(fantasy.ObjectStreamPart) bool) {
		defer done()
		stream(yield)
	}, nil
}

func (m *languageModel) Provider() string { return m.inner.Provider() }

func (m *languageModel) Model() string { return m.inner.Model() }
