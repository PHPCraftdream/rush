package env

import (
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/joho/godotenv"
)

// LoadDotenv records the variables of a .env file for rush's own lookups
// without modifying the process environment, so no child inherits them
// implicitly; a caller passes one to a child only by naming it. A variable
// of the real environment wins. Returns the refused names; a missing or
// malformed file loads nothing.
func LoadDotenv(path string) (refused []string) {
	// Values inherited from a parent rush, by its list.
	for _, name := range strings.Split(os.Getenv(dotenvNamesVar), ",") {
		if value, set := os.LookupEnv(name); set {
			dotenvSet.Store(name, value)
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
			continue
		}
		// The real environment wins over the file.
		if _, set := os.LookupEnv(name); set {
			continue
		}
		dotenvSet.Store(name, value)
	}
	slices.Sort(refused)
	return refused
}

// dotenvNamesVar lists, for a child rush, the .env variables of its parent.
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
	// Windows names are case-insensitive and Go reads the lower-case proxy
	// variables too: compare upper case, prefix and suffix included.
	upper := strings.ToUpper(name)
	switch upper {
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
		"RIPGREP_CONFIG_PATH",
		// Network paths and toolchains: CLI models, Go, C/C++.
		"ANTHROPIC_BASE_URL", "OPENAI_BASE_URL", "CLAUDE_CONFIG_DIR",
		"CODEX_HOME", "GOPATH", "GOROOT", "GOPROXY", "GOTOOLCHAIN",
		"CC", "CXX", "ZDOTDIR", "PSMODULEPATH", "DOTNET_STARTUP_HOOKS",
		"PHPRC", "LUA_INIT", "VIMINIT", "JAVA_HOME", "AWS_CONFIG_FILE",
		"DOCKER_HOST":
		return true
	}
	// git, the dynamic loaders, python, npm/npx and exported bash functions.
	for _, prefix := range []string{"GIT_", "LD_", "DYLD_", "PYTHON", "NPM_CONFIG_", "BASH_FUNC_", "RUSH_", "CRUSH_GLOBAL_", "XDG_", "SSL_CERT_"} {
		if strings.HasPrefix(upper, prefix) {
			return true
		}
	}
	return strings.HasSuffix(upper, "_PROXY")
}
