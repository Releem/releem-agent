package protocol

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"
)

// MySQL field types used in the binary protocol.
const (
	TypeDecimal    = 0x00
	TypeTiny       = 0x01
	TypeShort      = 0x02
	TypeLong       = 0x03
	TypeFloat      = 0x04
	TypeDouble     = 0x05
	TypeNull       = 0x06
	TypeTimestamp  = 0x07
	TypeLongLong   = 0x08
	TypeInt24      = 0x09
	TypeDate       = 0x0a
	TypeTime       = 0x0b
	TypeDateTime   = 0x0c
	TypeYear       = 0x0d
	TypeNewDate    = 0x0e
	TypeVarchar    = 0x0f
	TypeBit        = 0x10
	TypeTimestamp2 = 0x11
	TypeDateTime2  = 0x12
	TypeTime2      = 0x13
	TypeVector     = 0xf2
	TypeJSON       = 0xf5
	TypeNewDecimal = 0xf6
	TypeEnum       = 0xf7
	TypeSet        = 0xf8
	TypeTinyBlob   = 0xf9
	TypeMediumBlob = 0xfa
	TypeLongBlob   = 0xfb
	TypeBlob       = 0xfc
	TypeVarString  = 0xfd
	TypeString     = 0xfe
	TypeGeometry   = 0xff
)

// MaxLiteralLen caps a rendered string parameter; longer values are cut.
const MaxLiteralLen = 4096

// ParamType is the type of one bound parameter.
type ParamType struct {
	Type     byte
	Unsigned bool
}

// Execute is a parsed COM_STMT_EXECUTE.
type Execute struct {
	StmtID uint32
	Flags  byte
	// Types are the parameter types in effect: sent with this packet when
	// NewTypes is true, otherwise the cached ones passed in.
	Types    []ParamType
	NewTypes bool
	// Literals are the SQL literals of the first numParams parameters.
	Literals []string
	// QueryAttributes tells which layout matched.
	QueryAttributes bool
}

// ErrNoTypes means the packet relies on types from an earlier execution
// that the caller does not have.
var ErrNoTypes = errors.New("protocol: parameter types are unknown")

// ParseExecute parses a COM_STMT_EXECUTE payload (starting with the command
// byte). numParams comes from the PREPARE response. cached are the types from
// an earlier execution of the same statement (may be nil). When capsKnown is
// false both layouts (with and without query attributes) are tried and the
// one that consumes the packet exactly wins.
func ParseExecute(p []byte, numParams int, cached []ParamType, caps uint32, capsKnown bool) (Execute, error) {
	if !capsKnown {
		e, err := parseExecute(p, numParams, cached, false, true, false)
		if err == nil {
			return e, nil
		}
		e2, err2 := parseExecute(p, numParams, cached, true, true, false)
		if err2 == nil {
			return e2, nil
		}
		return e, err
	}
	return parseExecute(p, numParams, cached, caps&ClientQueryAttributes != 0, false, false)
}

// ExecuteTypes reads type changes without formatting values on the hot path.
func ExecuteTypes(p []byte, numParams int, cached []ParamType, caps uint32) ([]ParamType, error) {
	e, err := parseExecute(p, numParams, cached, caps&ClientQueryAttributes != 0, false, true)
	return e.Types, err
}

