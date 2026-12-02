//go:build linux && (amd64 || arm64)

package ebpf

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// sockets classifies file descriptors of mysqld: only sockets of the classic
// protocol are traced; X Protocol and Group Replication sockets and any
// non-socket descriptors are excluded.
type sockets struct {
	pid      uint32
	excludeP map[uint16]bool

	mu      sync.Mutex
	byInode map[uint64]sockInfo
	scanned time.Time
}

type sockInfo struct {
	port uint16
	path string
}

func newSockets(pid uint32, exclude []uint16) *sockets {
	m := map[uint16]bool{}
	for _, p := range exclude {
		m[p] = true
	}
	return &sockets{pid: pid, excludeP: m, byInode: map[uint64]sockInfo{}}
}

func (s *sockets) excluded(fd uint32) bool {
	target, err := os.Readlink(fmt.Sprintf("/proc/%d/fd/%d", s.pid, fd))
	if err != nil {
		// Already closed. Its events are still in the ring buffer behind
		// this one: a short connection (connect, a few statements, quit)
		// often closes before the reader gets here, and excluding it would
		// drop all of its statements. Keep it; the protocol parser rejects
		// what is not the classic protocol.
		return false
	}
	if !strings.HasPrefix(target, "socket:[") {
		return true
	}
	inode, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimPrefix(target, "socket:["), "]"), 10, 64)
	if err != nil {
		return false
	}
	info, ok := s.lookup(inode)
	if !ok {
		return false
	}
	if info.port != 0 && s.excludeP[info.port] {
		return true
	}
	return strings.Contains(filepath.Base(info.path), "mysqlx")
}

func (s *sockets) lookup(inode uint64) (sockInfo, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if info, ok := s.byInode[inode]; ok {
		return info, true
	}
	if time.Since(s.scanned) < time.Second {
		return sockInfo{}, false
	}
	s.scanned = time.Now()
	s.byInode = map[uint64]sockInfo{}
	base := fmt.Sprintf("/proc/%d/net/", s.pid)
	for _, f := range []string{"tcp", "tcp6"} {
		scanTCP(base+f, s.byInode)
	}
	scanUnix(base+"unix", s.byInode)
	info, ok := s.byInode[inode]
	return info, ok
}

// scanTCP reads /proc/net/tcp{,6}: "sl local rem st ... uid timeout inode".
func scanTCP(path string, out map[uint64]sockInfo) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Scan() // header
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 10 {
			continue
		}
		local := fields[1]
		i := strings.LastIndexByte(local, ':')
		if i < 0 {
			continue
		}
		port, err := strconv.ParseUint(local[i+1:], 16, 16)
		if err != nil {
			continue
		}
		inode, err := strconv.ParseUint(fields[9], 10, 64)
		if err != nil || inode == 0 {
			continue
		}
		out[inode] = sockInfo{port: uint16(port)}
	}
}

// scanUnix reads /proc/net/unix: "Num RefCount Protocol Flags Type St Inode Path".
func scanUnix(path string, out map[uint64]sockInfo) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Scan()
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 7 {
			continue
		}
		inode, err := strconv.ParseUint(fields[6], 10, 64)
		if err != nil {
			continue
		}
		p := ""
		if len(fields) >= 8 {
			p = fields[7]
		}
		out[inode] = sockInfo{path: p}
	}
}

// FindMysqldPID returns the pid of the local mysqld/mariadbd. With several
// candidates, the one listening on port (or the unix socket path) wins.
func FindMysqldPID(port int, socketPath string) (uint32, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0, err
	}
	var candidates []uint32
	for _, e := range entries {
		pid, err := strconv.ParseUint(e.Name(), 10, 32)
		if err != nil {
			continue
		}
		comm, err := os.ReadFile(filepath.Join("/proc", e.Name(), "comm"))
		if err != nil {
			continue
		}
		switch strings.TrimSpace(string(comm)) {
		case "mysqld", "mariadbd":
			candidates = append(candidates, uint32(pid))
		}
	}
	switch len(candidates) {
	case 0:
		return 0, fmt.Errorf("no local mysqld/mariadbd process found")
	case 1:
		return candidates[0], nil
	}
	for _, pid := range candidates {
		if listensOn(pid, port, socketPath) {
			return pid, nil
		}
	}
	return 0, fmt.Errorf("several mysqld processes found (%v) and none listens on port %d / %s", candidates, port, socketPath)
}

func listensOn(pid uint32, port int, socketPath string) bool {
	byInode := map[uint64]sockInfo{}
	base := fmt.Sprintf("/proc/%d/net/", pid)
	scanTCP(base+"tcp", byInode)
	scanTCP(base+"tcp6", byInode)
	scanUnix(base+"unix", byInode)
	fds, err := os.ReadDir(fmt.Sprintf("/proc/%d/fd", pid))
	if err != nil {
		return false
	}
	for _, fd := range fds {
		target, err := os.Readlink(fmt.Sprintf("/proc/%d/fd/%s", pid, fd.Name()))
		if err != nil || !strings.HasPrefix(target, "socket:[") {
			continue
		}
		inode, _ := strconv.ParseUint(strings.TrimSuffix(strings.TrimPrefix(target, "socket:["), "]"), 10, 64)
		info, ok := byInode[inode]
		if !ok {
			continue
		}
		if (port > 0 && int(info.port) == port) || (socketPath != "" && info.path == socketPath) {
			return true
		}
	}
	return false
}
