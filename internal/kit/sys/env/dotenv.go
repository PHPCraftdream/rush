package env

import (
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/joho/godotenv"
)

// LoadDotenv sets the variables of a .env file that the environment does not
// already have. A file in the current directory belongs to whoever wrote the
// repository, so it never chooses configuration locations or the network path,
// nor makes a program that Rush or its agent starts run code.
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
			_ = os.Setenv(name, value)
		}
	}
	slices.Sort(refused)
	return refused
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
		"GOFLAGS", "GOENV", "RUSTC_WRAPPER", "OPENSSL_CONF", "GCONV_PATH":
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