func parseExecute(p []byte, numParams int, cached []ParamType, qa, exact, typesOnly bool) (Execute, error) {
	var e Execute
	e.QueryAttributes = qa
	if len(p) < 10 || p[0] != ComStmtExecute {
		return e, errShort
	}
	e.StmtID = binary.LittleEndian.Uint32(p[1:])
	e.Flags = p[5]
	b := p[10:] // skip iteration_count
	count := numParams
	if numParams > 0 || (qa && e.Flags&ParameterCountAvailable != 0) {
		if qa {
			v, n, err := readLenEncInt(b)
			if err != nil {
				return e, err
			}
			if v > 1<<16 {
				return e, errors.New("protocol: too many parameters")
			}
			count = int(v)
			b = b[n:]
		}
	} else {
		count = 0
	}
	if count < numParams {
		return e, errors.New("protocol: fewer parameters than the statement has")
	}
	if count == 0 {
		if exact && len(b) != 0 {
			return e, errors.New("protocol: trailing bytes")
		}
		return e, nil
	}
	nulls := (count + 7) / 8
	if len(b) < nulls+1 {
		return e, errShort
	}
	bitmap := b[:nulls]
	b = b[nulls:]
	e.NewTypes = b[0] == 1
	b = b[1:]
	types := cached
	if e.NewTypes {
		types = make([]ParamType, count)
		for i := range types {
			if len(b) < 2 {
				return e, errShort
			}
			types[i] = ParamType{Type: b[0], Unsigned: b[1]&0x80 != 0}
			b = b[2:]
			if qa {
				_, n, err := readLenEncString(b)
				if err != nil {
					return e, err
				}
				b = b[n:]
			}
		}
	}
	if len(types) < count {
		return e, ErrNoTypes
	}
	e.Types = types[:count]
	if typesOnly {
		return e, nil
	}
	e.Literals = make([]string, numParams)
	for i := 0; i < count; i++ {
		if bitmap[i/8]&(1<<(uint(i)%8)) != 0 {
			if i < numParams {
				e.Literals[i] = "NULL"
			}
			continue
		}
		lit, n, err := decodeValue(b, types[i])
		if err != nil {
			return e, err
		}
		if i < numParams {
			e.Literals[i] = lit
		}
		b = b[n:]
	}
	if exact && len(b) != 0 {
		return e, errors.New("protocol: trailing bytes")
	}
	return e, nil
}

// decodeValue decodes one binary-protocol value and renders it as a SQL
// literal. It returns the number of bytes consumed.
func decodeValue(b []byte, t ParamType) (string, int, error) {
	switch t.Type {
	case TypeNull:
		return "NULL", 0, nil
	case TypeTiny:
		if len(b) < 1 {
			return "", 0, errShort
		}
		if t.Unsigned {
			return strconv.FormatUint(uint64(b[0]), 10), 1, nil
		}
		return strconv.FormatInt(int64(int8(b[0])), 10), 1, nil
	case TypeShort, TypeYear:
		if len(b) < 2 {
			return "", 0, errShort
		}
		v := binary.LittleEndian.Uint16(b)
		if t.Unsigned || t.Type == TypeYear {
			return strconv.FormatUint(uint64(v), 10), 2, nil
		}
		return strconv.FormatInt(int64(int16(v)), 10), 2, nil
	case TypeLong, TypeInt24:
		if len(b) < 4 {
			return "", 0, errShort
		}
		v := binary.LittleEndian.Uint32(b)
		if t.Unsigned {
			return strconv.FormatUint(uint64(v), 10), 4, nil
		}
		return strconv.FormatInt(int64(int32(v)), 10), 4, nil
	case TypeLongLong:
		if len(b) < 8 {
			return "", 0, errShort
		}
		v := binary.LittleEndian.Uint64(b)
		if t.Unsigned {
			return strconv.FormatUint(v, 10), 8, nil
		}
		return strconv.FormatInt(int64(v), 10), 8, nil
	case TypeFloat:
		if len(b) < 4 {
			return "", 0, errShort
		}
		f := math.Float32frombits(binary.LittleEndian.Uint32(b))
		return formatFloat(float64(f), 32), 4, nil
	case TypeDouble:
		if len(b) < 8 {
			return "", 0, errShort
		}
		f := math.Float64frombits(binary.LittleEndian.Uint64(b))
		return formatFloat(f, 64), 8, nil
	case TypeDate, TypeDateTime, TypeTimestamp, TypeNewDate, TypeDateTime2, TypeTimestamp2:
		return decodeDateTime(b, t.Type == TypeDate || t.Type == TypeNewDate)
	case TypeTime, TypeTime2:
		return decodeTime(b)
	case TypeDecimal, TypeNewDecimal:
		s, n, err := readLenEncString(b)
		if err != nil {
			return "", 0, err
		}
		if !isNumeric(s) {
			return quoteString(s), n, nil
		}
		return string(s), n, nil
	case TypeVarchar, TypeBit, TypeJSON, TypeEnum, TypeSet, TypeTinyBlob, TypeMediumBlob,
		TypeLongBlob, TypeBlob, TypeVarString, TypeString, TypeGeometry, TypeVector:
		s, n, err := readLenEncString(b)
		if err != nil {
			return "", 0, err
		}
		return quoteString(s), n, nil
	default:
		return "", 0, fmt.Errorf("protocol: unsupported parameter type 0x%02x", t.Type)
	}
}

