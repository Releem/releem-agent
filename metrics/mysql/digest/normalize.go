package digest

// MaxDigestLen caps the normalized text. Longer statements keep their first
// MaxDigestLen bytes of digest text; the hash still covers the whole text.
const MaxDigestLen = 16 * 1024

// Normalize appends the digest text of sql to dst and returns the extended
// slice. Literals and placeholders become ?, IN (...) lists and multi-row
// VALUES lists of literals are collapsed, keywords are upper-cased, plain
// identifiers are back-quoted, comments and redundant whitespace are dropped.
//
// Example: "select * from t where id in (1,2,3)" becomes
// "SELECT * FROM `t` WHERE `id` IN (...)".
func Normalize(dst, sql []byte) []byte {
	n := normalizer{l: lexer{src: sql}, out: dst, prev: tkEOF}
	n.run()
	return n.out
}

// NormalizeAndHash returns the digest text appended to dst and the hash of
// (schema, digest text).
func NormalizeAndHash(dst []byte, schema string, sql []byte) ([]byte, uint64) {
	start := len(dst)
	dst = Normalize(dst, sql)
	return dst, Hash(schema, dst[start:])
}

const (
	fnvOffset64 = 14695981039346656037
	fnvPrime64  = 1099511628211
)

// Hash is FNV-1a 64 over schema, a zero separator and the digest text.
func Hash(schema string, digestText []byte) uint64 {
	h := uint64(fnvOffset64)
	for i := 0; i < len(schema); i++ {
		h ^= uint64(schema[i])
		h *= fnvPrime64
	}
	h ^= 0
	h *= fnvPrime64
	for _, c := range digestText {
		h ^= uint64(c)
		h *= fnvPrime64
	}
	return h
}

type normalizer struct {
	l   lexer
	out []byte
	// prev is the kind of the last emitted token; prevKeyword tells whether
	// it was a keyword (unary signs after keywords belong to literals).
	prev        tokenKind
	prevKeyword bool
	// tableCtx is set right after keywords that are followed by a table
	// name, so "INTO t (a, b)" is not mistaken for a call of t().
	tableCtx bool
	full     bool
}

// room reports whether size more bytes (plus a separator) still fit, and
// writes the separator if so.
func (n *normalizer) room(size int) bool {
	if n.full {
		return false
	}
	sep := 0
	if n.prev != tkEOF {
		sep = 1
	}
	if len(n.out)+sep+size > MaxDigestLen {
		n.full = true
		return false
	}
	if sep == 1 {
		n.out = append(n.out, ' ')
	}
	return true
}

func (n *normalizer) emit(b []byte) {
	if n.room(len(b)) {
		n.out = append(n.out, b...)
	}
}

func (n *normalizer) emitString(s string) {
	if n.room(len(s)) {
		n.out = append(n.out, s...)
	}
}

func (n *normalizer) run() {
	src := n.l.src
	for !n.full {
		t := n.l.next()
		if t.kind != tkWord && t.kind != tkQuotedIdent && t.kind != tkDot {
			n.tableCtx = false
		}
		switch t.kind {
		case tkEOF:
			return
		case tkLiteral:
			n.emitString("?")
			n.prev, n.prevKeyword = tkLiteral, false
		case tkOp:
			if t.end-t.start == 1 && (src[t.start] == '-' || src[t.start] == '+') && n.unaryContext() {
				save := n.l
				nt := n.l.next()
				for nt.kind == tkOp && nt.end-nt.start == 1 && (src[nt.start] == '-' || src[nt.start] == '+') {
					nt = n.l.next()
				}
				if nt.kind == tkLiteral {
					n.emitString("?")
					n.prev, n.prevKeyword = tkLiteral, false
					continue
				}
				n.l = save
			}
			n.emit(src[t.start:t.end])
			n.prev, n.prevKeyword = tkOp, false
		case tkWord:
			n.word(t)
		case tkQuotedIdent:
			n.emit(src[t.start:t.end])
			n.prev, n.prevKeyword = tkQuotedIdent, false
		case tkLParen:
			n.emitString("(")
			n.prev, n.prevKeyword = tkLParen, false
		case tkRParen:
			n.emitString(")")
			n.prev, n.prevKeyword = tkRParen, false
		case tkComma:
			n.emitString(",")
			n.prev, n.prevKeyword = tkComma, false
		case tkDot:
			n.emitString(".")
			n.prev, n.prevKeyword = tkDot, false
		}
	}
}

