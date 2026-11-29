//go:build linux && (amd64 || arm64)

package ebpf

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/Releem/mysqlconfigurer/metrics/mysql/querycollect"
	cebpf "github.com/cilium/ebpf"
	"github.com/cilium/ebpf/features"
	"github.com/cilium/ebpf/link"
	"github.com/cilium/ebpf/ringbuf"
	"github.com/cilium/ebpf/rlimit"
)

// Supported reports whether eBPF collection can be built into this binary.
const Supported = true

const (
	pollInterval = 100 * time.Millisecond
	evHeader     = 32
	stExcluded   = 3
	cntDrops     = 1
	cntTLSNoFD   = 2
)

// bpfConn mirrors struct conn in bpf/mysql.bpf.c (40 bytes).
type bpfConn struct {
	ReqTs      uint64
	PartialTs  uint64
	PartialLen uint32
	Remaining  uint32
	StmtID     uint32
	State      uint8
	Cmd        uint8
	Pending    uint8
	Partial    uint8
	PartialSeq uint8
	BadReads   uint8
	TLS        uint8
	_          [5]uint8
}

type bpfConnKey struct {
	PID uint32
	FD  uint32
}

// Options configure the tracer.
type Options struct {
	PID uint32
	// ExcludePorts are local TCP ports that are not classic protocol
	// (X Protocol, Group Replication).
	ExcludePorts []uint16
	// TLS attaches uprobes to mysqld's shared libssl to parse TLS
	// connections. When that is not possible they stay opaque.
	TLS  bool
	Logf func(format string, args ...interface{})
}

// Check verifies kernel support and privileges without loading anything.
func Check() error {
	if _, err := os.Stat("/sys/kernel/btf/vmlinux"); err != nil {
		return fmt.Errorf("kernel BTF is not available (/sys/kernel/btf/vmlinux): %w", err)
	}
	if err := features.HaveMapType(cebpf.RingBuf); err != nil {
		return fmt.Errorf("BPF ring buffer is not supported (kernel 5.8+ required): %w", err)
	}
	if err := features.HaveProgramType(cebpf.TracePoint); err != nil {
		return fmt.Errorf("tracepoint programs are not supported: %w", err)
	}
	return nil
}

// Tracer is a running tracer.
type Tracer struct {
	objs   mysqlObjects
	links  []link.Link
	rd     *ringbuf.Reader
	agg    *querycollect.Aggregator
	opt    Options
	socks  *sockets
	ignore map[bpfConnKey]struct{}
	cancel context.CancelFunc
	wg     sync.WaitGroup
	// Err receives a fatal reader error (the tracer stopped).
	Err chan error
}

// Start loads the programs, attaches them to mysqld and starts feeding agg.
func Start(ctx context.Context, agg *querycollect.Aggregator, opt Options) (*Tracer, error) {
	if opt.Logf == nil {
		opt.Logf = func(string, ...interface{}) {}
	}
	if err := Check(); err != nil {
		return nil, err
	}
	if err := rlimit.RemoveMemlock(); err != nil {
		return nil, fmt.Errorf("raising memlock limit: %w", err)
	}
	t := &Tracer{agg: agg, opt: opt, socks: newSockets(opt.PID, opt.ExcludePorts), ignore: map[bpfConnKey]struct{}{}, Err: make(chan error, 1)}
	spec, err := loadMysql()
	if err != nil {
		return nil, fmt.Errorf("loading eBPF spec: %w", err)
	}
	if err := spec.LoadAndAssign(&t.objs, nil); err != nil {
		var ve *cebpf.VerifierError
		if errors.As(err, &ve) {
			return nil, fmt.Errorf("loading eBPF programs: %+v", ve)
		}
		return nil, fmt.Errorf("loading eBPF programs: %w", err)
	}
	if err := t.objs.TargetPids.Put(opt.PID, uint8(1)); err != nil {
		t.Close()
		return nil, fmt.Errorf("setting target pid: %w", err)
	}
	// Uprobes go first: once the syscall tracepoints run, a TLS connection
	// must already be recognised by its SSL_read calls.
	if opt.TLS {
		if lib, err := t.attachTLS(); err != nil {
			opt.Logf("Query collection: TLS connections are not parsed (%v)", err)
		} else if err := t.objs.TlsEnabled.Set(uint8(1)); err != nil {
			opt.Logf("Query collection: TLS connections are not parsed (enabling TLS probes: %v)", err)
		} else {
			opt.Logf("Query collection: TLS connections are parsed through %s", lib.Name)
		}
	} else {
		opt.Logf("Query collection: TLS connections are not parsed (ebpf_tls_disabled is set)")
	}
	progs := []struct {
		name string
		prog *cebpf.Program
	}{
		{"sys_enter_read", t.objs.EnterRead}, {"sys_exit_read", t.objs.ExitRead},
		{"sys_enter_recvfrom", t.objs.EnterRecvfrom}, {"sys_exit_recvfrom", t.objs.ExitRecvfrom},
		{"sys_enter_readv", t.objs.EnterReadv}, {"sys_exit_readv", t.objs.ExitReadv},
		{"sys_enter_recvmsg", t.objs.EnterRecvmsg}, {"sys_exit_recvmsg", t.objs.ExitRecvmsg},
		{"sys_enter_write", t.objs.EnterWrite}, {"sys_enter_sendto", t.objs.EnterSendto},
		{"sys_enter_writev", t.objs.EnterWritev}, {"sys_enter_sendmsg", t.objs.EnterSendmsg},
		{"sys_exit_accept", t.objs.ExitAccept}, {"sys_exit_accept4", t.objs.ExitAccept4},
		{"sys_enter_close", t.objs.EnterClose},
	}
	for _, p := range progs {
		l, err := link.Tracepoint("syscalls", p.name, p.prog, nil)
		if err != nil {
			t.Close()
			return nil, fmt.Errorf("attaching %s: %w", p.name, err)
		}
		t.links = append(t.links, l)
	}
	rd, err := ringbuf.NewReader(t.objs.Events)
	if err != nil {
		t.Close()
		return nil, fmt.Errorf("opening ring buffer: %w", err)
	}
	t.rd = rd
	ctx, t.cancel = context.WithCancel(ctx)
	t.wg.Add(2)
	go t.readLoop()
	go t.countersLoop(ctx)
	return t, nil
}

