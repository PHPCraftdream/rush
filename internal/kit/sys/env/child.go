package env

// Child returns environ minus every variable loaded from a repository
// .env file here or in a parent rush. LoadDotenv never modifies the
// process environment, so this filters the env lists callers build from
// Env()/an overlay (shell command substitution); a caller that names a
// variable explicitly (an MCP server's "env") appends it after Child.
func Child(environ []string) []string {
	kept, _ := WithoutDotenv(environ)
	return kept
}
