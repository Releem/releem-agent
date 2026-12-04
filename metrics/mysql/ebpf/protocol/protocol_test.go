package protocol

import (
	"encoding/binary"
	"math"
	"testing"
)

func le16(v uint16) []byte   { b := make([]byte, 2); binary.LittleEndian.PutUint16(b, v); return b }
func le32(v uint32) []byte   { b := make([]byte, 4); binary.LittleEndian.PutUint32(b, v); return b }
func le64(v uint64) []byte   { b := make([]byte, 8); binary.LittleEndian.PutUint64(b, v); return b }
func lenenc(s string) []byte { return append([]byte{byte(len(s))}, s...) }

func cat(parts ...[]byte) []byte {
	var out []byte
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

func TestParseHandshakeResponse(t *testing.T) {
	caps := uint32(ClientProtocol41 | ClientSecureConnection | ClientConnectWithDB | ClientPluginAuth)
	p := cat(le32(caps), le32(1<<24), []byte{33}, make([]byte, 23),
		[]byte("app\x00"), []byte{3, 'x', 'y', 'z'}, []byte("shop\x00"), []byte("caching_sha2_password\x00"))
	r, err := ParseHandshakeResponse(p)
	if err != nil {
		t.Fatal(err)
	}
	if r.User != "app" || r.DB != "shop" || r.SSLRequest || r.Capabilities != caps {
		t.Fatalf("unexpected %+v", r)
	}

	ssl := cat(le32(ClientProtocol41|ClientSSL), le32(1<<24), []byte{33}, make([]byte, 23))
	r, err = ParseHandshakeResponse(ssl)
	if err != nil || !r.SSLRequest {
		t.Fatalf("ssl request not detected: %+v %v", r, err)
	}

	lenencAuth := cat(le32(ClientProtocol41|ClientPluginAuthLenenc|ClientConnectWithDB), le32(0), []byte{33}, make([]byte, 23),
		[]byte("u\x00"), []byte{2, 1, 2}, []byte("db2\x00"))
	r, err = ParseHandshakeResponse(lenencAuth)
	if err != nil || r.DB != "db2" {
		t.Fatalf("lenenc auth: %+v %v", r, err)
	}
}

func TestQueryTextAndUse(t *testing.T) {
	plain := append([]byte{ComQuery}, "USE `my``db`;"...)
	q, err := QueryText(plain, 0, true)
	if err != nil || UseSchema(q) != "my`db" {
		t.Fatalf("got %q %v", q, err)
	}
	withAttrs := cat([]byte{ComQuery, 0x00, 0x01}, []byte("use shop"))
	q, err = QueryText(withAttrs, ClientQueryAttributes, true)
	if err != nil || UseSchema(q) != "shop" {
		t.Fatalf("attrs: %q %v", q, err)
	}
	q, err = QueryText(withAttrs, 0, false)
	if err != nil || string(q) != "use shop" {
		t.Fatalf("heuristic: %q %v", q, err)
	}
	// One string attribute named "a" with value "v".
	oneAttr := cat([]byte{ComQuery, 0x01, 0x01, 0x00, 0x01, TypeVarString, 0x00}, lenenc("a"), lenenc("v"), []byte("select 1"))
	q, err = QueryText(oneAttr, ClientQueryAttributes, true)
	if err != nil || string(q) != "select 1" {
		t.Fatalf("one attr: %q %v", q, err)
	}
	if UseSchema([]byte("user_table select")) != "" || UseSchema([]byte("select 1")) != "" {
		t.Fatal("false USE match")
	}
}

func executeHeader(stmt uint32, flags byte) []byte {
	return cat([]byte{ComStmtExecute}, le32(stmt), []byte{flags}, le32(1))
}

func TestParseExecuteAllTypes(t *testing.T) {
	types := []ParamType{
		{TypeTiny, false}, {TypeShort, true}, {TypeLong, false}, {TypeLongLong, true},
		{TypeFloat, false}, {TypeDouble, false}, {TypeVarString, false}, {TypeBlob, false},
		{TypeDateTime, false}, {TypeDate, false}, {TypeTime, false}, {TypeNewDecimal, false}, {TypeLong, false},
	}
	var typeBytes []byte
	for _, ty := range types {
		f := byte(0)
		if ty.Unsigned {
			f = 0x80
		}
		typeBytes = append(typeBytes, ty.Type, f)
	}
	values := cat(
		[]byte{0xff},                  // tiny -1
		le16(65535),                   // unsigned short
		le32(uint32(0xfffffff6)),      // long -10
		le64(18446744073709551615),    // unsigned longlong max
		le32(math.Float32bits(1.5)),   // float
		le64(math.Float64bits(-2.25)), // double
		lenenc("O'Reilly\\"),          // string with quote and backslash
		lenenc("\xff\x00"),            // binary blob
		cat([]byte{7}, le16(2024), []byte{2, 29, 13, 5, 9}), // datetime
		cat([]byte{4}, le16(1999), []byte{12, 31}),          // date
		cat([]byte{8, 1}, le32(1), []byte{2, 3, 4}),         // time -26:03:04
		lenenc("12.50"), // decimal
	)
	// Last param is NULL: bitmap bit 12 set.
	bitmap := []byte{0x00, 0x10}
	p := cat(executeHeader(7, 0), bitmap, []byte{1}, typeBytes, values)
	e, err := ParseExecute(p, len(types), nil, 0, true)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"-1", "65535", "-10", "18446744073709551615", "1.5", "-2.25", `'O''Reilly\\'`, "X'ff00'",
		"'2024-02-29 13:05:09'", "'1999-12-31'", "'-26:03:04'", "12.50", "NULL"}
	if e.StmtID != 7 || !e.NewTypes || len(e.Literals) != len(want) {
		t.Fatalf("unexpected %+v", e)
	}
	for i := range want {
		if e.Literals[i] != want[i] {
			t.Errorf("param %d: got %s want %s", i, e.Literals[i], want[i])
		}
	}

	// Second execution reuses the cached types.
	p2 := cat(executeHeader(7, 0), []byte{0xff, 0x1f}, []byte{0})
	e2, err := ParseExecute(p2, len(types), e.Types, 0, true)
	if err != nil || e2.NewTypes || e2.Literals[0] != "NULL" {
		t.Fatalf("cached types: %+v %v", e2, err)
	}
	if _, err := ParseExecute(cat(executeHeader(7, 0), []byte{0x00}, []byte{0}, []byte{1}), 1, nil, 0, true); err != ErrNoTypes {
		t.Fatalf("expected ErrNoTypes, got %v", err)
	}
}

