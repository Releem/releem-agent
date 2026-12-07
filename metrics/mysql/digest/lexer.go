// Package digest normalizes MySQL statements into a performance_schema-like
// digest text and hashes it. The lexer works on bytes in one pass and does not
// allocate on the hot path: callers pass a reusable destination buffer.
//
// It is used for prepared statements in the eBPF collector and is designed to
// be reused for regular COM_QUERY statements later.
package digest

type tokenKind uint8

const (
	tkEOF tokenKind = iota
	tkWord
	tkQuotedIdent
	tkLiteral
	tkOp
	tkLParen
	tkRParen
	tkComma
	tkDot
)

type token struct {
	kind  tokenKind
	start int
	end   int
}

// lexer is a cursor over a statement. Executable comments (/*! ... */) are
// lexed as SQL; other comments and optimizer hints are skipped.
type lexer struct {
	src []byte
	pos int
	// inExec is true while inside /*! ... */; the closing */ is skipped.
	inExec bool
}

func isSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v'
}

func isWordByte(c byte) bool {
	return c == '_' || c == '$' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c >= 0x80
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func isHex(c byte) bool {
	return isDigit(c) || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

// skipSpaceAndComments advances past whitespace and comments.
func (l *lexer) skipSpaceAndComments() {
	for l.pos < len(l.src) {
		c := l.src[l.pos]
		switch {
		case isSpace(c):
			l.pos++
		case c == '#':
			l.skipLine()
		case c == '-' && l.pos+1 < len(l.src) && l.src[l.pos+1] == '-' &&
			(l.pos+2 == len(l.src) || isSpace(l.src[l.pos+2]) || l.src[l.pos+2] < 0x20):
			l.skipLine()
		case c == '/' && l.pos+1 < len(l.src) && l.src[l.pos+1] == '*':
			if l.pos+2 < len(l.src) && l.src[l.pos+2] == '!' {
				// Executable comment: skip the marker and an optional version.
				l.pos += 3
				for l.pos < len(l.src) && isDigit(l.src[l.pos]) {
					l.pos++
				}
				l.inExec = true
				continue
			}
			l.skipBlockComment()
		case c == '*' && l.inExec && l.pos+1 < len(l.src) && l.src[l.pos+1] == '/':
			l.pos += 2
			l.inExec = false
		default:
			return
		}
	}
}

func (l *lexer) skipLine() {
	for l.pos < len(l.src) && l.src[l.pos] != '\n' {
		l.pos++
	}
}

func (l *lexer) skipBlockComment() {
	l.pos += 2
	for l.pos+1 < len(l.src) {
		if l.src[l.pos] == '*' && l.src[l.pos+1] == '/' {
			l.pos += 2
			return
		}
		l.pos++
	}
	l.pos = len(l.src)
}

// skipQuoted advances past a quoted run that starts at l.pos with quote q.
// Backslash escapes apply to string quotes, doubled quotes to all.
func (l *lexer) skipQuoted(q byte) {
	l.pos++
	for l.pos < len(l.src) {
		c := l.src[l.pos]
		if c == '\\' && q != '`' {
			l.pos += 2
			continue
		}
		if c == q {
			if l.pos+1 < len(l.src) && l.src[l.pos+1] == q {
				l.pos += 2
				continue
			}
			l.pos++
			return
		}
		l.pos++
	}
	l.pos = len(l.src)
}

func (l *lexer) skipNumber() {
	src := l.src
	p := l.pos
	if p+1 < len(src) && src[p] == '0' && (src[p+1] == 'x' || src[p+1] == 'X') && p+2 < len(src) && isHex(src[p+2]) {
		p += 2
		for p < len(src) && isHex(src[p]) {
			p++
		}
		l.pos = p
		return
	}
	if p+1 < len(src) && src[p] == '0' && (src[p+1] == 'b' || src[p+1] == 'B') && p+2 < len(src) && (src[p+2] == '0' || src[p+2] == '1') {
		p += 2
		for p < len(src) && (src[p] == '0' || src[p] == '1') {
			p++
		}
		l.pos = p
		return
	}
	for p < len(src) && isDigit(src[p]) {
		p++
	}
	if p < len(src) && src[p] == '.' {
		p++
		for p < len(src) && isDigit(src[p]) {
			p++
		}
	}
	if p < len(src) && (src[p] == 'e' || src[p] == 'E') {
		q := p + 1
		if q < len(src) && (src[q] == '+' || src[q] == '-') {
			q++
		}
		if q < len(src) && isDigit(src[q]) {
			p = q
			for p < len(src) && isDigit(src[p]) {
				p++
			}
		}
	}
	l.pos = p
}

// next returns the next token.
func (l *lexer) next() token {
	l.skipSpaceAndComments()
	if l.pos >= len(l.src) {
		return token{kind: tkEOF, start: l.pos, end: l.pos}
	}
	start := l.pos
	c := l.src[l.pos]
	switch {
	case c == '\'' || c == '"':
		l.skipQuoted(c)
		return token{kind: tkLiteral, start: start, end: l.pos}
	case c == '`':
		l.skipQuoted('`')
		return token{kind: tkQuotedIdent, start: start, end: l.pos}
	case c == '?':
		l.pos++
		return token{kind: tkLiteral, start: start, end: l.pos}
	case isDigit(c) || (c == '.' && l.pos+1 < len(l.src) && isDigit(l.src[l.pos+1])):
		l.skipNumber()
		// A word glued to digits (e.g. 1abc) is an identifier in MySQL.
		if l.pos < len(l.src) && isWordByte(l.src[l.pos]) && l.src[l.pos] != '.' {
			for l.pos < len(l.src) && isWordByte(l.src[l.pos]) {
				l.pos++
			}
			return token{kind: tkWord, start: start, end: l.pos}
		}
		return token{kind: tkLiteral, start: start, end: l.pos}
	case (c == 'x' || c == 'X' || c == 'b' || c == 'B' || c == 'n' || c == 'N') && l.pos+1 < len(l.src) && l.src[l.pos+1] == '\'':
		l.pos++
		l.skipQuoted('\'')
		return token{kind: tkLiteral, start: start, end: l.pos}
	case c == '_' && l.introducerString():
		return token{kind: tkLiteral, start: start, end: l.pos}
	case c == '@':
		// User (@x) and system (@@x) variables are kept verbatim.
		l.pos++
		if l.pos < len(l.src) && l.src[l.pos] == '@' {
			l.pos++
		}
		for l.pos < len(l.src) && (isWordByte(l.src[l.pos]) || l.src[l.pos] == '.') {
			l.pos++
		}
		return token{kind: tkWord, start: start, end: l.pos}
	case isWordByte(c):
		for l.pos < len(l.src) && isWordByte(l.src[l.pos]) {
			l.pos++
		}
		return token{kind: tkWord, start: start, end: l.pos}
	case c == '(':
		l.pos++
		return token{kind: tkLParen, start: start, end: l.pos}
	case c == ')':
		l.pos++
		return token{kind: tkRParen, start: start, end: l.pos}
	case c == ',':
		l.pos++
		return token{kind: tkComma, start: start, end: l.pos}
	case c == '.':
		l.pos++
		return token{kind: tkDot, start: start, end: l.pos}
	default:
		l.pos += opLen(l.src[l.pos:])
		return token{kind: tkOp, start: start, end: l.pos}
	}
}

// opLen returns the length of the operator at the start of b.
func opLen(b []byte) int {
	if len(b) >= 3 {
		s := string(b[:3])
		if s == "<=>" || s == "->>" {
			return 3
		}
	}
	if len(b) >= 2 {
		switch string(b[:2]) {
		case "<=", ">=", "<>", "!=", ":=", "||", "&&", "<<", ">>", "->":
			return 2
		}
	}
	return 1
}

// introducerString handles _charset'...' at l.pos. It advances and reports
// true only if a string literal follows the introducer.
func (l *lexer) introducerString() bool {
	p := l.pos + 1
	for p < len(l.src) && isWordByte(l.src[p]) {
		p++
	}
	q := p
	for q < len(l.src) && isSpace(l.src[q]) {
		q++
	}
	if q < len(l.src) && (l.src[q] == '\'' || l.src[q] == '"') {
		l.pos = q
		l.skipQuoted(l.src[q])
		return true
	}
	return false
}
