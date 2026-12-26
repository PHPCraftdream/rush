package catalogsrc

import (
	"log/slog"
	"maps"
	"regexp"

	"charm.land/catwalk/pkg/catwalk"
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