func formatFloat(f float64, bits int) string {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return "NULL"
	}
	return strconv.FormatFloat(f, 'g', -1, bits)
}

func isNumeric(s []byte) bool {
	if len(s) == 0 {
		return false
	}
	for i, c := range s {
		if (c >= '0' && c <= '9') || c == '.' || c == 'e' || c == 'E' || ((c == '-' || c == '+') && (i == 0 || s[i-1] == 'e' || s[i-1] == 'E')) {
			continue
		}
		return false
	}
	return true
}

func decodeDateTime(b []byte, dateOnly bool) (string, int, error) {
	if len(b) < 1 {
		return "", 0, errShort
	}
	l := int(b[0])
	if len(b) < 1+l {
		return "", 0, errShort
	}
	d := b[1 : 1+l]
	var year, month, day, hour, minute, second int
	var micro uint32
	switch l {
	case 0:
	case 4, 7, 11:
		year = int(binary.LittleEndian.Uint16(d))
		month, day = int(d[2]), int(d[3])
		if l >= 7 {
			hour, minute, second = int(d[4]), int(d[5]), int(d[6])
		}
		if l == 11 {
			micro = binary.LittleEndian.Uint32(d[7:])
		}
	default:
		return "", 0, fmt.Errorf("protocol: invalid datetime length %d", l)
	}
	var s string
	if dateOnly {
		s = fmt.Sprintf("'%04d-%02d-%02d'", year, month, day)
	} else if micro != 0 {
		s = fmt.Sprintf("'%04d-%02d-%02d %02d:%02d:%02d.%06d'", year, month, day, hour, minute, second, micro)
	} else {
		s = fmt.Sprintf("'%04d-%02d-%02d %02d:%02d:%02d'", year, month, day, hour, minute, second)
	}
	return s, 1 + l, nil
}

func decodeTime(b []byte) (string, int, error) {
	if len(b) < 1 {
		return "", 0, errShort
	}
	l := int(b[0])
	if len(b) < 1+l {
		return "", 0, errShort
	}
	d := b[1 : 1+l]
	switch l {
	case 0:
		return "'00:00:00'", 1, nil
	case 8, 12:
		neg := d[0] == 1
		days := binary.LittleEndian.Uint32(d[1:])
		hours := uint64(days)*24 + uint64(d[5])
		sign := ""
		if neg {
			sign = "-"
		}
		if l == 12 {
			micro := binary.LittleEndian.Uint32(d[8:])
			return fmt.Sprintf("'%s%02d:%02d:%02d.%06d'", sign, hours, d[6], d[7], micro), 1 + l, nil
		}
		return fmt.Sprintf("'%s%02d:%02d:%02d'", sign, hours, d[6], d[7]), 1 + l, nil
	default:
		return "", 0, fmt.Errorf("protocol: invalid time length %d", l)
	}
}

// quoteString renders a string literal; non-UTF-8 data becomes X'..'.
func quoteString(s []byte) string {
	if len(s) > MaxLiteralLen {
		s = s[:MaxLiteralLen]
	}
	if !utf8.Valid(s) {
		return "X'" + hex.EncodeToString(s) + "'"
	}
	var sb strings.Builder
	sb.Grow(len(s) + 2)
	sb.WriteByte('\'')
	for _, c := range s {
		switch c {
		case '\'':
			sb.WriteString("''")
		case '\\':
			sb.WriteString("\\\\")
		case 0:
			sb.WriteString("\\0")
		case '\n':
			sb.WriteString("\\n")
		case '\r':
			sb.WriteString("\\r")
		case 0x1a:
			sb.WriteString("\\Z")
		default:
			sb.WriteByte(c)
		}
	}
	sb.WriteByte('\'')
	return sb.String()
}
