//go:build linux && (amd64 || arm64)

package ebpf

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// FindMysqldPIDForConn returns the pid of the local mysqld/mariadbd that
// serves db.
//
// It asks the server for the client port of one of db's own TCP connections
// and looks for the process that owns the server side of that connection. This
// picks the right process when several run on the host, for example in
// containers that all listen on 3306 in their own network namespaces behind
// docker-proxy, and refuses when the server is not a local process at all
// (a proxy on localhost in front of a remote server).
//
// Over a unix socket, or when the server cannot be asked, it falls back to
// FindMysqldPID with port and socketPath.
func FindMysqldPIDForConn(ctx context.Context, db *sql.DB, port int, socketPath string) (uint32, error) {
	candidates, err := mysqldCandidates()
	if err != nil {
		return 0, err
	}
	if db != nil {
		pid, found, err := pidByConnection(ctx, db, candidates)
		if found || err != nil {
			return pid, err
		}
	}
	return pickListening(candidates, port, socketPath)
}

// pidByConnection returns found=false when the connection is not TCP or the
// server cannot be asked, so the caller falls back to listening sockets.
func pidByConnection(ctx context.Context, db *sql.DB, candidates []uint32) (uint32, bool, error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return 0, false, nil
	}
	// Hold the connection while its socket is looked up.
	defer conn.Close()
	var host string
	var serverPort int
	err = conn.QueryRowContext(ctx,
		"SELECT HOST, @@port FROM information_schema.PROCESSLIST WHERE ID = CONNECTION_ID()").Scan(&host, &serverPort)
	if err != nil {
		return 0, false, nil
	}
	clientPort, ok := hostPort(host)
	if !ok || serverPort <= 0 || serverPort > 65535 {
		return 0, false, nil
	}
	var owners []uint32
	unreadable := false
	for _, pid := range candidates {
		has, ok := hasSocket(pid, func(s sockInfo) bool {
			return s.port == uint16(serverPort) && s.remPort == clientPort
		})
		if has {
			owners = append(owners, pid)
		}
		unreadable = unreadable || !ok
	}
	switch {
	case len(owners) == 1:
		return owners[0], true, nil
	case len(owners) == 0 && unreadable:
		// Without access to every candidate's descriptors (not root) the
		// owner may be among the unreadable ones.
		return 0, false, nil
	case len(owners) == 0:
		return 0, true, fmt.Errorf("the server the agent is connected to is not a local mysqld/mariadbd process (no local process %v owns the connection from port %d to port %d)", candidates, clientPort, serverPort)
	}
	return 0, true, fmt.Errorf("several mysqld processes (%v) own the agent's connection", owners)
}

// hostPort returns the client port from PROCESSLIST.HOST ("host:port"); a
// unix socket connection has no port ("localhost").
func hostPort(host string) (uint16, bool) {
	i := strings.LastIndexByte(host, ':')
	if i < 0 {
		return 0, false
	}
	p, err := strconv.ParseUint(host[i+1:], 10, 16)
	if err != nil || p == 0 {
		return 0, false
	}
	return uint16(p), true
}

// FindMysqldPID returns the pid of the local mysqld/mariadbd: the only one,
// or the only one listening on port (or the unix socket path).
func FindMysqldPID(port int, socketPath string) (uint32, error) {
	candidates, err := mysqldCandidates()
	if err != nil {
		return 0, err
	}
	return pickListening(candidates, port, socketPath)
}

func mysqldCandidates() ([]uint32, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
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
	if len(candidates) == 0 {
		return nil, fmt.Errorf("no local mysqld/mariadbd process found")
	}
	return candidates, nil
}

func pickListening(candidates []uint32, port int, socketPath string) (uint32, error) {
	if len(candidates) == 1 {
		return candidates[0], nil
	}
	var matched []uint32
	for _, pid := range candidates {
		if has, _ := hasSocket(pid, func(s sockInfo) bool {
			return (port > 0 && int(s.port) == port) || (socketPath != "" && s.path == socketPath)
		}); has {
			matched = append(matched, pid)
		}
	}
	if len(matched) == 1 {
		return matched[0], nil
	}
	// Ports and paths are per network/mount namespace: containers can all
	// listen on 3306, so more than one match is as unusable as none.
	return 0, fmt.Errorf("several mysqld processes found (%v) and %d of them listen on port %d / %q", candidates, len(matched), port, socketPath)
}

// hasSocket reports whether pid has an open socket for which match is true;
// readable is false when its descriptors cannot be listed.
func hasSocket(pid uint32, match func(sockInfo) bool) (has, readable bool) {
	byInode := map[uint64]sockInfo{}
	base := fmt.Sprintf("/proc/%d/net/", pid)
	scanTCP(base+"tcp", byInode)
	scanTCP(base+"tcp6", byInode)
	scanUnix(base+"unix", byInode)
	fds, err := os.ReadDir(fmt.Sprintf("/proc/%d/fd", pid))
	if err != nil {
		return false, false
	}
	for _, fd := range fds {
		target, err := os.Readlink(fmt.Sprintf("/proc/%d/fd/%s", pid, fd.Name()))
		if err != nil || !strings.HasPrefix(target, "socket:[") {
			continue
		}
		inode, _ := strconv.ParseUint(strings.TrimSuffix(strings.TrimPrefix(target, "socket:["), "]"), 10, 64)
		if info, ok := byInode[inode]; ok && match(info) {
			return true, true
		}
	}
	return false, true
}
