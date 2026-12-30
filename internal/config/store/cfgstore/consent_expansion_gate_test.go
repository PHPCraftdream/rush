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
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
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
		DataDirectory:  func(string) (string, error) { return p.dataDir, nil },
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

// baselineReloadFixture installs the known offline global baseline: one
// provider, one hook, one MCP server and a literal project network proxy —
// nothing that touches the network or the shell.
func baselineReloadFixture(t *testing.T) (consentProject, string) {
	t.Helper()
	p := newConsentProject(t)
	globalPath := filepath.Join(filepath.Dir(p.root), "global-data", "rush.json")
	writeConsentJSON(t, globalPath, map[string]any{
		"options": map[string]any{
			"disable_default_providers": true,
			"network":                   map[string]any{"proxy": "http://127.0.0.1:1"},
		},
		"providers": map[string]any{"globalp": map[string]any{
			"type":     catwalk.TypeOpenAICompat,
			"api_key":  "global-key",
			"base_url": "https://global.invalid/v1",
			"models":   []any{map[string]any{"id": "gm"}},
		}},
		"hooks": map[string]any{"PreToolUse": []any{map[string]any{"command": "echo global"}}},
		"mcp":   map[string]any{"mine": map[string]any{"type": "stdio", "command": "global-server"}},
	})
	return p, globalPath
}

// The reload path must purge the broken project document and the rotated
// global values from the published generation for the global-only fallback:
// a failed strict reload publishes the saved global baseline, whether the
// settings lock makes the consent change a hard refusal (locked case) or the
// candidate merely fails to assemble (unlocked case). Mutation oracle: remove
// the global-only fallback publish call after the failed reload and the
// approved project blocks stay in the published cfg.
func TestLockedReloadPublishesGlobalBaselineAfterRevoke(t *testing.T) {
	for name, locked := range map[string]bool{"locked": true, "unlocked": false} {
		t.Run(name, func(t *testing.T) {
			p, globalPath := baselineReloadFixture(t)
			// The consent gate itself is process-global and ON for both
			// cases; "locked" adds only the settings lock, which is what
			// turns a consent change into a hard ErrConsentEpochChanged
			// refusal (see newConsentReloadHold).
			restoreConsent := config.SetProjectConsentRequired(true)
			t.Cleanup(restoreConsent)
			pending := p.pending(t)
			require.NotEmpty(t, pending)
			require.NoError(t, config.ApproveProjectCommands(p.root, p.dataDir, pending))

			if locked {
				lockSettings(t, globalPath, "pw")
				config.SetProcessPassword("pw")
			}

			// Positive control: the approved Load publishes the project blocks
			// alongside the global ones.
			store := p.load(t)
			_, ok := store.Config().Providers.Get("custom")
			require.True(t, ok, "positive control: the approved project provider is published")
			require.Len(t, store.Config().Hooks["PreToolUse"], 2, "positive control: the project and global hooks are both published")
			require.Contains(t, store.Config().MCP, "local", "positive control: the approved project MCP server is published")

			removed, err := config.RevokeProjectCommands(p.root, p.dataDir)
			require.NoError(t, err)
			require.NotEmpty(t, removed)

			// Break the project document and rotate the global values AFTER the
			// revoke, preserving the settings lock field via the existing JSON
			// helper pair (read, decode, writeConsentJSON).
			if locked {
				// Malformed bytes: the lock refusal fires before any
				// candidate work, so the document is never decoded.
				require.NoError(t, os.WriteFile(filepath.Join(p.root, "rush.json"), []byte("{damaged"), 0o600))
			} else {
				// Syntactically valid JSON with an invalid typed field:
				// the unlocked reload reaches candidate assembly, which
				// fails on the non-bool disable_default_providers and
				// lists the project rush.json path among the refused
				// config paths.
				require.NoError(t, os.WriteFile(filepath.Join(p.root, "rush.json"),
					[]byte(`{"options":{"disable_default_providers":"not-a-bool"}}`), 0o600))
			}
			data, err := os.ReadFile(globalPath)
			require.NoError(t, err)
			var doc map[string]any
			require.NoError(t, json.Unmarshal(data, &doc))
			doc["options"].(map[string]any)["network"] = map[string]any{"proxy": "http://127.0.0.1:9"}
			doc["providers"] = map[string]any{"globalp": map[string]any{
				"type":     catwalk.TypeOpenAICompat,
				"api_key":  "rotated-key",
				"base_url": "https://rotated.invalid/v1",
				"models":   []any{map[string]any{"id": "gm"}},
			}}
			doc["hooks"] = map[string]any{"PreToolUse": []any{map[string]any{"command": "echo rotated"}}}
			writeConsentJSON(t, globalPath, doc)

			before := store.Generation()
			err = store.ReloadFromDisk(context.Background())
			require.Error(t, err)
			if locked {
				// A settings lock turns the consent change into a hard
				// refusal before any candidate work.
				require.ErrorIs(t, err, cfgstore.ErrConsentEpochChanged)
			} else {
				// Unlocked, the refusal comes from the candidate assembly,
				// whose error lists the refused config paths — the broken
				// project document's rush.json path among them.
				require.ErrorContains(t, err, "rush.json")
			}
			require.Equal(t, before+1, store.Generation(), "the failed reload must publish a global-only fallback")

			// The broken project document and the rotated global values must
			// be purged from the published generation.
			cfg := store.Config()
			globalp, ok := cfg.Providers.Get("globalp")
			require.True(t, ok)
			require.Equal(t, "global-key", globalp.APIKey, "the fallback keeps the original global provider key")
			require.Equal(t, "https://global.invalid/v1", globalp.BaseURL)
			require.NotNil(t, cfg.Options.Network)
			require.Equal(t, "http://127.0.0.1:1", cfg.Options.Network.Proxy, "the fallback keeps the original proxy")
			require.Len(t, cfg.Hooks["PreToolUse"], 1)
			require.Equal(t, "echo global", cfg.Hooks["PreToolUse"][0].Command, "the fallback keeps the original global hook")
			_, ok = cfg.Providers.Get("custom")
			require.False(t, ok, "the old project provider must not be in the kept generation")
			require.NotContains(t, cfg.MCP, "local")
			require.NotContains(t, cfg.MCP, "external")
			// The original global gates are preserved: global-only values
			// need no admission and the revoked project network is gone.
			require.Nil(t, cfg.ProviderAdmission("globalp"))
			require.Nil(t, cfg.ProviderAdmission(""))
		})
	}
}

