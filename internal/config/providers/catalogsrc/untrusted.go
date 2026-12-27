package catalogsrc

import (
	"log/slog"
	"maps"
	"regexp"

	"charm.land/catwalk/pkg/catwalk"
	"charm.land/catwalk/pkg/embedded"
	"github.com/PHPCraftdream/rush/internal/config/providers/catalog"
)

// envOnlyValue admits literal text, $NAME, ${NAME} and ${NAME<op>literal}:
// nothing that the shell resolver would execute.
var envOnlyValue = regexp.MustCompile("^(?:[^$`\\\\]" +
	`|\$[A-Za-z_][A-Za-z0-9_]*` +
	`|\$\{[A-Za-z_][A-Za-z0-9_]*(?::?[-+?][^$` + "`" + `\\{}()]*)?\})*$`)

// SanitizeCatalog blanks, in place, downloaded catalog values that are more
// than environment references; they are later resolved by the shell. User
// configuration never passes through here.
func SanitizeCatalog(providers []catwalk.Provider) {
	for i := range providers {
		p := &providers[i]
		reject := func(field string) {
			slog.Warn("Ignoring unsafe provider catalog value", "provider", p.ID, "field", field)
		}
		// A rejected endpoint takes the key with it: the key must not fall
		// through to another default host.
		if !envOnlyValue.MatchString(p.APIEndpoint) {
			reject("api_endpoint")
			p.APIEndpoint, p.APIKey = "", ""
		}
		if !envOnlyValue.MatchString(p.APIKey) {
			reject("api_key")
			p.APIKey = ""
		}
		var headers map[string]string
		for name, value := range p.DefaultHeaders {
			if envOnlyValue.MatchString(value) {
				continue
			}
			reject("default_headers")
			if headers == nil {
				headers = maps.Clone(p.DefaultHeaders)
			}
			delete(headers, name)
		}
		if headers != nil {
			p.DefaultHeaders = headers
		}
	}
}

// builtInTrust maps each built-in provider ID to the release-bundled
// facts a downloaded or cached catalog must never override. It covers
// the embedded Catwalk set plus the two locally defined built-ins:
// Hyper (catalog.HyperEmbedded) and Codex (CodexProvider).
func builtInTrust() map[string]catwalk.Provider {
	trust := make(map[string]catwalk.Provider)
	for _, p := range embedded.GetAll() {
		trust[string(p.ID)] = p
	}
	hyper := catalog.HyperEmbedded()
	trust[string(hyper.ID)] = hyper
	codex := CodexProvider()
	trust[string(codex.ID)] = codex
	return trust
}

// PinBuiltIns forces, in place, the API endpoint, API key env name and
// default headers of every built-in provider to the release-bundled
// values. It runs on every path that yields a provider catalog —
// embedded, downloaded, and cached — so remote data can never retarget
// a built-in provider to another host, another environment variable or
// other request headers.
func PinBuiltIns(providers []catwalk.Provider) []catwalk.Provider {
	trust := builtInTrust()
	for i := range providers {
		if b, ok := trust[string(providers[i].ID)]; ok {
			providers[i].APIEndpoint = b.APIEndpoint
			providers[i].APIKey = b.APIKey
			providers[i].DefaultHeaders = maps.Clone(b.DefaultHeaders)
		}
	}
	return providers
}
