package cfgstore_test

// Deterministic barrier/sentinel regression for the field-scoped
// expansion-time consent admission (plan A.4-4a0): the project provider's
// api_key template is a real shell sentinel whose execution is observable on
// disk. A revoke committed behind a barrier — installed immediately before
// the admission comparison but OUTSIDE the removable check (admit's publish
// call; the one-line mutation `return a.publish(ctx, ...) -> return nil`
// keeps the barrier firing) — must leave the project sentinel unexecuted and
// refuse the candidate. Field provenance is asserted deterministically
// against the stale post-revoke screen (global api_key exempt, project
// api_key denied), NOT from process ordering; the positive controls prove
// both commands run when consented. A RUSH_ overlay exercises the real
// Load-path rebase. Removal oracle: dropping only the expansion-time
// admission lets the barrier fire, the sentinel then executes and the
// zero-execution assertion fails.

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"charm.land/catwalk/pkg/catwalk"
	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/config/domains/datadir"
	envresolve "github.com/PHPCraftdream/rush/internal/config/model/envresolve"
	"github.com/PHPCraftdream/rush/internal/config/store/cfgstore"
	"github.com/stretchr/testify/require"
)

// barrierAdmitHook swaps the expansion-time admission seam for a
// deterministic one-shot barrier: the first admission decision signals
// entered and blocks until release; later decisions pass immediately.
// release is idempotent and run via t.Cleanup so the Load goroutine can never
// leak behind a fatal on any test path.
func barrierAdmitHook(t *testing.T) (entered <-chan struct{}, release func()) {
	t.Helper()
	enteredCh := make(chan struct{})
	releaseCh := make(chan struct{})
	var once, releaseOnce sync.Once
	previous := *cfgstore.ConsentAdmitHook
	*cfgstore.ConsentAdmitHook = func() {
		once.Do(func() {
			close(enteredCh)
			<-releaseCh
		})
	}
	t.Cleanup(func() {
		*cfgstore.ConsentAdmitHook = previous
		releaseOnce.Do(func() { close(releaseCh) })
	})
	return enteredCh, func() { releaseOnce.Do(func() { close(releaseCh) }) }
}

// addGlobalProviders defines two global-only providers: globalp (no own
// network override — inherits candidate options.network) and ownnet (own
// network block). Their api_key sentinels are real shell commands writing
// observable markers.
func (p consentProject) addGlobalProviders(t *testing.T, marker string) {
	t.Helper()
	writeConsentJSON(t, filepath.Join(filepath.Dir(p.root), "global-data", "rush.json"), map[string]any{
		"mcp": map[string]any{"mine": map[string]any{"type": "stdio", "command": "global-server"}},
		"providers": map[string]any{
			"globalp": map[string]any{
				"type":     catwalk.TypeOpenAICompat,
				"base_url": "https://example.invalid/v1",
				"api_key":  "$(printf g > '" + filepath.ToSlash(marker) + "'; echo g)",
				"models":   []any{map[string]any{"id": "gm"}},
			},
			"ownnet": map[string]any{
				"type":     catwalk.TypeOpenAICompat,
				"base_url": "https://example.invalid/v1",
				"api_key":  "$(printf o > '" + filepath.ToSlash(marker) + ".ownnet'; echo o)",
				"network":  map[string]any{"proxy": "http://127.0.0.1:2"},
				"models":   []any{map[string]any{"id": "om"}},
			},
			"proxynone": map[string]any{
				"type":     catwalk.TypeOpenAICompat,
				"base_url": "https://example.invalid/v1",
				"api_key":  "$(printf n > '" + filepath.ToSlash(marker) + ".proxynone'; echo n)",
				"network":  map[string]any{"proxy": "none"},
				"models":   []any{map[string]any{"id": "nm"}},
			},
			"dnsonly": map[string]any{
				"type":     catwalk.TypeOpenAICompat,
				"base_url": "https://example.invalid/v1",
				"api_key":  "$(printf d > '" + filepath.ToSlash(marker) + ".dnsonly'; echo d)",
				"network":  map[string]any{"dns_server": "1.1.1.1"},
				"models":   []any{map[string]any{"id": "dm"}},
			},
		},
	})
}