func (n *normalizer) unaryContext() bool {
	switch n.prev {
	case tkEOF, tkOp, tkLParen, tkComma:
		return true
	}
	return n.prevKeyword
}

func (n *normalizer) word(t token) {
	src := n.l.src
	w := src[t.start:t.end]
	var upbuf [32]byte
	up, ok := upperInto(upbuf[:0], w)
	isKw := ok && isKeyword(up)

	if src[t.start] == '@' {
		n.emit(w)
		n.prev, n.prevKeyword = tkWord, false
		return
	}
	// After a dot the word is always an identifier part (db.t, t.col).
	if n.prev == tkDot {
		isKw = false
	}
	if isKw {
		n.emit(up)
		n.prev, n.prevKeyword = tkWord, true
		n.tableCtx = false
		switch string(up) {
		case "INTO", "TABLE", "JOIN", "FROM", "UPDATE", "REFERENCES", "ON", "REPLACE":
			n.tableCtx = true
			return
		case "IN":
			n.collapseList(false)
		case "VALUES", "VALUE":
			n.collapseList(true)
		}
		return
	}
	// Function call: upper-case the name, as MySQL digests do.
	save := n.l
	if nt := n.l.next(); nt.kind == tkLParen && ok && !n.tableCtx {
		n.l = save
		n.emit(up)
		n.prev, n.prevKeyword = tkWord, false
		return
	}
	n.l = save
	if !n.room(len(w) + 2) {
		return
	}
	n.out = append(n.out, '`')
	n.out = append(n.out, w...)
	n.out = append(n.out, '`')
	n.prev, n.prevKeyword = tkQuotedIdent, false
	n.tableCtx = false
}

// collapseList replaces "( lit , lit ... )" after IN, or one or more such
// groups separated by commas after VALUES, with "(...)". On anything else
// the lexer is rewound and normal processing continues.
func (n *normalizer) collapseList(multiGroup bool) {
	save := n.l
	groups := 0
	for {
		if !n.literalGroup() {
			break
		}
		groups++
		if !multiGroup {
			break
		}
		after := n.l
		if t := n.l.next(); t.kind != tkComma {
			n.l = after
			break
		}
		// A comma must be followed by another group.
		peek := n.l
		if t := n.l.next(); t.kind != tkLParen {
			n.l = after
			break
		}
		n.l = peek
	}
	if groups == 0 {
		n.l = save
		return
	}
	n.emitString("(...)")
	n.prev, n.prevKeyword = tkRParen, false
}

// literalGroup consumes "( item [, item]* )" where items are literals,
// signed literals or NULL/DEFAULT/TRUE/FALSE. It rewinds and returns false
// otherwise.
func (n *normalizer) literalGroup() bool {
	save := n.l
	src := n.l.src
	if t := n.l.next(); t.kind != tkLParen {
		n.l = save
		return false
	}
	items := 0
	for {
		t := n.l.next()
		for t.kind == tkOp && t.end-t.start == 1 && (src[t.start] == '-' || src[t.start] == '+') {
			t = n.l.next()
		}
		switch {
		case t.kind == tkLiteral:
		case t.kind == tkWord && isValueWord(src[t.start:t.end]):
		default:
			n.l = save
			return false
		}
		items++
		t = n.l.next()
		if t.kind == tkRParen {
			return items > 0
		}
		if t.kind != tkComma {
			n.l = save
			return false
		}
	}
}

func isValueWord(w []byte) bool {
	var buf [8]byte
	up, ok := upperInto(buf[:0], w)
	if !ok {
		return false
	}
	switch string(up) {
	case "NULL", "DEFAULT", "TRUE", "FALSE":
		return true
	}
	return false
}

// upperInto upper-cases ASCII w into dst if it fits in dst's capacity.
func upperInto(dst, w []byte) ([]byte, bool) {
	if len(w) > cap(dst) {
		return nil, false
	}
	for _, c := range w {
		if c >= 'a' && c <= 'z' {
			c -= 'a' - 'A'
		} else if c >= 0x80 {
			return nil, false
		}
		dst = append(dst, c)
	}
	return dst, true
}
