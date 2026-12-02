//go:build linux && (amd64 || arm64)

package ebpf

import (
	"os"
	"testing"
)

func TestClosedDescriptorIsNotExcluded(t *testing.T) {
	// Events of a connection that closed before the reader classified it
	// must still be parsed.
	f, err := os.CreateTemp(t.TempDir(), "fd")
	if err != nil {
		t.Fatal(err)
	}
	fd := uint32(f.Fd())
	s := newSockets(uint32(os.Getpid()), nil)
	if !s.excluded(fd) {
		t.Fatal("an open regular file must be excluded")
	}
	f.Close()
	if s.excluded(fd) {
		t.Fatal("a closed descriptor must not be excluded")
	}
}