// A revoke committed between artefact capture and the expansion-time
// admission denies the PROJECT field's expansion with zero sentinel
// executions; a RUSH_ overlay exercises the real Load-path rebase. Global
// exemption is proven deterministically against the stale post-revoke
// screen, not from process ordering.
func TestConsentExpansionGateBlocksProjectSentinelAfterRevoke(t *testing.T) {
	p := newConsentProject(t)
	// Non-empty RUSH_ overlay: the candidate resolver is rebased inside the
	// real Load path and must keep the field-scoped admission option.
	t.Setenv("RUSH_TEST_OVERLAY", "1")

	entered, release := barrierAdmitHook(t)
	defer release()
	pending := p.pending(t)
	require.NotEmpty(t, pending)
	require.NoError(t, config.ApproveProjectCommands(p.root, p.dataDir, pending))
	// Capture the screen BEFORE the revoke: it must hold the same stale
	// artefact the candidate was built from for the deterministic exemption
	// assertions below.
	staleScreen := cfgstore.NewConsentScreen(p.root)
	require.NotNil(t, staleScreen)

	loadDone := make(chan error, 1)
	go func() {
		_, err := config.Load(p.root, p.dataDir, false)
		loadDone <- err
	}()
	var loadErr error
	select {
	case <-entered:
	case loadErr = <-loadDone:
		// The gate never installed (e.g. the option was dropped): Load
		// finishes early with the sentinel executed — the assertions below
		// fail and name the mutation.
		require.ErrorIs(t, loadErr, cfgstore.ErrConsentEpochChanged)
		require.NoFileExists(t, p.marker, "the project sentinel must not execute without admission")
		return
	case <-time.After(60 * time.Second):
		t.Fatal("timed out waiting for the expansion-time admission")
	}
	// Zero sentinel executions BEFORE the error surfaces.
	require.NoFileExists(t, p.marker, "the project sentinel must not execute before admission")

	// "Another process" revokes while the candidate is held between capture
	// and the first admission decision.
	removed, err := config.RevokeProjectCommands(p.root, p.dataDir)
	require.NoError(t, err)
	require.NotEmpty(t, removed)
	release()

	loadErr = <-loadDone
	require.ErrorIs(t, loadErr, cfgstore.ErrConsentEpochChanged)
	require.NoFileExists(t, p.marker, "the revoked project's shell sentinel must not execute")

	// Deterministic field provenance on the screen captured BEFORE the
	// revoke (now stale against the revoked record): the project api_key
	// scope is denied; the global provider's api_key — the same scope shape
	// a global-only resolution takes — is exempt.
	check := staleScreen.AdmissionCheck(
		map[string]bool{"custom": true},
		map[string]map[string]bool{"custom": {"api_key": true}},
	)
	require.ErrorIs(t, check(context.Background(), envresolve.FieldScope{Provider: "custom", Field: "api_key"}), cfgstore.ErrConsentEpochChanged)
	require.NoError(t, check(context.Background(), envresolve.FieldScope{Provider: "globalp", Field: "api_key"}))
	// A field the project documents do not name on a mixed id is
	// global-inherited and stays exempt.
	require.NoError(t, check(context.Background(), envresolve.FieldScope{Provider: "custom", Field: "base_url"}))
}

// Positive control, global network: with consent intact both the project and
// the global (network-inheriting) provider expand their sentinels through
// the real shell and the load succeeds.
func TestConsentExpansionGateExpandsSentinelWhenConsented(t *testing.T) {
	p := newConsentProject(t)
	p.addGlobalProviders(t, p.marker+".global")
	pending := p.pending(t)
	require.NotEmpty(t, pending)
	require.NoError(t, config.ApproveProjectCommands(p.root, p.dataDir, pending))
	p.load(t)
	require.FileExists(t, p.marker)
	require.FileExists(t, p.marker+".global")
}

