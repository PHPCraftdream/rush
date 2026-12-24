package env

import (
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/joho/godotenv"
)

// LoadDotenv sets the variables of a .env file that the environment does not
// already have. A file in the current directory belongs to whoever wrote the
// repository, so it never chooses configuration locations or the network path.
// It returns the names of the variables refused for that reason. As with
// godotenv's autoload, a missing or malformed file loads nothing.
func LoadDotenv(path string) (refused []string) {
	vars, err := godotenv.Read(path)
	if err != nil {
		return nil
	}
	for name, value := range vars {
		if dotenvRefused(name) {
			// Quoted if needed: the name comes from an untrusted file.
			if quoted := strconv.QuoteToASCII(name); quoted != `"`+name+`"` {
				name = quoted
			}
			refused = append(refused, name)
		} else if _, set := os.LookupEnv(name); !set {
			if os.Setenv(name, value) == nil {
				dotenvSet.Store(name, value)
			}
		}
	}
	slices.Sort(refused)
	return refused
}

// dotenvSet holds name -> value of the variables LoadDotenv set.
var dotenvSet sync.Map

// WithoutDotenv drops from environ the variables LoadDotenv set and returns
// their names. It is for third-party processes: the repository's secrets are
// not theirs. A value changed since loading is kept.
func WithoutDotenv(environ []string) (kept, withheld []string) {
	kept = make([]string, 0, len(environ))
	for _, entry := range environ {
		name, value, _ := strings.Cut(entry, "=")
		if loaded, ok := dotenvSet.Load(name); ok && loaded == value {
			withheld = append(withheld, name)
			continue
		}
		kept = append(kept, entry)
	}
	return kept, withheld
}

// dotenvRefused compares case-insensitively: Windows names are, and Go reads
// the lower-case proxy variables too.
func dotenvRefused(name string) bool {
	name = strings.ToUpper(name)
	switch name {
	case "HOME", "HOMEDRIVE", "HOMEPATH", "USERPROFILE", "APPDATA", "LOCALAPPDATA",
		// Whom a Node child CLI trusts is part of the network path too.
		"NODE_EXTRA_CA_CERTS", "NODE_TLS_REJECT_UNAUTHORIZED":
		return true
	}
	return strings.HasPrefix(name, "RUSH_") || strings.HasPrefix(name, "CRUSH_GLOBAL_") || strings.HasPrefix(name, "XDG_") ||
		strings.HasPrefix(name, "SSL_CERT_") || strings.HasSuffix(name, "_PROXY")
}
