package logic

import (
	"strconv"
	"strings"
	"unicode/utf8"
)

// Parser for the P1 predicate grammar: tokenizer, recursive-descent
// parser, and static type checks. See logic.go for the type and graph
// model. All failures are typed *Diagnostic values.

// tokKind is a predicate-grammar token kind.
type tokKind uint8

const (
	tEOF tokKind = iota
	tIdent
	tInt
	tString
	tTrue
	tFalse
	tNull
	tLParen
	tRParen
	tLBracket
	tRBracket
	tDot
	tComma
	tNot
	tEq
	tNe
	tAnd
	tOr
)

type token struct {
	kind tokKind
	text string
	off  int
}

type parser struct {
	src, path               string
	i, tokens, nodes, depth int
	fuel                    int
	tok                     token
	err                     error
	needSet                 map[string]bool
	hasStatus               bool
}

func isSpace(c byte) bool  { return c == ' ' || c == '\t' || c == '\r' || c == '\n' }
func isLetter(c byte) bool { return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c == '_' }
func isDigit(c byte) bool  { return c >= '0' && c <= '9' }

func (p *parser) take(c byte) bool {
	if p.i < len(p.src) && p.src[p.i] == c {
		p.i++
		return true
	}
	return false
}

func (p *parser) fail(off int, code string) {
	if p.err == nil {
		p.err = diag(code, p.path, "", off)
	}
}

func (p *parser) next() {
	if p.err != nil {
		return
	}
	for p.i < len(p.src) && isSpace(p.src[p.i]) {
		p.i++
	}
	start := p.i
	if start >= len(p.src) {
		p.tok = token{kind: tEOF, off: start}
		return
	}
	c := p.src[p.i]
	p.i++
	simple := map[byte]tokKind{'(': tLParen, ')': tRParen, '[': tLBracket, ']': tRBracket, '.': tDot, ',': tComma}
	if k, ok := simple[c]; ok {
		p.tok = token{k, string(c), start}
	} else {
		switch c {
		case '!':
			if p.take('=') {
				p.tok = token{tNe, "!=", start}
			} else {
				p.tok = token{tNot, "!", start}
			}
		case '=':
			if p.take('=') {
				p.tok = token{tEq, "==", start}
			} else {
				p.fail(start, "syntax_token")
			}
		case '&':
			if p.take('&') {
				p.tok = token{tAnd, "&&", start}
			} else {
				p.fail(start, "syntax_token")
			}
		case '|':
			if p.take('|') {
				p.tok = token{tOr, "||", start}
			} else {
				p.fail(start, "syntax_token")
			}
		case '\'':
			p.lexString(start)
		default:
			p.lexWord(start, c)
		}
	}
	p.tokens++
	if p.tokens > MaxTokens && p.err == nil {
		p.err = diag("limit_tokens", p.path, "", start)
	}
}

func (p *parser) lexString(start int) {
	var b strings.Builder
	closed := false
	for p.i < len(p.src) {
		x := p.src[p.i]
		p.i++
		if x == '\'' {
			closed = true
			break
		}
		if x == '\\' {
			if p.i >= len(p.src) {
				break
			}
			y := p.src[p.i]
			p.i++
			if y != '\\' && y != '\'' {
				p.fail(p.i-2, "syntax_escape")
				return
			}
			b.WriteByte(y)
			continue
		}
		if x < 0x20 {
			p.fail(p.i-1, "syntax_control")
			return
		}
		b.WriteByte(x)
	}
	if !closed {
		p.fail(start, "syntax_string")
		return
	}
	if !utf8.ValidString(b.String()) {
		p.fail(start, "invalid_utf8")
		return
	}
	p.tok = token{tString, b.String(), start}
}

func (p *parser) lexWord(start int, c byte) {
	if isLetter(c) {
		for p.i < len(p.src) && (isLetter(p.src[p.i]) || isDigit(p.src[p.i])) {
			p.i++
		}
		s := p.src[start:p.i]
		if len(s) > MaxIdentifierLength {
			p.fail(start, "name_length")
			return
		}
		k := tIdent
		switch s {
		case "true":
			k = tTrue
		case "false":
			k = tFalse
		case "null":
			k = tNull
		}
		p.tok = token{k, s, start}
		return
	}
	if isDigit(c) || c == '-' {
		for p.i < len(p.src) && isDigit(p.src[p.i]) {
			p.i++
		}
		s := p.src[start:p.i]
		body := strings.TrimPrefix(s, "-")
		if body == "" || (len(body) > 1 && body[0] == '0') {
			p.fail(start, "syntax_integer")
			return
		}
		if _, err := strconv.ParseInt(s, 10, 64); err != nil {
			p.fail(start, "integer_range")
			return
		}
		p.tok = token{tInt, s, start}
		return
	}
	p.fail(start, "syntax_token")
}

