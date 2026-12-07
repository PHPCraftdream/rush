package logic

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// TestFuzzMalformedCorpusTerminatesTyped feeds hostile malformed inputs from
// the round-1 parser OOM review (`always(,)`, `true && @` looped forever,
// appending nodes) to the parser. Every input runs isolated in its own
// goroutine with a 2-second timer timeout, must terminate, must not panic,
// and must return a typed *Diagnostic. There is no known oracle for the
// exact diagnostic of each hostile input, so code values are not asserted
// (UNVERIFIED beyond termination, typedness and no-panic). Per-case
// allocation is bounded by the Compile-time ceilings (2 KiB source, 256
// tokens, 128 AST nodes), plus the structural loop fuel in the parser.
func TestFuzzMalformedCorpusTerminatesTyped(t *testing.T) {
	cases := []struct {
		name, src string
	}{
		{"always-trailing-comma", "always(,)"}, // round-1 OOM seed
		{"and-missing-operand", "true && @"},   // round-1 OOM seed
		{"bang-at", "!@"},                      // lexer fails inside a unary not
		{"unterminated-string", "'abc"},
		{"nesting-over-limit", strings.Repeat("(", MaxDepth+1) + "true" + strings.Repeat(")", MaxDepth+1)},
		{"long-ampersands", strings.Repeat("&", 120)},
		{"long-pipes", strings.Repeat("|", 120)},
		{"operators-without-operands", strings.Repeat("true&&", 100) + "@"},
		{"comma-call-chain", strings.Repeat("always(,", 50)},
		{"bang-chain", strings.Repeat("!", MaxDepth*2)},
		{"truncated-status-path", "needs.a.res"},
		{"unclosed-call", "always("},
		{"rparen-in-call", "always())"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			done := make(chan error, 1)
			go func() {
				defer func() {
					if r := recover(); r != nil {
						done <- fmt.Errorf("panic: %v", r)
					}
				}()
				_, err := Compile(tc.src, "items[0].if", []string{"a"})
				done <- err
			}()
			select {
			case err := <-done:
				var d *Diagnostic
				if !errors.As(err, &d) {
					t.Fatalf("first assertion: no typed Diagnostic for %q: %v", tc.src, err)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("first assertion: %q did not terminate within 2s", tc.src)
			}
		})
	}
}
