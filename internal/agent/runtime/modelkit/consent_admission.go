package modelkit

// Provider consent admission seam (plan A.2-5, A.4-4). The authority is
// (*config.Config).ProviderAdmission (config package; global provider /
// no strict consent => nil gate). This package owns the shared error
// type and the single place that references the config API, so the
// agent root, turnstep and responsesws can gate without importing each
// other.

import (
	"context"
	"errors"
	"fmt"

	"github.com/PHPCraftdream/rush/internal/config"
)

// ProviderAdmissionError is the TERMINAL error returned when a consent
// admission gate denies a provider request. Terminal: the turn-failure
// path (turnstep) renders it as a finish part; it must never be retried,
// merged into an unauthorized-refresh flow, or restamped with fresher
// config state. Unwrap reaches the config-side cause (typically a
// ProjectConsentError).
type ProviderAdmissionError struct {
	ProviderID string
	Err        error
}

func (e *ProviderAdmissionError) Error() string {
	return fmt.Sprintf("provider %q blocked: project consent admission denied: %v", e.ProviderID, e.Err)
}

func (e *ProviderAdmissionError) Unwrap() error { return e.Err }

// ProviderAdmissionFromConfig resolves the admission gate for providerID
// from the SAME pinned cfg snapshot the caller built the provider from
// (F6) and wraps every denial in the terminal *ProviderAdmissionError.
// Nil means "nothing to enforce" (callers treat that as allow with zero
// behavior change). The EMPTY providerID is passed through to the config
// API untouched: a custom literal-credential build
// (buildProviderWithLiteralCredentials clears providerCfg.ID) still
// inherits the project-scoped options.network, so the config side owns
// what empty means (network-only) — the agent seam never invents or
// restamps an identity here.
func ProviderAdmissionFromConfig(cfg *config.Config, providerID string) func(context.Context) error {
	if cfg == nil {
		return nil
	}
	admit := cfg.ProviderAdmission(providerID)
	if admit == nil {
		return nil
	}
	return func(ctx context.Context) error {
		if err := admit(ctx); err != nil {
			return &ProviderAdmissionError{ProviderID: providerID, Err: err}
		}
		return nil
	}
}

// IsProviderAdmissionDenied reports whether err is a consent admission
// denial (terminal classification helper).
func IsProviderAdmissionDenied(err error) bool {
	var admission *ProviderAdmissionError
	return errors.As(err, &admission)
}