// spendFuel bounds every parser loop iteration by the design ceilings even
// if a future edit forgets an error check: no loop can iterate more than
// MaxTokens+MaxASTNodes+MaxDepth times, so termination is structural.
func (p *parser) spendFuel() bool {
	p.fuel++
	if p.fuel > MaxTokens+MaxASTNodes+MaxDepth {
		if p.err == nil {
			p.err = diag("limit_tokens", p.path, "", p.i)
		}
		return false
	}
	return true
}

func (p *parser) accept(k tokKind) bool {
	if p.err != nil || p.tok.kind != k {
		return false // an errored parser never claims token progress
	}
	p.next()
	return true
}

func (p *parser) expect(k tokKind, code string) bool {
	if p.accept(k) {
		return true
	}
	p.fail(p.tok.off, code)
	return false
}

func (p *parser) node(op string, off int, args ...*ast) *ast {
	p.nodes++
	if p.nodes > MaxASTNodes && p.err == nil {
		p.err = diag("limit_ast_nodes", p.path, "", off)
	}
	return &ast{op: op, offset: off, args: args}
}

func (p *parser) parseOr(d int) *ast {
	a := p.parseAnd(d)
	for p.err == nil && p.tok.kind == tOr && p.spendFuel() {
		off := p.tok.off
		p.next()
		left := a
		b := p.parseAnd(d)
		n := p.node("||", off, left, b)
		p.typeLogical(off, left, b)
		if p.err == nil {
			n.kind = Bool
		}
		a = n
	}
	return a
}

func (p *parser) parseAnd(d int) *ast {
	a := p.parseEq(d)
	for p.err == nil && p.tok.kind == tAnd && p.spendFuel() {
		off := p.tok.off
		p.next()
		left := a
		b := p.parseEq(d)
		n := p.node("&&", off, left, b)
		p.typeLogical(off, left, b)
		if p.err == nil {
			n.kind = Bool
		}
		a = n
	}
	return a
}

func (p *parser) typeLogical(off int, a, b *ast) {
	if a == nil || b == nil || p.err != nil {
		return
	}
	if a.kind != Bool || b.kind != Bool {
		p.fail(off, "type_boolean_required")
	}
}

func (p *parser) parseEq(d int) *ast {
	a := p.parseUnary(d)
	if p.tok.kind != tEq && p.tok.kind != tNe {
		return a
	}
	k := p.tok.kind
	off := p.tok.off
	p.next()
	left := a
	b := p.parseUnary(d)
	a = p.node("==", off, left, b)
	if k == tNe {
		a.op = "!="
	}
	if left != nil && b != nil && p.err == nil {
		p.typeEq(off, left, b)
	}
	if p.err == nil {
		a.kind = Bool
	}
	if p.tok.kind == tEq || p.tok.kind == tNe {
		p.fail(p.tok.off, "syntax_chained_equality")
	}
	return a
}

func (p *parser) typeEq(off int, a, b *ast) {
	x, y := a.kind, b.kind
	switch {
	case x == Null || y == Null:
		// Design: null equals null only; no cross-kind null comparisons.
		if x != y {
			p.fail(off, "type_equality")
		}
	case x == Status || y == Status:
		// Status compares only to a string literal naming a known status.
		var lit *ast
		if x == Status && b.op == "string" {
			lit = b
		} else if y == Status && a.op == "string" {
			lit = a
		}
		if lit == nil || !validStatus(lit.value.String) {
			p.fail(off, "type_status_literal")
		}
	case x != y:
		p.fail(off, "type_equality")
	}
}

func (p *parser) parseUnary(d int) *ast {
	if p.tok.kind != tNot {
		return p.primary(d)
	}
	off := p.tok.off
	p.next()
	depth := d + 1
	if depth > MaxDepth && p.err == nil {
		p.err = diag("limit_depth", p.path, "", off)
		return nil
	}
	a := p.parseUnary(depth)
	n := p.node("!", off, a)
	if a != nil {
		if a.kind != Bool {
			p.fail(off, "type_boolean_required")
		}
		n.kind = Bool
	}
	return n
}

