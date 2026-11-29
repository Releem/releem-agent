//go:build linux && (amd64 || arm64)

package ebpf

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	cebpf "github.com/cilium/ebpf"
	"github.com/cilium/ebpf/link"
)

// libSSL is the shared OpenSSL library mapped into mysqld.
type libSSL struct {
	// Path is the file to open and attach to, valid from the agent's mount
	// namespace (/proc/<pid>/root/... or /proc/<pid>/map_files/...).
	Path string
	// Name is the path as mysqld sees it, for logs.
	Name string
}

const deletedSuffix = " (deleted)"

// findLibSSL locates libssl in the memory maps of pid.
func findLibSSL(pid uint32) (libSSL, error) {
	f, err := os.Open(fmt.Sprintf("/proc/%d/maps", pid))
	if err != nil {
		return libSSL{}, err
	}
	defer f.Close()
	return parseLibSSL(f, pid)
}

// parseLibSSL picks the libssl mapping from /proc/<pid>/maps content. A
// library replaced on disk after mysqld started shows as "(deleted)"; it is
// opened through map_files, which still points at the mapped file.
func parseLibSSL(r io.Reader, pid uint32) (libSSL, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		// address perms offset dev inode pathname
		fields := strings.SplitN(sc.Text(), " ", 6)
		if len(fields) < 6 {
			continue
		}
		name := strings.TrimLeft(fields[5], " ")
		if !strings.HasPrefix(name, "/") {
			continue
		}
		deleted := strings.HasSuffix(name, deletedSuffix)
		clean := strings.TrimSuffix(name, deletedSuffix)
		if !strings.HasPrefix(filepath.Base(clean), "libssl.so") {
			continue
		}
		if deleted {
			return libSSL{Path: fmt.Sprintf("/proc/%d/map_files/%s", pid, fields[0]), Name: name}, nil
		}
		return libSSL{Path: fmt.Sprintf("/proc/%d/root%s", pid, clean), Name: clean}, nil
	}
	if err := sc.Err(); err != nil {
		return libSSL{}, err
	}
	return libSSL{}, errors.New("mysqld is not linked with a shared libssl (static OpenSSL, wolfSSL or no TLS support)")
}

type sslProbe struct {
	sym      string
	prog     *cebpf.Program
	ret      bool
	required bool
}

// attachTLS attaches the OpenSSL uprobes to the libssl of opt.PID. It fails
// only when SSL_read or SSL_write cannot be attached; then nothing stays
// attached.
func (t *Tracer) attachTLS() (libSSL, error) {
	lib, err := findLibSSL(t.opt.PID)
	if err != nil {
		return lib, err
	}
	ex, err := link.OpenExecutable(lib.Path)
	if err != nil {
		return lib, fmt.Errorf("opening %s: %w", lib.Name, err)
	}
	p := &t.objs.mysqlPrograms
	probes := []sslProbe{
		{"SSL_read", p.UprobeSslRead, false, true},
		{"SSL_read", p.UretprobeSslRead, true, true},
		{"SSL_write", p.UprobeSslWrite, false, true},
		{"SSL_read_ex", p.UprobeSslReadEx, false, false},
		{"SSL_read_ex", p.UretprobeSslRead, true, false},
		{"SSL_write_ex", p.UprobeSslWriteEx, false, false},
		{"SSL_peek", p.UprobeSslPeek, false, false},
		{"SSL_peek", p.UretprobeSslRead, true, false},
		{"SSL_set_fd", p.UprobeSslSetFd, false, false},
		{"SSL_free", p.UprobeSslFree, false, false},
	}
	opts := &link.UprobeOptions{PID: int(t.opt.PID)}
	var links []link.Link
	var skipped []string
	for _, pr := range probes {
		var l link.Link
		if pr.ret {
			l, err = ex.Uretprobe(pr.sym, pr.prog, opts)
		} else {
			l, err = ex.Uprobe(pr.sym, pr.prog, opts)
		}
		if err != nil {
			if pr.required {
				for _, l := range links {
					l.Close()
				}
				return lib, fmt.Errorf("attaching %s in %s: %w", pr.sym, lib.Name, err)
			}
			skipped = append(skipped, pr.sym)
			continue
		}
		links = append(links, l)
	}
	if len(skipped) > 0 {
		t.opt.Logf("Query collection: optional OpenSSL probes not attached: %s", strings.Join(dedup(skipped), ", "))
	}
	t.links = append(t.links, links...)
	return lib, nil
}

func dedup(s []string) []string {
	seen := map[string]bool{}
	out := s[:0]
	for _, v := range s {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}
