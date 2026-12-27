package envresolve

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/PHPCraftdream/rush/internal/kit/sys/env"
	"github.com/PHPCraftdream/rush/internal/kit/sys/shell"
)

// resolverInputFingerprint records the semantic input to the shell resolver.
// The resolver object itself is intentionally not compared: every reload gets
// a fresh process-environment reader and its identity is not semantic state.
func resolverInputFingerprint(values []string) [32]byte {
	copyValues := slices.Clone(values)
	slices.Sort(copyValues)
	hash := sha256.New()
	for _, value := range copyValues {
		hash.Write([]byte(value))
		hash.Write([]byte{0})
	}
	return sha256.Sum256(hash.Sum(nil))
}

// resolveTimeout bounds how long a single ResolveValue call may spend
// inside shell expansion (including any command substitution), as a
// last-resort ceiling when no caller context imposes a tighter deadline.
//
// Was 5 minutes. That default made sense only if ResolveValue had no other
// way to be cancelled: since it always ran under context.Background(), the
// only thing that could ever stop a hung "$(...)" was this timeout, and it
// gated app startup and every config reload through publishMu (see
// store.go's ConfigStore doc comment and the P1.2 fix), so 5 minutes could
// stall the entire process for 5 minutes on a single misbehaving config
// value. Two things changed:
//  1. reloadFromDiskUnlocked no longer holds publishMu during resolution
//     at all, so a hung resolve no longer blocks unrelated readers/writers
//     — only the reload that triggered it.
//  2. shellVariableResolver now accepts the caller's ctx (see
//     WithContext), so a caller that has its own deadline (or gets
//     cancelled, e.g. on shutdown) can abort a hung shell substitution
//     well before this ceiling.
//
// 30s is still generous for any legitimate `$(...)` (reading a secret
// from a local vault CLI, a keychain prompt, etc.) while bounding the
// worst case for an interactive startup path that has no better context
// to inherit a deadline from.
const resolveTimeout = 30 * time.Second

type VariableResolver interface {
	ResolveValue(value string) (string, error)
}

// ContextVariableResolver resolves a value with the context of one runtime
// operation. Implementations must treat the configured resolver timeout as a
// ceiling, not as a replacement for ctx cancellation or its deadline.
type ContextVariableResolver interface {
	VariableResolver
	ResolveValueContext(ctx context.Context, value string) (string, error)
}

// ErrContextResolverUnsupported identifies a legacy resolver that cannot
// honor a caller-owned operation context.
var ErrContextResolverUnsupported = errors.New("variable resolver does not support context-aware resolution")

// ResolveValueContext resolves value with ctx. A legacy resolver is rejected
// rather than silently falling back to its background-only operation.
func ResolveValueContext(ctx context.Context, resolver VariableResolver, value string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if resolver == nil {
		return "", fmt.Errorf("no variable resolver configured")
	}
	if contextual, ok := resolver.(ContextVariableResolver); ok {
		resolved, err := contextual.ResolveValueContext(ctx, value)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", ctxErr
		}
		return resolved, err
	}
	return "", ErrContextResolverUnsupported
}

// identityResolver is a no-op resolver that returns values unchanged.
// Used in client mode where variable resolution is handled server-side.
type identityResolver struct{}

func (identityResolver) ResolveValue(value string) (string, error) {
	return value, nil
}

func (identityResolver) ResolveValueContext(_ context.Context, value string) (string, error) {
	return value, nil
}

// IdentityResolver returns a VariableResolver that passes values through
// unchanged.
func IdentityResolver() VariableResolver {
	return identityResolver{}
}

// Expander is the single-value shell expansion seam used by
// shellVariableResolver. Production wires it to shell.ExpandValue; tests
// can inject a fake via WithExpander.
type Expander func(ctx context.Context, value string, env []string) (string, error)

// ShellResolverOption customizes shell variable resolver construction.
type ShellResolverOption func(*shellVariableResolver)

// ErrAdmissionDenied marks an error produced by an admission check
// (WithAdmissionCheck) as terminal for the whole resolution flow: callers
// that otherwise tolerate per-value resolution failures (optional
// model-catalog lookups, per-provider skip paths) must propagate it instead
// of swallowing it. Admission check authors wrap their concrete denial —
// e.g. a ProjectConsentError — with this sentinel so errors.Is finds both.
var ErrAdmissionDenied = errors.New("admission denied before shell expansion")

// AdmissionCheck runs immediately before each shell expansion of a scoped
// view (WithFieldScope) built on a resolver carrying this check. scope names
// the originating config field (provider id + field key); scope.Provider ==
// "" (plain, unscoped resolution) is never gated — global/unattributed
// expansions stay exempt. A non-nil return aborts that expansion; wrapping
// the error with ErrAdmissionDenied marks it terminal for tolerant callers
// (see AdmissionDenied). The check must be short and never cached: it is the
// use-time consent gate, evaluated fresh on every expansion.
type AdmissionCheck func(ctx context.Context, scope FieldScope) error

