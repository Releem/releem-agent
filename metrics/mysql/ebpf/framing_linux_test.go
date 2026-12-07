//go:build linux && (amd64 || arm64)

package ebpf

import (
	"context"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Releem/mysqlconfigurer/metrics/mysql/querycollect"
	"golang.org/x/sys/unix"
)

// Run in an isolated Linux guest with tracefs mounted and BPF privileges.
func TestLivePacketFraming(t *testing.T) {
	if os.Getenv("RELEEM_TEST_BPF") != "1" {
		t.Skip("requires an isolated BPF-enabled guest")
	}
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(pair[0])
	defer unix.Close(pair[1])
	agg := querycollect.NewAggregator()
	tr, err := Start(context.Background(), agg, Options{PID: uint32(os.Getpid())})
	if err != nil {
		t.Fatal(err)
	}
	closeTracer := sync.OnceFunc(tr.Close)
	defer closeTracer()
	request := func(body []byte, split int, bodySplit bool, seq byte) {
		t.Helper()
		header := []byte{byte(len(body)), byte(len(body) >> 8), byte(len(body) >> 16), seq}
		if _, err := unix.Writev(pair[0], [][]byte{header, body}); err != nil {
			t.Fatal(err)
		}
		if split > 0 {
			if n, err := unix.Read(pair[1], make([]byte, split)); err != nil || n != split {
				t.Fatal(n, err)
			}
		}
		buf := make([]byte, len(body))
		if bodySplit {
			if n, err := unix.Readv(pair[1], [][]byte{header[split:], buf[:5]}); err != nil || n != 4-split+5 {
				t.Fatal(n, err)
			}
			if n, err := unix.Read(pair[1], buf[5:]); err != nil || n != len(body)-5 {
				t.Fatal(n, err)
			}
		} else if split == 2 {
			n, _, _, _, err := unix.RecvmsgBuffers(pair[1], [][]byte{header[split:], buf}, nil, 0)
			if err != nil || n != 4-split+len(body) {
				t.Fatal(n, err)
			}
		} else if n, err := unix.Readv(pair[1], [][]byte{header[split:], buf}); err != nil || n != 4-split+len(body) {
			t.Fatal(n, err)
		}
	}
	respond := func(body []byte) {
		t.Helper()
		parts := [][]byte{{byte(len(body) + 8), 0, 0, 1}, body}
		for i := 0; i < 8; i++ {
			parts = append(parts, []byte{0})
		}
		if _, err := unix.SendmsgBuffers(pair[1], parts, nil, nil, 0); err != nil {
			t.Fatal(err)
		}
	}
	hs := make([]byte, 32)
	hs[0] = 8
	hs[1] = 0x82 // CONNECT_WITH_DB, PROTOCOL_41 and SECURE_CONNECTION
	hs = append(hs, 'u', 0, 0, 'd', 'b', 0)
	request(hs, 1, false, 1)
	for i := 1; i <= 5; i++ {
		body := append([]byte{0x16}, []byte("SELECT c FROM tbl")...)
		if i == 4 {
			body = append(body, strings.Repeat(" ", 18000)...)
		}
		split := 1 + (i-1)%3
		request(body, split, i == 1, 0)
		respond([]byte{0, byte(i), 0, 0, 0, 0, 0, 0, 0, 0, 0, 0})
		request([]byte{0x17, byte(i), 0, 0, 0, 0, 1, 0, 0, 0}, split, false, 0)
		respond([]byte{0})
	}
	request([]byte{1}, 0, false, 0) // QUIT flushes the truncated, unresolved statement.
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		var known, unknown uint64
		for _, r := range agg.Rows(false) {
			if r.QueryID == "prepared_unknown" {
				unknown += r.Calls
			} else if r.Schema == "db" {
				known += r.Calls
			}
		}
		if known == 3 && unknown == 2 {
			// Force an unexpected reader failure while its context is still live.
			if err := tr.rd.Close(); err != nil {
				t.Fatal(err)
			}
			select {
			case <-tr.Err:
			case <-time.After(2 * time.Second):
				t.Fatal("no reader failure reported")
			}
			closeTracer()
			for _, link := range tr.links {
				if _, err := link.Info(); err == nil {
					t.Fatal("tracepoint still attached")
				}
			}
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("unexpected captured rows: %+v", agg.Rows(false))
}
