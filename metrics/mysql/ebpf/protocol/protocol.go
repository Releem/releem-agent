// Package protocol parses the parts of the MySQL classic client/server
// protocol that the eBPF query collector needs: the handshake response,
// COM_INIT_DB, COM_QUERY (for USE), COM_STMT_PREPARE and COM_STMT_EXECUTE
// with its binary parameters. All functions take the packet payload without
// the 4-byte packet header. It is pure Go and does not depend on eBPF.
package protocol

import (
	"bytes"
	"encoding/binary"
	"errors"
)

// Command bytes.
const (
	ComQuit             = 0x01
	ComInitDB           = 0x02
	ComQuery            = 0x03
	ComPing             = 0x0e
	ComChangeUser       = 0x11
	ComStmtPrepare      = 0x16
	ComStmtExecute      = 0x17
	ComStmtSendLongData = 0x18
	ComStmtClose        = 0x19
	ComStmtReset        = 0x1a
	ComSetOption        = 0x1b
	ComStmtFetch        = 0x1c
	ComResetConnection  = 0x1f
)

// Capability flags used here.
const (
	ClientConnectWithDB     = 0x00000008
	ClientCompress          = 0x00000020
	ClientProtocol41        = 0x00000200
	ClientSSL               = 0x00000800
	ClientSecureConnection  = 0x00008000
	ClientPluginAuth        = 0x00080000
	ClientConnectAttrs      = 0x00100000
	ClientPluginAuthLenenc  = 0x00200000
	ClientZstdCompression   = 0x04000000
	ClientQueryAttributes   = 0x08000000
	ParameterCountAvailable = 0x08 // COM_STMT_EXECUTE flags bit
)

var errShort = errors.New("protocol: packet too short")

// readLenEncInt reads a length-encoded integer.
func readLenEncInt(b []byte) (v uint64, n int, err error) {
	if len(b) == 0 {
		return 0, 0, errShort
	}
	switch c := b[0]; {
	case c < 0xfb:
		return uint64(c), 1, nil
	case c == 0xfc:
		if len(b) < 3 {
			return 0, 0, errShort
		}
		return uint64(binary.LittleEndian.Uint16(b[1:])), 3, nil
	case c == 0xfd:
		if len(b) < 4 {
			return 0, 0, errShort
		}
		return uint64(b[1]) | uint64(b[2])<<8 | uint64(b[3])<<16, 4, nil
	case c == 0xfe:
		if len(b) < 9 {
			return 0, 0, errShort
		}
		return binary.LittleEndian.Uint64(b[1:]), 9, nil
	default:
		return 0, 0, errors.New("protocol: invalid length-encoded integer")
	}
}

// readLenEncString reads a length-encoded string.
func readLenEncString(b []byte) ([]byte, int, error) {
	l, n, err := readLenEncInt(b)
	if err != nil {
		return nil, 0, err
	}
	if uint64(len(b)-n) < l {
		return nil, 0, errShort
	}
	return b[n : n+int(l)], n + int(l), nil
}

// HandshakeResponse holds what the collector needs from HandshakeResponse41.
type HandshakeResponse struct {
	Capabilities uint32
	User         string
	DB           string
	// SSLRequest is true for the short packet that precedes a TLS upgrade.
	SSLRequest bool
}

