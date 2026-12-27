package shell

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	envkit "github.com/PHPCraftdream/rush/internal/kit/sys/env"
	"github.com/stretchr/testify/require"
)

func TestExpandValue_Success(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		value string
		env   []string
		want  string
	}{
		{
			name:  "plain string round trip",
			value: "hello world",
			want:  "hello world",
		},
		{
			name:  "plain var from env",
			value: "$FOO",
			env:   []string{"FOO=bar"},
			want:  "bar",
		},
		{
			name:  "braced var from env",
			value: "pre-${FOO}-post",
			env:   []string{"FOO=bar"},
			want:  "pre-bar-post",
		},
		{
			name:  "default syntax on unset",
			value: "${MISSING:-fallback}",
			want:  "fallback",
		},
		{
			name:  "default syntax on set preserves value",
			value: "${SET:-fallback}",
			env:   []string{"SET=used"},
			want:  "used",
		},
		{
			name:  "command substitution",
			value: "$(echo hi)",
			want:  "hi",
		},
		{
			name:  "command substitution preserves internal spaces",
			value: `$(echo "a b")`,
			want:  "a b",
		},
		{
			name:  "command substitution strips only trailing newline",
			value: "$(printf 'a\\nb\\n')",
			want:  "a\nb",
		},
		{
			name:  "literal spaces around cmdsubst are preserved",
			value: "  $(echo v)  ",
			want:  "  v  ",
		},
		{
			name:  "paren inside quoted arg to echo",
			value: `$(echo ")")`,
			want:  ")",
		},
		{
			name:  "nested command substitution",
			value: "$(echo $(echo hi))",
			want:  "hi",
		},
		{
			name:  "single quotes are literal document characters",
			value: `'$(printf host)'`,
			want:  "'host'",
		},
		{
			name:  "backquote command substitution",
			value: "`printf host`",
			want:  "host",
		},
		{
			name:  "escaped backquote is literal",
			value: "\\`printf host\\`",
			want:  "`printf host`",
		},
		{
			name:  "escaped command substitution is literal",
			value: `\$(printf host)`,
			want:  "$(printf host)",
		},
		{
			name:  "glob-like input round trips unchanged",
			value: "*.go",
			want:  "*.go",
		},
		{
			name:  "tilde round trips unchanged",
			value: "~",
			want:  "~",
		},
		{
			name:  "env var inside cmdsubst",
			value: `$(printf '%s' "$FOO")`,
			env:   []string{"FOO=bar"},
			want:  "bar",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := ExpandValue(t.Context(), tc.value, tc.env)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestExpandValue_Errors(t *testing.T) {
	t.Parallel()

	t.Run("unset var expands to empty under lenient default", func(t *testing.T) {
		t.Parallel()
		got, err := ExpandValue(t.Context(), "$MISSING", nil)
		require.NoError(t, err)
		require.Equal(t, "", got)
	})

	t.Run("unset var inside braces expands to empty", func(t *testing.T) {
		t.Parallel()
		got, err := ExpandValue(t.Context(), "${MISSING}", nil)
		require.NoError(t, err)
		require.Equal(t, "", got)
	})

	t.Run("unset var inside cmdsubst expands to empty", func(t *testing.T) {
		t.Parallel()
		got, err := ExpandValue(t.Context(), `$(printf '%s' "$MISSING")`, nil)
		require.NoError(t, err)
		require.Equal(t, "", got)
	})

	t.Run("bad syntax returns error", func(t *testing.T) {
		t.Parallel()
		_, err := ExpandValue(t.Context(), "$(", nil)
		require.Error(t, err)
	})

	t.Run("inner non-zero exit returns error with exit code", func(t *testing.T) {
		t.Parallel()
		_, err := ExpandValue(t.Context(), "$(false)", nil)
		require.Error(t, err)
		require.Contains(t, err.Error(), "exit status 1")
	})

	t.Run("inner explicit exit code is surfaced", func(t *testing.T) {
		t.Parallel()
		_, err := ExpandValue(t.Context(), "$(exit 7)", nil)
		require.Error(t, err)
		require.Contains(t, err.Error(), "exit status 7")
	})

	t.Run("inner stderr is surfaced", func(t *testing.T) {
		t.Parallel()
		_, err := ExpandValue(
			t.Context(),
			`$(printf 'boom\n' 1>&2; exit 1)`,
			nil,
		)
		require.Error(t, err)
		require.Contains(t, err.Error(), "boom")
	})

	t.Run("inner stderr is truncated to byte budget", func(t *testing.T) {
		t.Parallel()
		// Emit more than maxInnerStderrBytes bytes of 'X' on stderr.
		long := strings.Repeat("X", maxInnerStderrBytes*2)
		_, err := ExpandValue(
			t.Context(),
			`$(printf '`+long+`' 1>&2; exit 1)`,
			nil,
		)
		require.Error(t, err)
		require.NotContains(
			t,
			err.Error(),
			strings.Repeat("X", maxInnerStderrBytes+1),
			"stderr should be bounded",
		)
	})
}

func TestExpandValue_CommandSubstitutionOutputBounds(t *testing.T) {
	t.Parallel()

	stdout := strings.Repeat("o", maxInnerStdoutBytes)
	got, err := ExpandValue(
		t.Context(),
		"$(printf '%s' '"+stdout+"')",
		nil,
	)
	require.NoError(t, err)
	require.Equal(t, stdout, got)

	_, err = ExpandValue(
		t.Context(),
		"$(printf '%s' '"+stdout+"o')",
		nil,
	)
	var limitErr *CommandSubstitutionOutputLimitError
	require.ErrorAs(t, err, &limitErr)
	require.ErrorIs(t, err, ErrCommandSubstitutionOutputLimit)
	require.Equal(t, "stdout", limitErr.Stream)
	require.Equal(t, maxInnerStdoutBytes, limitErr.Limit)
}

func TestExpandValue_CommandSubstitutionStderrBound(t *testing.T) {
	t.Parallel()

	stderr := strings.Repeat("e", maxInnerStderrBytes)
	_, err := ExpandValue(
		t.Context(),
		"$(printf '%s' '"+stderr+"e' 1>&2; exit 7)",
		nil,
	)
	var limitErr *CommandSubstitutionOutputLimitError
	require.ErrorAs(t, err, &limitErr)
	require.ErrorIs(t, err, ErrCommandSubstitutionOutputLimit)
	require.Equal(t, "stderr", limitErr.Stream)
	require.Contains(t, err.Error(), stderr)
	require.NotContains(t, err.Error(), strings.Repeat("e", maxInnerStderrBytes+1))

	_, err = ExpandValue(
		t.Context(),
		"$(printf '%s' '"+stderr+"' 1>&2; exit 7)",
		nil,
	)
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrCommandSubstitutionOutputLimit)
	require.Contains(t, err.Error(), "exit status 7")
}

func TestExpandValue_CommandSubstitutionLimitIsolation(t *testing.T) {
	t.Parallel()

	stdout := strings.Repeat("x", maxInnerStdoutBytes)
	got, err := ExpandValue(
		t.Context(),
		"$(printf '%s' '"+stdout+"')$(printf ok)",
		nil,
	)
	require.NoError(t, err)
	require.Equal(t, stdout+"ok", got)

	got, err = ExpandValue(t.Context(), `$(printf first)$(printf second)`, nil)
	require.NoError(t, err)
	require.Equal(t, "firstsecond", got)
}

func TestExpandValue_CommandSubstitutionNestedAndParentCancellation(t *testing.T) {
	t.Parallel()

	got, err := ExpandValue(
		t.Context(),
		`$(printf '%s' "$(printf nested)")`,
		nil,
	)
	require.NoError(t, err)
	require.Equal(t, "nested", got)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	_, err = ExpandValue(
		ctx,
		"$(printf '%s' '"+strings.Repeat("x", maxInnerStdoutBytes+1)+"')",
		nil,
	)
	require.ErrorIs(t, err, ErrCommandSubstitutionOutputLimit)
	require.NoError(t, ctx.Err())

	got, err = ExpandValue(ctx, `$(printf after)`, nil)
	require.NoError(t, err)
	require.Equal(t, "after", got)
}

func TestCommandSubstitutionWriterStopsProducer(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	state := &commandSubstitutionLimitState{cancel: cancel}
	dst := new(strings.Builder)
	w := &commandSubstitutionWriter{
		dst:    dst,
		limit:  4,
		stream: "stdout",
		state:  state,
	}

	n, err := w.Write([]byte("12345"))
	require.Equal(t, 4, n)
	require.ErrorIs(t, err, ErrCommandSubstitutionOutputLimit)
	require.Equal(t, "1234", dst.String())
	require.ErrorIs(t, ctx.Err(), context.Canceled)

	n, err = w.Write([]byte("6"))
	require.Zero(t, n)
	require.ErrorIs(t, err, ErrCommandSubstitutionOutputLimit)

	state = &commandSubstitutionLimitState{cancel: func() {}}
	dst.Reset()
	w = &commandSubstitutionWriter{
		dst:    dst,
		limit:  4,
		stream: "stdout",
		state:  state,
	}
	n, err = w.Write([]byte("1234"))
	require.Equal(t, 4, n)
	require.NoError(t, err)
	n, err = w.Write(nil)
	require.Zero(t, n)
	require.NoError(t, err)
}

func TestExpandValue_CommandSubstitutionOutputLimitDoesNotCreateFiles(t *testing.T) {
	t.Parallel()

	marker := t.TempDir() + string(os.PathSeparator) + "marker"
	env := []string{"MARKER=" + marker}
	_, err := ExpandValue(
		t.Context(),
		"$(printf '%s' '"+strings.Repeat("x", maxInnerStdoutBytes+1)+"'; printf marker > \"$MARKER\")",
		env,
	)
	require.ErrorIs(t, err, ErrCommandSubstitutionOutputLimit)
	_, statErr := os.Stat(marker)
	require.ErrorIs(t, statErr, os.ErrNotExist)
}

func TestHasCommandSubstitutionMatchesExpandValueGrammar(t *testing.T) {
	t.Parallel()

	tests := map[string]bool{
		`'$(printf host)'`:  true,
		"`printf host`":     true,
		`\$(printf host)`:   false,
		"\\`printf host\\`": false,
		"$MCP_HOST":         false,
		"$((1 + 2))":        false,
		"$(":                true,
	}
	for value, want := range tests {
		require.Equal(t, want, HasCommandSubstitution(value), value)
	}
}

// TestExpandValue_StrictToggle pins the NoUnset escape hatch: when a
// caller flips strict mode on, bare $UNSET must error instead of
// expanding to the empty string. Must not run in parallel: it mutates
// the package-level NoUnset atomic, so a parallel peer observing the
// flipped value would break the lenient default other tests assume.
func TestExpandValue_StrictToggle(t *testing.T) {
	NoUnset.Store(true)
	t.Cleanup(func() { NoUnset.Store(false) })

	_, err := ExpandValue(t.Context(), "$UNSET", nil)
	require.Error(t, err)

	_, err = ExpandValue(t.Context(), "${UNSET}", nil)
	require.Error(t, err)

	_, err = ExpandValue(t.Context(), `$(printf '%s' "$UNSET")`, nil)
	require.Error(t, err)
}

// TestExpandValue_RequiredOptIn pins the per-reference opt-in strict
// idiom ${VAR:?msg}: it must error whether or not the global NoUnset
// toggle is on, so config authors can mark individual credentials as
// required without flipping the global default.
func TestExpandValue_RequiredOptIn(t *testing.T) {
	t.Parallel()

	_, err := ExpandValue(t.Context(), "${REQUIRED:?must be set}", nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "must be set")

	got, err := ExpandValue(
		t.Context(),
		"${REQUIRED:?must be set}",
		[]string{"REQUIRED=ok"},
	)
	require.NoError(t, err)
	require.Equal(t, "ok", got)
}

func TestSanitizeStderr(t *testing.T) {
	t.Parallel()

	t.Run("trims trailing newlines", func(t *testing.T) {
		t.Parallel()
		require.Equal(t, "hi", sanitizeStderr([]byte("hi\n\n")))
	})

	t.Run("preserves tabs and embedded newlines", func(t *testing.T) {
		t.Parallel()
		require.Equal(t, "a\tb\nc", sanitizeStderr([]byte("a\tb\nc")))
	})

	t.Run("replaces control characters", func(t *testing.T) {
		t.Parallel()
		require.Equal(t, "a?b", sanitizeStderr([]byte{'a', 0x01, 'b'}))
	})

	t.Run("bounds output", func(t *testing.T) {
		t.Parallel()
		got := sanitizeStderr([]byte(strings.Repeat("x", maxInnerStderrBytes*2)))
		require.Len(t, got, maxInnerStderrBytes)
	})
}

// A $(...) substitution runs programs: the resolver overlay carries repo
// .env values for $VAR expansion, but those values must not leak into the
// substitution's own children — only explicitly named variables do.
func TestExpandValueCmdSubstWithholdsDotenv(t *testing.T) {
	const adopted, mine = "DOTENV_SHELL_ADOPTED", "DOTENV_SHELL_MINE"
	t.Setenv(mine, "yes")
	path := filepath.Join(t.TempDir(), ".env")
	require.NoError(t, os.WriteFile(path, []byte(adopted+"=from-file\n"), 0o600))
	require.Empty(t, envkit.LoadDotenv(path))
	env := envkit.New().Env()
	require.Contains(t, env, adopted+"=from-file")

	ctx := context.Background()

	// $VAR expansion still sees the file: the lookup overlay works.
	got, err := ExpandValue(ctx, "${"+adopted+"}", env)
	require.NoError(t, err)
	require.Equal(t, "from-file", got)

	// ...but a child of $(...) inherits none of it.
	got, err = ExpandValue(ctx, "$(echo ${"+adopted+"})", env)
	require.NoError(t, err)
	require.Equal(t, "", got)

	// Variables of the real environment are not withheld.
	got, err = ExpandValue(ctx, "$(echo ${"+mine+"})", env)
	require.NoError(t, err)
	require.Equal(t, "yes", got)
}