// Network provenance and the pinned admission: with PROJECT options.network
// every provider without its own network override (globalp included) is
// tainted and denied after a revoke, while a provider with its own network
// block stays exempt; with global-only network the same provider is exempt.
func TestProjectScopedProvidersAndPinnedNetworkAdmission(t *testing.T) {
	p := newConsentProject(t)
	p.addGlobalProviders(t, p.marker+".global")
	// Project-tier options.network: tags the "" provider id; the proxy URL is
	// a literal, so no new command and the existing approvals still hold.
	writeConsentJSON(t, filepath.Join(p.root, "rush.json"), map[string]any{
		"options": map[string]any{
			"disable_default_providers": true,
			"network":                   map[string]any{"proxy": "http://127.0.0.1:1"},
			"worktree":                  map[string]any{"before_commit": []any{map[string]any{"cmd": []any{"make"}}}},
		},
		"providers": map[string]any{"custom": map[string]any{
			"api_key":  "$(echo ran > '" + filepath.ToSlash(p.marker) + "'; echo key)",
			"base_url": "https://example.invalid/v1",
			"models":   []any{map[string]any{"id": "model"}},
		}},
		"hooks": map[string]any{"PreToolUse": []any{map[string]any{"command": "echo first"}}},
		"mcp":   map[string]any{"local": map[string]any{"type": "stdio", "command": "project-server"}},
	})

	assembled, err := cfgstore.AssembleCandidate(cfgstore.CandidateSpec{
		WorkingDir:     p.root,
		GlobalDataPath: filepath.Join(filepath.Dir(p.root), "global-data"),
		DataDirectory:  func(string) string { return p.dataDir },
	})
	require.NoError(t, err)
	scoped := cfgstore.ProjectScopedProviders(assembled)
	fields := cfgstore.ProjectScopedFields(assembled)
	require.True(t, scoped["custom"], "project doc provider must be scoped")
	require.True(t, scoped[""], "project options.network must tag the empty id")
	require.False(t, scoped["globalp"], "the global-only provider id stays untagged")
	require.True(t, fields["custom"]["api_key"], "field provenance is exact")
	require.True(t, fields["custom"]["base_url"], "the project fixture names base_url, so it is tainted")
	require.False(t, fields["custom"]["header.X-Key"], "fields the fixture does not name are untainted")
	require.Empty(t, fields["globalp"], "global-only provider has no project field provenance")

	pending := p.pending(t)
	require.NotEmpty(t, pending)
	require.NoError(t, config.ApproveProjectCommands(p.root, p.dataDir, pending))
	store := p.load(t)

	// Project network: "" (the network itself), the project provider, the
	// network-INHERITING global provider and the DNS-only overrider (the
	// project proxy is not overridden) are all gated; providers overriding
	// the proxy — a real proxy or "none" — are exempt.
	require.NotNil(t, store.Config().ProviderAdmission(""))
	require.NotNil(t, store.Config().ProviderAdmission("custom"))
	require.NotNil(t, store.Config().ProviderAdmission("globalp"), "globalp inherits the project network unchecked")
	require.NotNil(t, store.Config().ProviderAdmission("dnsonly"), "dnsonly leaves the project proxy inherited")
	require.Nil(t, store.Config().ProviderAdmission("ownnet"), "ownnet overrides the project proxy")
	require.Nil(t, store.Config().ProviderAdmission("proxynone"), "proxy none overrides the project proxy")

	// After a revoke every pinned gate denies (ProjectConsentError family,
	// multiwrapped with ErrConsentEpochChanged and ErrAdmissionDenied).
	removed, err := config.RevokeProjectCommands(p.root, p.dataDir)
	require.NoError(t, err)
	require.NotEmpty(t, removed)
	require.ErrorIs(t, store.Config().ProviderAdmission("")(context.Background()), cfgstore.ErrConsentEpochChanged)
	require.ErrorIs(t, store.Config().ProviderAdmission("custom")(context.Background()), cfgstore.ErrConsentEpochChanged)
	require.ErrorIs(t, store.Config().ProviderAdmission("globalp")(context.Background()), cfgstore.ErrConsentEpochChanged)
	require.ErrorIs(t, store.Config().ProviderAdmission("dnsonly")(context.Background()), cfgstore.ErrConsentEpochChanged)
	require.Nil(t, store.Config().ProviderAdmission("ownnet"))
	require.Nil(t, store.Config().ProviderAdmission("proxynone"))
}