// ParseHandshakeResponse parses HandshakeResponse41 or an SSLRequest.
func ParseHandshakeResponse(p []byte) (HandshakeResponse, error) {
	var r HandshakeResponse
	if len(p) < 32 {
		return r, errShort
	}
	r.Capabilities = binary.LittleEndian.Uint32(p)
	if r.Capabilities&ClientProtocol41 == 0 {
		return r, errors.New("protocol: pre-4.1 handshake is not supported")
	}
	if len(p) == 32 && r.Capabilities&ClientSSL != 0 {
		r.SSLRequest = true
		return r, nil
	}
	b := p[32:]
	i := bytes.IndexByte(b, 0)
	if i < 0 {
		return r, errShort
	}
	r.User = string(b[:i])
	b = b[i+1:]
	switch {
	case r.Capabilities&ClientPluginAuthLenenc != 0:
		_, n, err := readLenEncString(b)
		if err != nil {
			return r, err
		}
		b = b[n:]
	case r.Capabilities&ClientSecureConnection != 0:
		if len(b) < 1 || len(b) < 1+int(b[0]) {
			return r, errShort
		}
		b = b[1+int(b[0]):]
	default:
		i := bytes.IndexByte(b, 0)
		if i < 0 {
			return r, errShort
		}
		b = b[i+1:]
	}
	if r.Capabilities&ClientConnectWithDB != 0 {
		i := bytes.IndexByte(b, 0)
		if i < 0 {
			i = len(b)
		}
		r.DB = string(b[:i])
	}
	return r, nil
}

// QueryText returns the SQL text of a COM_QUERY payload (starting with the
// command byte). With query attributes enabled the attribute block is
// skipped. When capsKnown is false a zero-attribute block (0x00 0x01) is
// detected heuristically.
func QueryText(p []byte, caps uint32, capsKnown bool) ([]byte, error) {
	if len(p) < 1 || p[0] != ComQuery {
		return nil, errors.New("protocol: not COM_QUERY")
	}
	b := p[1:]
	qa := caps&ClientQueryAttributes != 0
	if !capsKnown {
		qa = len(b) >= 2 && b[0] == 0x00 && b[1] == 0x01
	}
	if !qa {
		return b, nil
	}
	count, n, err := readLenEncInt(b)
	if err != nil {
		return nil, err
	}
	b = b[n:]
	_, n, err = readLenEncInt(b) // parameter_set_count, always 1
	if err != nil {
		return nil, err
	}
	b = b[n:]
	if count == 0 {
		return b, nil
	}
	if count > 1<<16 {
		return nil, errors.New("protocol: too many query attributes")
	}
	nulls := (int(count) + 7) / 8
	if len(b) < nulls+1 {
		return nil, errShort
	}
	bitmap := b[:nulls]
	b = b[nulls:]
	if b[0] != 1 { // new_params_bind_flag must be set for COM_QUERY
		return nil, errors.New("protocol: query attributes without types")
	}
	b = b[1:]
	types := make([]ParamType, count)
	for i := range types {
		if len(b) < 2 {
			return nil, errShort
		}
		types[i] = ParamType{Type: b[0], Unsigned: b[1]&0x80 != 0}
		b = b[2:]
		_, n, err := readLenEncString(b)
		if err != nil {
			return nil, err
		}
		b = b[n:]
	}
	for i, t := range types {
		if bitmap[i/8]&(1<<(uint(i)%8)) != 0 {
			continue
		}
		_, n, err := decodeValue(b, t)
		if err != nil {
			return nil, err
		}
		b = b[n:]
	}
	return b, nil
}

// UseSchema returns the schema of a "USE db" statement, or "" otherwise.
func UseSchema(query []byte) string {
	q := bytes.TrimSpace(query)
	if len(q) < 4 || !(q[0] == 'u' || q[0] == 'U') || !(q[1] == 's' || q[1] == 'S') || !(q[2] == 'e' || q[2] == 'E') {
		return ""
	}
	if q[3] != ' ' && q[3] != '\t' && q[3] != '\n' && q[3] != '`' {
		return ""
	}
	name := bytes.TrimSpace(q[3:])
	name = bytes.TrimRight(name, "; \t\r\n")
	if len(name) >= 2 && name[0] == '`' && name[len(name)-1] == '`' {
		name = bytes.ReplaceAll(name[1:len(name)-1], []byte("``"), []byte("`"))
	}
	return string(name)
}

// StmtID returns the statement id of COM_STMT_EXECUTE/CLOSE/RESET/
// SEND_LONG_DATA/FETCH payloads (starting with the command byte).
func StmtID(p []byte) (uint32, bool) {
	if len(p) < 5 {
		return 0, false
	}
	return binary.LittleEndian.Uint32(p[1:]), true
}