func TestParseExecuteQueryAttributes(t *testing.T) {
	// One statement parameter plus one query attribute, with names.
	p := cat(executeHeader(3, ParameterCountAvailable), []byte{2}, []byte{0x00}, []byte{1},
		[]byte{TypeLong, 0}, lenenc(""), []byte{TypeVarString, 0}, lenenc("trace"),
		le32(42), lenenc("abc"))
	e, err := ParseExecute(p, 1, nil, ClientQueryAttributes, true)
	if err != nil || len(e.Literals) != 1 || e.Literals[0] != "42" {
		t.Fatalf("got %+v %v", e, err)
	}
	// Unknown caps: the exact-length heuristic picks the attribute layout.
	e, err = ParseExecute(p, 1, nil, 0, false)
	if err != nil || !e.QueryAttributes || e.Literals[0] != "42" {
		t.Fatalf("heuristic: %+v %v", e, err)
	}
	// And the plain layout when there are no attributes.
	plain := cat(executeHeader(3, 0), []byte{0x00}, []byte{1}, []byte{TypeLong, 0}, le32(5))
	e, err = ParseExecute(plain, 1, nil, 0, false)
	if err != nil || e.QueryAttributes || e.Literals[0] != "5" {
		t.Fatalf("plain heuristic: %+v %v", e, err)
	}
}

func TestParseExecuteTruncated(t *testing.T) {
	p := cat(executeHeader(1, 0), []byte{0x00}, []byte{1}, []byte{TypeVarString, 0}, []byte{10, 'a', 'b'})
	if _, err := ParseExecute(p, 1, nil, 0, true); err == nil {
		t.Fatal("truncated value must fail")
	}
}

func TestStmtID(t *testing.T) {
	id, ok := StmtID(cat([]byte{ComStmtClose}, le32(99)))
	if !ok || id != 99 {
		t.Fatal(id, ok)
	}
}
