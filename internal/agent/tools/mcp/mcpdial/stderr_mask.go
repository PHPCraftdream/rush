package mcpdial

import (
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/PHPCraftdream/rush/internal/config"
	"github.com/PHPCraftdream/rush/internal/kit/text/secretmask"
)

// An unnamed literal ("1", "true", "debug") masked at any length would turn
// ordinary text into masks.
const minSecretLen = 6

var substitution = regexp.MustCompile(`\$\{[^}]*\}|\$\([^)]*\)|\$[A-Za-z_][A-Za-z0-9_]*` + "|`[^`]*`")

// A word like "production": masked only under a secret's name, or it would be
// cut out of the server's own messages.
var plainWord = regexp.MustCompile(`^[A-Za-z]+$`)

type secretSet []string

func (s *secretSet) addAtLeast(v string, floor int) {
	forms := append(strings.Split(v, "\n"), v)
	if decoded, err := url.PathUnescape(v); err == nil {
		forms = append(forms, decoded)
	}
	if scheme, token, ok := strings.Cut(v, " "); ok &&
		(strings.EqualFold(scheme, "bearer") || strings.EqualFold(scheme, "basic") || strings.EqualFold(scheme, "token")) {
		forms = append(forms, token)
	}
	for _, f := range forms {
		if f = strings.TrimSpace(f); len(f) >= floor && !slices.Contains(*s, f) {
			*s = append(*s, f)
		}
	}
}

func (s *secretSet) add(v string) {
	s.addAtLeast(v, minSecretLen)
}

// addNamed adds a value that sits under a secret's name or came from a
// substitution: a secret at any nonempty length.
func (s *secretSet) addNamed(v string) {
	s.addAtLeast(v, 1)
}

func (s *secretSet) collectNamed(v string) string {
	s.addNamed(v)
	return v
}

// addSubstituted adds what "$VAR" or "$(...)" put into a template.
func (s *secretSet) addSubstituted(template, resolved string) {
	found := substitution.FindAllStringIndex(template, -1)
	if template == resolved || len(found) == 0 {
		return
	}
	// Literal text around the substitutions is not secret.
	core := strings.TrimPrefix(resolved, template[:found[0][0]])
	core = strings.TrimSuffix(core, template[found[len(found)-1][1]:])
	s.addNamed(core)
	parts := []string{core}
	for i := 1; i < len(found); i++ {
		if gap := template[found[i-1][1]:found[i][0]]; gap != "" {
			var next []string
			for _, p := range parts {
				next = append(next, strings.Split(p, gap)...)
			}
			parts = next
		}
	}
	for _, p := range parts {
		s.addNamed(p)
	}
}

// stdioSecrets lists what a stdio server was given and must not echo: its env
// values (plain words excepted, see plainWord), the arguments named as secret,
// the resolved command and every substituted value.
func stdioSecrets(m config.MCPConfig, command string, args, envs []string) []string {
	var s secretSet
	for _, entry := range envs {
		name, value, _ := strings.Cut(entry, "=")
		if secretmask.SecretName(name) {
			s.addNamed(value)
		} else if !plainWord.MatchString(value) {
			s.add(value)
		}
		secretmask.URL(value, s.collectNamed)
		s.addSubstituted(m.Env[name], value)
	}
	secretmask.Args(args, s.collectNamed)
	for i, arg := range args {
		s.addSubstituted(m.Args[i], arg)
	}
	s.addSubstituted(m.Command, command)
	// Defense in depth: a template form the substitution regex does not know
	// still resolves to a different command, so mask the resolved command.
	if command != m.Command {
		s.addNamed(command)
	}
	return s
}

// maskSecrets replaces every occurrence of the secrets in text with "****":
// the text may reach a model, so not even a tail is shown. A truncated text may
// end in the head of a secret, which is masked too.
func maskSecrets(text string, secrets []string, truncated bool) string {
	covered := make([]bool, len(text))
	cover := func(from, n int) {
		for i := range n {
			covered[from+i] = true
		}
	}
	for _, secret := range secrets {
		for from := 0; ; {
			i := strings.Index(text[from:], secret)
			if i < 0 {
				break
			}
			cover(from+i, len(secret))
			from += i + 1
		}
		if !truncated {
			continue
		}
		for n := min(len(secret)-1, len(text)); n > 0; n-- {
			if strings.HasSuffix(text, secret[:n]) {
				cover(len(text)-n, n)
				break
			}
		}
	}
	var out strings.Builder
	for i := 0; i < len(text); {
		end := i + 1
		for end < len(text) && covered[end] == covered[i] {
			end++
		}
		switch run := text[i:end]; {
		case !covered[i]:
			out.WriteString(run)
		default:
			out.WriteString("****")
		}
		i = end
	}
	return out.String()
}