// countMarkerLines counts the sentinel's appends: each expansion appends one
// "ran" line to the marker file.
func countMarkerLines(t *testing.T, marker string) int {
	t.Helper()
	data, err := os.ReadFile(marker)
	require.NoError(t, err)
	return strings.Count(string(data), "ran")
}

// The global substitution pipeline must run exactly once per phase: the
// initial load expands every global sentinel once and a healthy reload
// expands them once more — never twice. Mutation oracle: re-adding an eager
// PrepareGlobalBaseline call on the load or healthy-reload path expands the
// global sentinel twice per phase and the count assertions fail.
func TestGlobalSubstitutionRunsOncePerLoadAndReload(t *testing.T) {
	p := newConsentProject(t)
	marker := filepath.Join(filepath.Dir(p.root), "expanded")
	global := filepath.Join(filepath.Dir(p.root), "global-data", "rush.json")
	writeConsentJSON(t, global, map[string]any{
		"options": map[string]any{"disable_default_providers": true},
		"providers": map[string]any{"globalp": map[string]any{
			"type": catwalk.TypeOpenAICompat,
			// A shell sentinel APPENDING an observable line: a double
			// expansion doubles the marker's line count.
			"api_key":  "$(echo ran >> '" + filepath.ToSlash(marker) + "'; echo key)",
			"base_url": "https://example.invalid/v1",
			"models":   []any{map[string]any{"id": "gm"}},
		}},
	})
	writeConsentJSON(t, filepath.Join(p.root, "rush.json"), map[string]any{"options": map[string]any{"disable_default_providers": true}})
	writeConsentJSON(t, filepath.Join(p.root, ".mcp.json"), map[string]any{"mcpServers": map[string]any{}})
	// The only command in the workspace is the global provider's sentinel,
	// which is global-origin and needs no consent: nothing is pending.
	require.Empty(t, p.pending(t))
	store := p.load(t)
	// A custom provider's key is expanded twice per build: for model
	// verification and for validation.
	require.Equal(t, 2, countMarkerLines(t, marker),
		"the load must not expand the sentinel for a fallback")
	globalp, ok := store.Config().Providers.Get("globalp")
	require.True(t, ok, "positive control: the global provider is published")
	require.Contains(t, globalp.APIKey, "echo ran", "a custom provider keeps its key as a template")

	require.NoError(t, store.ReloadFromDisk(context.Background()))
	require.Equal(t, 4, countMarkerLines(t, marker),
		"a healthy reload must expand the sentinel as often as the load, no more")
}

