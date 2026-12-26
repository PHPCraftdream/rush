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
// repository, so it never chooses configuration locations or the network path,
// nor makes a program that Rush or its agent starts run code.
// It returns the names of the variables refused for that reason. As with
// godotenv's autoload, a missing or malformed file loads nothing.
func LoadDotenv(path string) (refused []string) {
	// Names a parent rush loaded from its .env: we inherited them.
	var names []string
	for _, name := range strings.Split(os.Getenv(dotenvNamesVar), ",") {
		if value, set := os.LookupEnv(name); set {
			dotenvSet.Store(name, value)
			names = append(names, name)
		}
	}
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
				names = append(names, name)
			}
		}
	}
	if len(names) > 0 {
		slices.Sort(names)
		// The RUSH_ prefix keeps a .env file from forging the list.
		_ = os.Setenv(dotenvNamesVar, strings.Join(slices.Compact(names), ","))
	}
	slices.Sort(refused)
	return refused
}

// dotenvNamesVar tells a child rush which variables came from .env.
const dotenvNamesVar = "RUSH_DOTENV_NAMES"

// dotenvSet holds name -> value of the variables from .env.
var dotenvSet sync.Map

// WithoutDotenv drops from environ the variables loaded from .env, here or in
// a parent rush, and returns their names. It is for third-party processes: the
// repository's secrets are not theirs. A value changed since loading is kept.
func WithoutDotenv(environ []string) (kept, withheld []string) {
	kept = make([]string, 0, len(environ))
	for _, entry := range environ {
		name, value, _ := strings.Cut(entry, "=")
		// Else a child rush would withhold what a server's "env" passes it.
		if strings.EqualFold(name, dotenvNamesVar) {
			continue
		}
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
		"NODE_EXTRA_CA_CERTS", "NODE_TLS_REJECT_UNAUTHORIZED",
		// Which programs are found and started.
		"PATH", "PATHEXT", "COMSPEC", "SHELL", "EDITOR", "VISUAL", "PAGER",
		"SSH_ASKPASS", "LESSOPEN", "LESSCLOSE",
		// Shell start-up files and variables that bash evaluates.
		"BASH_ENV", "ENV", "SHELLOPTS", "BASHOPTS", "PROMPT_COMMAND", "PS4",
		// Code or modules loaded by an interpreter or library at start.
		"NODE_OPTIONS", "NODE_PATH", "PERL5OPT", "PERL5LIB", "PERL5DB", "PERLLIB",
		"RUBYOPT", "RUBYLIB", "JAVA_TOOL_OPTIONS", "JDK_JAVA_OPTIONS", "_JAVA_OPTIONS",
		"GOFLAGS", "GOENV", "RUSTC_WRAPPER", "OPENSSL_CONF", "GCONV_PATH",
		// Its file can name a program for rg to run (--pre).
		"RIPGREP_CONFIG_PATH":
		return true
	}
	// git, the dynamic loaders, python, npm/npx and exported bash functions.
	for _, prefix := range []string{"GIT_", "LD_", "DYLD_", "PYTHON", "NPM_CONFIG_", "BASH_FUNC_"} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return strings.HasPrefix(name, "RUSH_") || strings.HasPrefix(name, "CRUSH_GLOBAL_") || strings.HasPrefix(name, "XDG_") ||
		strings.HasPrefix(name, "SSL_CERT_") || strings.HasSuffix(name, "_PROXY")
}
