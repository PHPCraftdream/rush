// Package secretmask masks the secrets of an MCP server's configuration.
package secretmask

import "strings"

// Value masks a secret, keeping the last four bytes of a longer one.
func Value(v string) string {
	if len(v) <= 4 {
		return "****"
	}
	return "****" + v[len(v)-4:]
}

// URL replaces userinfo and query values with mask's result. It works on the
// text, so a URL with unresolved "$VAR" parts is handled too.
func URL(raw string, mask func(string) string) string {
	scheme, rest, ok := strings.Cut(raw, "://")
	if !ok {
		return raw
	}
	rest, fragment, hasFragment := strings.Cut(rest, "#")
	rest, query, hasQuery := strings.Cut(rest, "?")
	end := strings.IndexByte(rest, '/')
	if end < 0 {
		end = len(rest)
	}
	host, path := rest[:end], rest[end:]
	if at := strings.LastIndexByte(host, '@'); at >= 0 {
		user, password, hasPassword := strings.Cut(host[:at], ":")
		if user != "" {
			user = mask(user)
		}
		if hasPassword {
			user += ":" + mask(password)
		}
		host = user + host[at:]
	}
	masked := scheme + "://" + host + path
	if hasQuery {
		pairs := strings.Split(query, "&")
		for i, pair := range pairs {
			if key, value, ok := strings.Cut(pair, "="); ok && value != "" {
				pairs[i] = key + "=" + mask(value)
			}
		}
		masked += "?" + strings.Join(pairs, "&")
	}
	if hasFragment {
		masked += "#" + fragment
	}
	return masked
}

// Args replaces what an argument list names as secret: the value of
// "--token x", "API_KEY=x" or "Authorization: x", and URL credentials.
func Args(args []string, mask func(string) string) []string {
	if args == nil {
		return nil
	}
	masked := make([]string, len(args))
	secretNext := false
	for i, arg := range args {
		name, value, hasValue := strings.Cut(arg, "=")
		header, headerValue, isHeader := strings.Cut(arg, ":")
		switch {
		case secretNext && !strings.HasPrefix(arg, "-"):
			arg = mask(arg)
		case hasValue && value != "" && secretName(name):
			arg = name + "=" + mask(value)
		case isHeader && secretName(header) && !strings.HasPrefix(headerValue, "//"):
			arg = header + ": " + mask(strings.TrimSpace(headerValue))
		default:
			arg = URL(arg, mask)
		}
		secretNext = strings.HasPrefix(args[i], "-") && !hasValue && secretName(args[i])
		masked[i] = arg
	}
	return masked
}

// secretName reports whether a flag, variable or header name is a secret's.
func secretName(name string) bool {
	// A space, slash or query is a value or a URL, not a name.
	if strings.ContainsAny(name, " /?") {
		return false
	}
	name = strings.ToLower(name)
	for _, part := range []string{"token", "key", "secret", "password", "passwd", "auth", "cookie", "credential"} {
		if strings.Contains(name, part) {
			return true
		}
	}
	return false
}