// AutoReload must behave like ReloadFromDisk's deferred fallback: after a
// failed auto reload (consent revoked, project document broken), the
// deferred global-baseline publish runs and the pre-revoke global values —
// not the rotated ones — are what is published. Mutation oracle: replacing
// the deferred s.fallbackToGlobalBaseline() in runReloadLocked (reload.go)
// with nothing lets autoReload keep the revoked generation and the
// assertions fail.
func TestFailedAutoReloadFallsBackToGlobalBaseline(t *testing.T) {
	p, globalPath := baselineReloadFixture(t)
	restoreConsent := config.SetProjectConsentRequired(true)
	t.Cleanup(restoreConsent)
	pending := p.pending(t)
	require.NotEmpty(t, pending)
	require.NoError(t, config.ApproveProjectCommands(p.root, p.dataDir, pending))

	// Positive control: the approved Load publishes the project blocks
	// alongside the global ones.
	store := p.load(t)
	_, ok := store.Config().Providers.Get("custom")
	require.True(t, ok, "positive control: the approved project provider is published")
	require.Len(t, store.Config().Hooks["PreToolUse"], 2, "positive control: the project and global hooks are both published")
	require.Contains(t, store.Config().MCP, "local", "positive control: the approved project MCP server is published")

	removed, err := config.RevokeProjectCommands(p.root, p.dataDir)
	require.NoError(t, err)
	require.NotEmpty(t, removed)

	// Break the project document and rotate the global values AFTER the
	// revoke, so the fallback must publish the ORIGINAL saved global bytes,
	// never a fresh read of the rotated document.
	require.NoError(t, os.WriteFile(filepath.Join(p.root, "rush.json"),
		[]byte(`{"options":{"disable_default_providers":"not-a-bool"}}`), 0o600))
	data, err := os.ReadFile(globalPath)
	require.NoError(t, err)
	var doc map[string]any
	require.NoError(t, json.Unmarshal(data, &doc))
	doc["options"].(map[string]any)["network"] = map[string]any{"proxy": "http://127.0.0.1:9"}
	doc["providers"] = map[string]any{"globalp": map[string]any{
		"type":     catwalk.TypeOpenAICompat,
		"api_key":  "rotated-key",
		"base_url": "https://rotated.invalid/v1",
		"models":   []any{map[string]any{"id": "gm"}},
	}}
	doc["hooks"] = map[string]any{"PreToolUse": []any{map[string]any{"command": "echo rotated"}}}
	writeConsentJSON(t, globalPath, doc)

	before := store.Generation()
	err = store.AutoReload(context.Background())
	require.Error(t, err, "the revoked, broken auto reload must fail")
	require.Equal(t, before+1, store.Generation(),
		"the failed auto reload must publish a global-only fallback generation")

	cfg := store.Config()
	globalp, ok := cfg.Providers.Get("globalp")
	require.True(t, ok)
	require.Equal(t, "global-key", globalp.APIKey, "the fallback keeps the original global provider key")
	require.Equal(t, "https://global.invalid/v1", globalp.BaseURL)
	require.NotNil(t, cfg.Options.Network)
	require.Equal(t, "http://127.0.0.1:1", cfg.Options.Network.Proxy, "the fallback keeps the original proxy")
	require.Len(t, cfg.Hooks["PreToolUse"], 1)
	require.Equal(t, "echo global", cfg.Hooks["PreToolUse"][0].Command, "the fallback keeps the original global hook")
	_, ok = cfg.Providers.Get("custom")
	require.False(t, ok, "the old project provider must not be in the kept generation")
	require.NotContains(t, cfg.MCP, "local")
	require.NotContains(t, cfg.MCP, "external")
}