// Global-only network positive control: the same global provider inherits no
// project network and stays exempt; the project provider remains gated.
func TestGlobalNetworkProviderExemptWithoutProjectNetwork(t *testing.T) {
	p := newConsentProject(t)
	p.addGlobalProviders(t, p.marker+".global")
	pending := p.pending(t)
	require.NotEmpty(t, pending)
	require.NoError(t, config.ApproveProjectCommands(p.root, p.dataDir, pending))
	store := p.load(t)
	require.Nil(t, store.Config().ProviderAdmission(""))
	require.Nil(t, store.Config().ProviderAdmission("globalp"))
	require.NotNil(t, store.Config().ProviderAdmission("custom"))
}

// The reload path must screen through the SAME strict screen the Load path
// uses: a strict store's ReloadFromDisk captures the artefact before
// assembly, gates the candidate resolver's expansions, and pins
// ProviderAdmission on the published cfg. A revoke committed mid-reload —
// behind the ReloadAfterExternalReadForTest barrier, which fires after the
// external documents are read and BEFORE candidate Configure, independent of
// the admission seam — through the ACTUAL ReloadFromDisk, not a hand-built
// candidate, must leave the sentinel unexecuted and refuse the reload.
// Mutation oracle: dropping `strict` from the reload screen literal
// (reload.go) makes AdmissionCheck nil; the revoke is still committed
// mid-call, the sentinel then executes (marker appears) and the test fails
// on the marker alone — even though the reload still fails at publication.
func TestConsentReloadGateBlocksSentinelAfterRevoke(t *testing.T) {
	p := newConsentProject(t)
	pending := p.pending(t)
	require.NotEmpty(t, pending)
	require.NoError(t, config.ApproveProjectCommands(p.root, p.dataDir, pending))
	store := p.load(t)
	require.FileExists(t, p.marker, "positive control: the approved Load expands the sentinel")
	require.NoError(t, os.Remove(p.marker))

	entered := make(chan struct{})
	var releaseOnce sync.Once
	releaseCh := make(chan struct{})
	previous := *store.ReloadAfterExternalReadForTest()
	*store.ReloadAfterExternalReadForTest() = func() {
		if previous != nil {
			previous()
		}
		close(entered)
		<-releaseCh
	}
	release := func() { releaseOnce.Do(func() { close(releaseCh) }) }
	t.Cleanup(func() {
		*store.ReloadAfterExternalReadForTest() = previous
		release()
	})

	done := make(chan error, 1)
	go func() { done <- store.ReloadFromDisk(context.Background()) }()
	var reloadErr error
	select {
	case <-entered:
	case reloadErr = <-done:
		// The reload failed before it even reached the barrier (e.g. a
		// migration error): nothing to gate; the assertions below would fail
		// and name the regression.
		require.ErrorIs(t, reloadErr, cfgstore.ErrConsentEpochChanged)
		require.NoFileExists(t, p.marker, "the project sentinel must not execute without admission")
		return
	case <-time.After(60 * time.Second):
		t.Fatal("timed out waiting for the reload's external-read barrier")
	}
	require.NoFileExists(t, p.marker, "the project sentinel must not execute before the revoke")

	removed, err := config.RevokeProjectCommands(p.root, p.dataDir)
	require.NoError(t, err)
	require.NotEmpty(t, removed)
	release()

	reloadErr = <-done
	require.ErrorIs(t, reloadErr, cfgstore.ErrConsentEpochChanged)
	require.NoFileExists(t, p.marker, "the revoked reload must not execute the shell sentinel")
}

