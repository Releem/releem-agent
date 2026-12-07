package digest

import "strings"

// Substitute replaces the ? placeholders of a prepared statement text with
// literals, in order, skipping ? inside strings, identifiers and comments.
// It reports false when the number of placeholders differs from len(values).
func Substitute(sql []byte, values []string) (string, bool) {
	l := lexer{src: sql}
	var sb strings.Builder
	sb.Grow(len(sql) + 16*len(values))
	last := 0
	i := 0
	for {
		t := l.next()
		if t.kind == tkEOF {
			break
		}
		if t.kind == tkLiteral && t.end-t.start == 1 && sql[t.start] == '?' {
			if i >= len(values) {
				return "", false
			}
			sb.Write(sql[last:t.start])
			sb.WriteString(values[i])
			last = t.end
			i++
		}
	}
	if i != len(values) {
		return "", false
	}
	sb.Write(sql[last:])
	return sb.String(), true
}

// CountPlaceholders returns the number of ? placeholders in sql.
func CountPlaceholders(sql []byte) int {
	l := lexer{src: sql}
	n := 0
	for {
		t := l.next()
		if t.kind == tkEOF {
			return n
		}
		if t.kind == tkLiteral && t.end-t.start == 1 && sql[t.start] == '?' {
			n++
		}
	}
}
