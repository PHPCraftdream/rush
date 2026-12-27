package responsesws

// Provider consent admission wrap (plan A.2-5/A.4-4): the pinned model's
// ordinary Generate/Stream/object entry points are gated per request.
// Lives here because package agent is at its file ratchet.

import (
	"context"

	"charm.land/fantasy"

	"github.com/PHPCraftdream/rush/internal/agent/runtime/modelkit"
	"github.com/PHPCraftdream/rush/internal/config"
)

// AdmitProviderBuild runs the provider's consent admission gate once,
// BEFORE any effectful resolution or build (credentials.go resolves
// API key/endpoint from cfg right after this returns). Background
// context: the build chain is ctx-free, so the per-value checks cannot
// observe a request context — the live value resolver therefore remains
// Background-admitted only; every request is re-admitted separately by
// the wrap below. Denial is the terminal
// *modelkit.ProviderAdmissionError; nil gate allows.
func AdmitProviderBuild(cfg *config.Config, pc config.ProviderConfig) error {
	admit := modelkit.ProviderAdmissionFromConfig(cfg, pc.ID)
	if admit == nil {
		return nil
	}
	return admit(context.Background())
}

// AdmitAndWrapProvider wraps the provider (gate resolved from the SAME
// pinned cfg the caller built it from) so its pinned models re-admit at
// every ordinary entry point. Gate nil returns p unchanged.
func AdmitAndWrapProvider(p fantasy.Provider, cfg *config.Config, pc config.ProviderConfig) fantasy.Provider {
	admit := modelkit.ProviderAdmissionFromConfig(cfg, pc.ID)
	return admitWrapProviderWithGate(p, admit)
}

func admitWrapProviderWithGate(p fantasy.Provider, admit func(context.Context) error) fantasy.Provider {
	if admit == nil {
		return p
	}
	return &admissionRequestProvider{Provider: p, admit: admit}
}

type admissionRequestProvider struct {
	fantasy.Provider
	admit func(context.Context) error
}

func (p *admissionRequestProvider) LanguageModel(ctx context.Context, id string) (fantasy.LanguageModel, error) {
	model, err := p.Provider.LanguageModel(ctx, id)
	if err != nil {
		return nil, err
	}
	return &admissionRequestModel{LanguageModel: model, admit: p.admit}, nil
}

// admissionRequestModel gates the ordinary entry points; the error
// surfaced is the terminal *modelkit.ProviderAdmissionError.
type admissionRequestModel struct {
	fantasy.LanguageModel
	admit func(context.Context) error
}

// PinnedConsentAdmission returns the same captured gate used at dispatch.
func (m *admissionRequestModel) PinnedConsentAdmission() func(context.Context) error { return m.admit }

func (m *admissionRequestModel) Generate(ctx context.Context, call fantasy.Call) (*fantasy.Response, error) {
	if err := m.admit(ctx); err != nil {
		return nil, err
	}
	return m.LanguageModel.Generate(ctx, call)
}

func (m *admissionRequestModel) Stream(ctx context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
	if err := m.admit(ctx); err != nil {
		return nil, err
	}
	return m.LanguageModel.Stream(ctx, call)
}

func (m *admissionRequestModel) GenerateObject(ctx context.Context, call fantasy.ObjectCall) (*fantasy.ObjectResponse, error) {
	if err := m.admit(ctx); err != nil {
		return nil, err
	}
	return m.LanguageModel.GenerateObject(ctx, call)
}

func (m *admissionRequestModel) StreamObject(ctx context.Context, call fantasy.ObjectCall) (fantasy.ObjectStreamResponse, error) {
	if err := m.admit(ctx); err != nil {
		return nil, err
	}
	return m.LanguageModel.StreamObject(ctx, call)
}
