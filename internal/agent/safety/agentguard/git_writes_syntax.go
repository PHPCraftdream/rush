package agentguard

import (
	"regexp"
	"strings"

	"github.com/PHPCraftdream/rush/internal/kit/sys/shell"
	"mvdan.cc/sh/v3/syntax"
)

// gitDynamic stands for the part of a word known only at run time.
const gitDynamic = "\x01"

var mentionsGit = regexp.MustCompile(`(?i)(^|[^\w.-])git(\.exe)?($|[^\w.-])`)

// checkGitWritesSyntax inspects every command of the parsed tree, so loops,
// conditions, groups, "!", "&" and substitutions hide nothing. What cannot be
// resolved is refused when git may be behind it.
func checkGitWritesSyntax(command string) error {
	file, err := syntax.NewParser().Parse(strings.NewReader(command), "")
	if err != nil {
		if mentionsGit.MatchString(command) {
			return &GitWriteError{Subcommand: "opaque", Snippet: command}
		}
		return nil
	}
	var refusal error
	syntax.Walk(file, func(node syntax.Node) bool {
		call, ok := node.(*syntax.CallExpr)
		if refusal == nil && ok && len(call.Args) > 0 {
			args := make([]string, len(call.Args))
			for i, word := range call.Args {
				args[i] = gitWordValue(word.Parts, false)
			}
			refusal = checkGitWritesCall(args, command)
		}
		return refusal == nil
	})
	return refusal
}

func checkGitWritesCall(args []string, command string) error {
	opaque := &GitWriteError{Subcommand: "opaque", Snippet: command}
	for _, candidate := range shell.CommandCandidatesForPlatform(args, true) {
		if len(candidate) == 0 {
			continue
		}
		head := candidate[0]
		if strings.HasPrefix(head, "\x00") {
			return opaque
		}
		// "$dir/tool" still names its program; "$tool" does not.
		if strings.Contains(head[strings.LastIndexAny(head, `/\`)+1:], gitDynamic) {
			if mentionsGit.MatchString(command) || gitWriteSubcommands[gitSubcommand(candidate[1:])] {
				return opaque
			}
			continue
		}
		if head == "eval" {
			inner := strings.Join(candidate[1:], " ")
			if strings.Contains(inner, gitDynamic) && mentionsGit.MatchString(command) {
				return opaque
			}
			if err := CheckGitWrites(inner); err != nil {
				return err
			}
			continue
		}
		if err := checkGitWritesTokens(candidate, command); err != nil {
			return err
		}
	}
	return nil
}

// gitWordValue returns what the interpreter will pass for a word.
func gitWordValue(parts []syntax.WordPart, quoted bool) string {
	var b strings.Builder
	for _, part := range parts {
		switch p := part.(type) {
		case *syntax.Lit:
			b.WriteString(gitLitValue(p.Value, quoted))
		case *syntax.SglQuoted:
			if p.Dollar && strings.Contains(p.Value, `\`) {
				b.WriteString(gitDynamic)
			} else {
				b.WriteString(p.Value)
			}
		case *syntax.DblQuoted:
			b.WriteString(gitWordValue(p.Parts, true))
		default:
			b.WriteString(gitDynamic)
		}
	}
	return b.String()
}

// gitLitValue removes escapes and marks an unquoted glob or brace expansion.
func gitLitValue(lit string, quoted bool) string {
	var b strings.Builder
	for i := 0; i < len(lit); i++ {
		c := lit[i]
		if c == '\\' && i+1 < len(lit) && (!quoted || strings.IndexByte("$`\"\\\n", lit[i+1]) >= 0) {
			i++
			if lit[i] != '\n' {
				b.WriteByte(lit[i])
			}
			continue
		}
		if !quoted && (c == '*' || c == '?' ||
			(c == '[' && strings.Contains(lit[i:], "]")) ||
			(c == '{' && strings.Contains(lit[i:], "}") && (strings.Contains(lit[i:], ",") || strings.Contains(lit[i:], "..")))) {
			b.WriteString(gitDynamic)
			return b.String()
		}
		b.WriteByte(c)
	}
	return b.String()
}

var gitListValueFlags = map[string]bool{
	"--contains": true, "--no-contains": true, "--merged": true,
	"--no-merged": true, "--points-at": true, "--sort": true, "--format": true,
}

// hasDynamicFlag reports a branch/tag argument that could turn into a write
// flag at run time.
func hasDynamicFlag(rest []string) bool {
	for i, tok := range rest {
		prefix, _, dynamic := strings.Cut(tok, gitDynamic)
		if !dynamic || (i > 0 && gitListValueFlags[rest[i-1]]) {
			continue
		}
		if prefix == "" || (strings.HasPrefix(prefix, "-") && !strings.Contains(prefix, "=")) {
			return true
		}
	}
	return false
}
