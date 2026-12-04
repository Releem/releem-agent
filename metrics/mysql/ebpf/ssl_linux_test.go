//go:build linux && (amd64 || arm64)

package ebpf

import (
	"strings"
	"testing"
)

const mapsPrefix = `55d0c0a00000-55d0c1200000 r--p 00000000 08:01 1312 /usr/sbin/mysqld
7f1e2a000000-7f1e2a021000 rw-p 00000000 00:00 0
7f1e2b400000-7f1e2b4a0000 r--p 00000000 08:01 4051 /usr/lib/x86_64-linux-gnu/libcrypto.so.3
`

func TestParseLibSSL(t *testing.T) {
	cases := []struct {
		name, maps, path, display string
	}{
		{
			"system library",
			mapsPrefix + "7f1e2b800000-7f1e2b81f000 r--p 00000000 08:01 4061                       /usr/lib/x86_64-linux-gnu/libssl.so.3\n",
			"/proc/42/root/usr/lib/x86_64-linux-gnu/libssl.so.3",
			"/usr/lib/x86_64-linux-gnu/libssl.so.3",
		},
		{
			"replaced on disk",
			mapsPrefix + "7f1e2b800000-7f1e2b81f000 r--p 00000000 08:01 4061 /usr/lib/x86_64-linux-gnu/libssl.so.3 (deleted)\n",
			"/proc/42/map_files/7f1e2b800000-7f1e2b81f000",
			"/usr/lib/x86_64-linux-gnu/libssl.so.3 (deleted)",
		},
		{
			"bundled with mysqld",
			mapsPrefix + "7f1e2b800000-7f1e2b81f000 r--p 00000000 08:01 77 /opt/mysql/lib/private/libssl.so.1.1\n",
			"/proc/42/root/opt/mysql/lib/private/libssl.so.1.1",
			"/opt/mysql/lib/private/libssl.so.1.1",
		},
	}
	for _, c := range cases {
		lib, err := parseLibSSL(strings.NewReader(c.maps), 42)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if lib.Path != c.path || lib.Name != c.display {
			t.Errorf("%s: got %+v", c.name, lib)
		}
	}
	if _, err := parseLibSSL(strings.NewReader(mapsPrefix), 42); err == nil {
		t.Error("no libssl mapped: expected an error")
	}
	// libssl3-like names that are not libssl.so must not match.
	if _, err := parseLibSSL(strings.NewReader(mapsPrefix+"7f-80 r--p 0 08:01 1 /usr/lib/libssl_helper.so\n"), 42); err == nil {
		t.Error("libssl_helper.so must not match")
	}
}