// Close detaches the programs and stops the reader.
func (t *Tracer) Close() {
	if t.cancel != nil {
		t.cancel()
	}
	if t.rd != nil {
		t.rd.Close()
	}
	for _, l := range t.links {
		l.Close()
	}
	t.wg.Wait()
	t.objs.Close()
}

func (t *Tracer) readLoop() {
	defer t.wg.Done()
	var rec ringbuf.Record
	for {
		// The kernel side does not wake us per event (BPF_RB_NO_WAKEUP),
		// so drain the buffer at least every pollInterval.
		t.rd.SetDeadline(time.Now().Add(pollInterval))
		for {
			err := t.rd.ReadInto(&rec)
			if err == nil {
				t.dispatch(rec.RawSample)
				continue
			}
			if errors.Is(err, os.ErrDeadlineExceeded) {
				break
			}
			if errors.Is(err, os.ErrClosed) {
				return
			}
			select {
			case t.Err <- err:
			default:
			}
			return
		}
	}
}

func (t *Tracer) dispatch(b []byte) {
	if len(b) < evHeader {
		return
	}
	ev := querycollect.Event{
		Type:       b[0],
		Cmd:        b[1],
		Status:     b[2],
		PID:        binary.LittleEndian.Uint32(b[4:]),
		FD:         binary.LittleEndian.Uint32(b[8:]),
		StmtID:     binary.LittleEndian.Uint32(b[12:]),
		DurationNs: binary.LittleEndian.Uint64(b[16:]),
		NumParams:  binary.LittleEndian.Uint16(b[24:]),
	}
	if n := int(binary.LittleEndian.Uint32(b[28:])); n > 0 && evHeader+n <= len(b) {
		ev.Payload = b[evHeader : evHeader+n]
	}
	k := bpfConnKey{ev.PID, ev.FD}
	switch ev.Type {
	case querycollect.EvConnNew:
		delete(t.ignore, k)
		if t.socks.excluded(ev.FD) {
			t.ignore[k] = struct{}{}
			_ = t.objs.Conns.Update(k, bpfConn{State: stExcluded}, cebpf.UpdateAny)
			return
		}
	case querycollect.EvConnClose:
		if _, ok := t.ignore[k]; ok {
			delete(t.ignore, k)
			return
		}
	default:
		if _, ok := t.ignore[k]; ok {
			return
		}
	}
	t.agg.Handle(ev)
}

func (t *Tracer) countersLoop(ctx context.Context) {
	defer t.wg.Done()
	tick := time.NewTicker(10 * time.Second)
	defer tick.Stop()
	var noFD uint64
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		t.agg.SetLostEvents(t.counter(cntDrops))
		if n := t.counter(cntTLSNoFD); n > noFD {
			t.opt.Logf("Query collection: %d TLS reads could not be matched to a socket", n-noFD)
			noFD = n
		}
	}
}

func (t *Tracer) counter(idx uint32) uint64 {
	var perCPU []uint64
	if err := t.objs.Counters.Lookup(idx, &perCPU); err != nil {
		return 0
	}
	var sum uint64
	for _, v := range perCPU {
		sum += v
	}
	return sum
}