// FieldScope identifies the originating config field of one expansion.
// Provider "" means unscoped: the expansion is not gated.
type FieldScope struct {
	Provider string
	Field    string
}

// WithFieldScope returns a cheap per-field view of resolver that tags each
// expansion with providerID/field for the admission gate. The view shares
// the concrete resolver's env, expander, bound context and admission option —
// it is not a replacement resolver, and rebasing the BASE resolver (e.g. for
// a RUSH_ env overlay) keeps the gate; views are rebuilt from the rebased
// base at each call site. Non-shell resolvers are returned unchanged.
func WithFieldScope(resolver VariableResolver, providerID, field string) VariableResolver {
	r, ok := resolver.(*shellVariableResolver)
	if !ok || r == nil {
		return resolver
	}
	return scopedResolver{r: r, scope: FieldScope{Provider: providerID, Field: field}}
}

type scopedResolver struct {
	r     *shellVariableResolver
	scope FieldScope
}

func (s scopedResolver) ResolveValue(value string) (string, error) {
	return s.r.resolveValue(s.r.ctx, s.scope, value)
}

func (s scopedResolver) ResolveValueContext(ctx context.Context, value string) (string, error) {
	if ctx == nil {
		ctx = s.r.ctx
	}
	return s.r.resolveValue(ctx, s.scope, value)
}

// WithAdmissionCheck installs check as the expansion-time admission gate of
// the resolver. The option is carried by RebaseShellResolverEnv together with
// the expander and the base context, so a RUSH_ env rebasing cannot produce an
// unguarded resolver. A nil check installs nothing.
func WithAdmissionCheck(check AdmissionCheck) ShellResolverOption {
	return func(r *shellVariableResolver) {
		if check != nil {
			r.admission = check
		}
	}
}

// ShellResolverAdmission returns the admission check configured on resolver
// and whether resolver is this package's shell resolver at all: ok is false
// for any other implementation (including nil), and the caller must not
// assume preservation for those — a RUSH_ env rebasing cannot inspect a
// foreign resolver, so the rebase fallback fails closed on them instead of
// building an unguarded one.
func ShellResolverAdmission(resolver VariableResolver) (AdmissionCheck, bool) {
	r, ok := resolver.(*shellVariableResolver)
	if !ok || r == nil {
		return nil, false
	}
	return r.admission, true
}

// AdmissionDenied reports err when it carries ErrAdmissionDenied, so callers
// that swallow ordinary resolution errors can still propagate a terminal
// admission denial (fail closed).
func AdmissionDenied(err error) error {
	if err != nil && errors.Is(err, ErrAdmissionDenied) {
		return err
	}
	return nil
}

// WithExpander overrides the expansion function used by the resolver.
// Primarily intended for tests; production callers should not need this.
func WithExpander(e Expander) ShellResolverOption {
	return func(r *shellVariableResolver) {
		if e != nil {
			r.expand = e
		}
	}
}

// WithContext binds a base context that every ResolveValue call on the
// resulting resolver derives its per-call timeout from (via
// context.WithTimeout(ctx, resolveTimeout)), instead of the package
// default of context.Background().
//
// This lets a caller with its own cancellation source — e.g.
// reloadFromDiskUnlocked, which now receives the ctx originally passed to
// ReloadFromDisk — cause an in-flight shell substitution to abort as soon
// as THAT ctx is cancelled (app shutdown, a caller-imposed deadline)
// rather than always waiting out the full resolveTimeout ceiling. A nil
// ctx is treated as context.Background(), matching the previous
// unconditional default.
func WithContext(ctx context.Context) ShellResolverOption {
	return func(r *shellVariableResolver) {
		if ctx != nil {
			r.ctx = ctx
		}
	}
}

type shellVariableResolver struct {
	env       env.Env
	expand    Expander
	ctx       context.Context
	admission AdmissionCheck
}

// NewShellVariableResolver returns a VariableResolver that delegates to
// the embedded shell (the same interpreter used by the bash tool and
// hooks). Supported constructs match shell.ExpandValue: $VAR, ${VAR},
// ${VAR:-default}, $(command), quoting, and escapes. Unset variables
// expand to the empty string by default, matching bash; use
// ${VAR:?message} to require a value and fail loudly when it is missing.
// The stricter "unset is always an error" mode is gated globally by
// shell.NoUnset.
func NewShellVariableResolver(e env.Env, opts ...ShellResolverOption) VariableResolver {
	r := &shellVariableResolver{
		env:    e,
		expand: shell.ExpandValue,
		ctx:    context.Background(),
	}
	for _, opt := range opts {
		opt(r)
	}
	return r
}

// ResolveValue resolves shell-style substitution anywhere in the string:
//
//   - $(command) for command substitution, with full quoting and nesting.
//   - $VAR and ${VAR} for environment variables.
//   - ${VAR:-default} / ${VAR:+alt} / ${VAR:?msg} for defaulting.
//
// Unset variables expand to the empty string by default, matching bash.
// Command-substitution failures are always a hard error. Required
// credentials should use ${VAR:?message} so a missing variable fails
// loudly at load time instead of quietly resolving to empty. Global
// strict mode is available via shell.NoUnset for callers that want the
// old nounset-on behaviour back.
func (r *shellVariableResolver) ResolveValue(value string) (string, error) {
	return r.resolveValue(r.ctx, FieldScope{}, value)
}