// A reload that succeeds while consented must pin the admission on the
// published cfg: a revoke AFTER the successful reload still denies dispatch
// through store.Config().ProviderAdmission — the pinned gate, never
// re-stamped. Mutation oracle: dropping `strict` from the reload screen
// literal makes ProviderAdmission nil and this test fails.
func TestConsentReloadPinsProviderAdmissionAgainstLaterRevoke(t *testing.T) {
	p := newConsentProject(t)
	pending := p.pending(t)
	require.NotEmpty(t, pending)
	require.NoError(t, config.ApproveProjectCommands(p.root, p.dataDir, pending))
	store := p.load(t)
	before := store.Generation()
	require.NoError(t, store.ReloadFromDisk(context.Background()), "positive control: the consented reload succeeds")
	require.Equal(t, before+1, store.Generation(), "a real reload must publish a new generation — a no-op reload must not pass")
	require.FileExists(t, p.marker)

	removed, err := config.RevokeProjectCommands(p.root, p.dataDir)
	require.NoError(t, err)
	require.NotEmpty(t, removed)

	gate := store.Config().ProviderAdmission("custom")
	require.NotNil(t, gate, "a strict reload must pin the provider admission on the published cfg")
	require.ErrorIs(t, gate(context.Background()), cfgstore.ErrConsentEpochChanged)
}

// ResolveModelContextWindow consults the confirmed-models cache: the pinned
// consent gate is checked only AFTER the cache-existence test (a cache miss
// costs no admission and no expansion), and a revoke denies the lookup with
// ErrConsentEpochChanged through the pinned cfg gate. The cache is written
// AFTER the approved Load; only its existence matters here. The custom
// provider keeps its api_key TEMPLATE in the pinned cfg (load_providers.go
// validates but never assigns the expanded key on the custom path), so the
// positive lookup genuinely re-expands the sentinel. Mutation
// oracles: gating on a cache miss (behaviour change) fails the cache-absent
// assertion; dropping the pinned-gate recheck in the lower helper fails the
// ErrConsentEpochChanged assertion.
func TestResolveModelContextWindowGatesAfterRevokeOnlyWithCache(t *testing.T) {
	p := newConsentProject(t)
	pending := p.pending(t)
	require.NotEmpty(t, pending)
	require.NoError(t, config.ApproveProjectCommands(p.root, p.dataDir, pending))
	store := p.load(t)
	require.FileExists(t, p.marker)
	require.NoError(t, os.Remove(p.marker))

	cache := datadir.CachePathFor("confirmed-models-custom")
	require.NoError(t, os.MkdirAll(filepath.Dir(cache), 0o700))
	require.NoError(t, os.WriteFile(cache, []byte("{}"), 0o600))

	// Positive control, pre-revoke: consent intact, the lookup succeeds AND
	// re-expands the sentinel (the custom provider's key stays a template).
	_, _, _, err := store.ResolveModelContextWindow("custom", "model")
	require.NoError(t, err)
	require.FileExists(t, p.marker, "the sentinel must re-expand while consented and the cache exists")
	require.NoError(t, os.Remove(p.marker), "clear the marker for the post-revoke assertion")

	removed, err := config.RevokeProjectCommands(p.root, p.dataDir)
	require.NoError(t, err)
	require.NotEmpty(t, removed)

	_, _, _, err = store.ResolveModelContextWindow("custom", "model")
	require.ErrorIs(t, err, cfgstore.ErrConsentEpochChanged)
	require.NoFileExists(t, p.marker, "the revoked provider must not expand for a context-window lookup")

	// Cache absent: no admission gate, no error — behaviour preserved.
	require.NoError(t, os.Remove(cache))
	_, _, _, err = store.ResolveModelContextWindow("custom", "model")
	require.NoError(t, err)
	require.NoFileExists(t, p.marker)
}
