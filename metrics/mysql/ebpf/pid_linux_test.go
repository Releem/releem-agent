//go:build linux && (amd64 || arm64)

package ebpf

import (
	"os"
	"path/filepath"
	"testing"
)

func TestHostPort(t *testing.T) {
	for host, want := range map[string]uint16{
		"localhost:51234":  51234,
		"172.17.0.1:40000": 40000,
		"::1:3307":         3307,
	} {
		if got, ok := hostPort(host); !ok || got != want {
			t.Errorf("hostPort(%q) = %d, %v; want %d", host, got, ok, want)
		}
	}
	for _, host := range []string{"localhost", "", "host:", "host:0", "host:x"} {
		if _, ok := hostPort(host); ok {
			t.Errorf("hostPort(%q) must have no port", host)
		}
	}
}

func TestScanTCPRemotePort(t *testing.T) {
	// A listening socket on 3306 and the server side of a connection from
	// 172.17.0.1:40000 (0x9C40) to 172.17.0.3:3306 (0x0CEA).
	const tcp = `  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 00000000:0CEA 00000000:0000 0A 00000000:00000000 00:00000000 00000000   999        0 1111 1 0000000000000000 100 0 0 10 0
   1: 030011AC:0CEA 010011AC:9C40 01 00000000:00000000 00:00000000 00000000   999        0 2222 1 0000000000000000 20 4 30 10 -1
`
	path := filepath.Join(t.TempDir(), "tcp")
	if err := os.WriteFile(path, []byte(tcp), 0o644); err != nil {
		t.Fatal(err)
	}
	got := map[uint64]sockInfo{}
	scanTCP(path, got)
	if got[1111] != (sockInfo{port: 3306}) {
		t.Errorf("listening socket: %+v", got[1111])
	}
	if got[2222] != (sockInfo{port: 3306, remPort: 40000}) {
		t.Errorf("connection: %+v", got[2222])
	}
}

func TestPickListeningSingleCandidate(t *testing.T) {
	if pid, err := pickListening([]uint32{42}, 3306, ""); err != nil || pid != 42 {
		t.Fatalf("pickListening = %d, %v", pid, err)
	}
}