// ResolveValueContext resolves one value using the caller's operation
// context. A nil context uses the resolver's configured base context.
func (r *shellVariableResolver) ResolveValueContext(ctx context.Context, value string) (string, error) {
	if ctx == nil {
		ctx = r.ctx
	}
	return r.resolveValue(ctx, FieldScope{}, value)
}

func (r *shellVariableResolver) resolveValue(base context.Context, scope FieldScope, value string) (string, error) {
	// Preserve the historical backward-compat contract: a lone "$" is a
	// malformed config value, not a legal literal. The underlying shell
	// parser would accept it as a literal; we reject it here so existing
	// configs that relied on this validation still fail early.
	if value == "$" {
		return "", fmt.Errorf("invalid value format: %s", value)
	}

	if base == nil {
		base = context.Background()
	}
	ctx, cancel := context.WithTimeout(base, resolveTimeout)
	defer cancel()

	// Use-time admission runs here — immediately before each expansion and
	// never as a one-time pre-configure hook — for every scoped resolution
	// with no content predicate: the template grammar decides what launches
	// a shell (command substitution has more spellings than a single "$"
	// scan can enumerate), so gating the resolution itself is bypass-proof.
	// Unscoped resolutions (scope.Provider == "") are never gated. The
	// denial is terminal: tolerant callers detect it via AdmissionDenied.
	if r.admission != nil && scope.Provider != "" {
		if err := r.admission(ctx, scope); err != nil {
			return "", sanitizeResolveError(value, fmt.Errorf("%w: %w", ErrAdmissionDenied, err))
		}
	}

	out, err := r.expand(ctx, value, r.env.Env())
	if err != nil {
		return "", sanitizeResolveError(value, err)
	}
	return out, nil
}

// maxResolveErrBytes bounds the size of the inner error message surfaced
// from a resolution failure. Defense-in-depth on top of shell.ExpandValue's
// own stderr budget: a custom Expander injected via WithExpander, or any
// future non-shell error path, must still produce a user-safe message.
const maxResolveErrBytes = 512

// sanitizeResolveError wraps an expansion error with the user-written
// template (the pre-expansion string — it is what they typed, safe to
// surface) and a bounded, scrubbed rendering of the inner error message.
// Contract:
//
//   - Never includes the resolved (post-expansion) value. This helper
//     only receives the template and err, so a successful expansion
//     result cannot reach it.
//   - May include the template verbatim.
//   - Truncates the inner error's message to maxResolveErrBytes and
//     replaces embedded NULs and other non-printables (except tab and
//     newline) with '?'.
//
// The returned error still unwraps to the original for errors.Is/As so
// callers can inspect typed sentinels; only the rendered message is
// scrubbed.
func sanitizeResolveError(template string, err error) error {
	if err == nil {
		return nil
	}
	return &resolveError{
		template: template,
		msg:      scrubErrorMessage(err.Error()),
		inner:    err,
	}
}

// resolveError is the concrete type returned by sanitizeResolveError.
// Its Error() method returns the template + scrubbed inner message;
// Unwrap exposes the original error so errors.Is/As continue to work.
type resolveError struct {
	template string
	msg      string
	inner    error
}

func (e *resolveError) Error() string {
	return fmt.Sprintf("resolving %q: %s", e.template, e.msg)
}

func (e *resolveError) Unwrap() error { return e.inner }

// scrubErrorMessage bounds the message to maxResolveErrBytes bytes and
// replaces non-printable bytes (anything outside ASCII printable, tab, or
// newline) with '?'. Mirrors shell.sanitizeStderr but operates on a
// string rather than raw command stderr and runs at the config layer,
// so arbitrary Expander error text is also sanitized.
func scrubErrorMessage(s string) string {
	if len(s) > maxResolveErrBytes {
		s = s[:maxResolveErrBytes]
	}
	out := make([]byte, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\t' || c == '\n' || (c >= 0x20 && c < 0x7f) {
			out[i] = c
			continue
		}
		out[i] = '?'
	}
	return string(out)
}

// RebaseShellResolverEnv returns a VariableResolver over e that preserves
// the expander override and bound base context of resolver when resolver is
// this package's shell resolver; it returns nil for any other resolver
// implementation. load_providers.go uses it to swap the env overlay on an
// existing resolver without reaching into the unexported concrete type. The
// admission check (WithAdmissionCheck) travels with the expander and the
// context: a rebased resolver must never lose its consent gate.
func RebaseShellResolverEnv(resolver VariableResolver, e env.Env) VariableResolver {
	r, ok := resolver.(*shellVariableResolver)
	if !ok {
		return nil
	}
	return NewShellVariableResolver(e, WithExpander(r.expand), WithContext(r.ctx), WithAdmissionCheck(r.admission))
}