func (p *parser) primary(d int) *ast {
	if d > MaxDepth && p.err == nil {
		p.err = diag("limit_depth", p.path, "", p.tok.off)
		return nil
	}
	t := p.tok
	switch t.kind {
	case tTrue, tFalse:
		p.next()
		n := p.node("bool", t.off)
		n.value = Value{Kind: Bool, Bool: t.kind == tTrue}
		n.kind = Bool
		return n
	case tNull:
		p.next()
		n := p.node("null", t.off)
		n.value = Value{Kind: Null}
		n.kind = Null
		return n
	case tInt:
		p.next()
		v, _ := strconv.ParseInt(t.text, 10, 64)
		n := p.node("int", t.off)
		n.value = Value{Kind: Int, Int: v}
		n.kind = Int
		return n
	case tString:
		p.next()
		n := p.node("string", t.off)
		n.value = Value{Kind: String, String: t.text}
		n.kind = String
		return n
	case tLParen:
		p.next()
		a := p.parseOr(d + 1)
		p.expect(tRParen, "syntax_paren")
		return a
	case tIdent:
		return p.identifier(d)
	default:
		p.fail(t.off, "syntax_expression")
		return nil
	}
}

// identifier handles calls and context paths. The P1 allowlist is the four
// status calls and needs.<direct>.result; everything else is a typed static
// failure with a distinct feature label.
func (p *parser) identifier(d int) *ast {
	t := p.tok
	p.next()
	name := t.text
	if p.accept(tLParen) {
		return p.call(t, name, d)
	}
	if !p.expect(tDot, "syntax_path") {
		return nil
	}
	if p.tok.kind != tIdent {
		p.fail(p.tok.off, "syntax_path")
		return nil
	}
	field := p.tok.text
	p.next()
	if name == "needs" {
		if !p.needSet[field] {
			if p.err == nil {
				p.err = diag("unknown_need", p.path, "needs."+field, t.off)
			}
			return nil
		}
		if !p.expect(tDot, "syntax_path") {
			return nil
		}
		if p.tok.kind != tIdent {
			p.fail(p.tok.off, "syntax_path")
			return nil
		}
		prop := p.tok.text
		p.next()
		if prop == "result" {
			n := p.node("need", t.off)
			n.name = field
			n.kind = Status
			return n
		}
		// needs.x.outputs.k / needs.x.exports.k address a later feature's
		// namespace, not a malformed needs property.
		if prop == "outputs" || prop == "exports" {
			if !p.expect(tDot, "syntax_path") {
				return nil
			}
			if p.tok.kind != tIdent {
				p.fail(p.tok.off, "syntax_path")
				return nil
			}
			p.next()
			if p.err == nil {
				p.err = diag("not_yet_available", p.path, "outputs", t.off)
			}
			return nil
		}
		p.fail(p.tok.off-len(prop)-1, "syntax_property")
		return nil
	}
	feat, known := contextFeature(name)
	if !known {
		if p.err == nil {
			p.err = diag("unknown_context", p.path, name, t.off)
		}
		return nil
	}
	if p.err == nil {
		p.err = diag("not_yet_available", p.path, feat, t.off)
	}
	return nil
}

func (p *parser) call(t token, name string, d int) *ast {
	var args []*ast
	if p.tok.kind != tRParen {
		for {
			if p.err != nil || !p.spendFuel() {
				break
			}
			args = append(args, p.parseOr(d+1))
			if p.err != nil || !p.accept(tComma) {
				break
			}
			if p.tok.kind == tRParen {
				p.fail(p.tok.off, "syntax_trailing_comma")
				return nil
			}
		}
	}
	p.expect(tRParen, "syntax_call")
	n := p.node("call", t.off, args...)
	n.name = name
	switch name {
	case "success", "failure", "cancelled", "always":
		if len(args) != 0 {
			p.fail(t.off, "type_arity")
			return n
		}
		p.hasStatus = true
		n.kind = Bool
	case "contains", "startsWith", "fromJSON":
		if p.err == nil {
			p.err = diag("not_yet_available", p.path, name, t.off)
		}
	default:
		if p.err == nil {
			p.err = diag("unknown_function", p.path, name, t.off)
		}
	}
	return n
}

// contextFeature reports whether name is a recognized (future) context
// namespace and its feature label; unknown namespaces are rejected with a
// distinct unknown_context diagnostic.
func contextFeature(name string) (string, bool) {
	switch name {
	case "answers":
		return "answers", true
	case "outputs", "exports":
		return "outputs", true
	case "env":
		return "env", true
	case "matrix", "matrix_bind":
		return name, true
	case "inputs":
		return "inputs", true
	default:
		return "", false
	}
}
