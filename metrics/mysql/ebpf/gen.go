// Package ebpf loads the MySQL protocol tracer into the kernel and feeds its
// events to querycollect. See bpf/mysql.bpf.c and the Makefile.
package ebpf

//go:generate sh -c "go tool bpf2go -tags linux -target amd64,arm64 -type event mysql bpf/mysql.bpf.c -- -O2 -g -Wall -Werror -I/usr/include/$(uname -m)-linux-gnu"
