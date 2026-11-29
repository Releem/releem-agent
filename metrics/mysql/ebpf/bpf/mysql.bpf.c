// SPDX-License-Identifier: GPL-2.0-only
//
// Server-side MySQL classic protocol tracer for one mysqld process.
//
// It times every client command from the read of its first packet to the
// first write of the response, and forwards the payload of the commands the
// agent needs (handshake, PREPARE, EXECUTE, CLOSE, INIT_DB, the start of
// COM_QUERY). Connections are keyed by (tgid, fd) and created on first use,
// so TCP, unix sockets and connections opened before the agent started are
// all covered. Compressed connections are marked opaque.
//
// TLS: when mysqld uses a shared libssl, user space attaches uprobes to
// SSL_read/SSL_write and sets tls_enabled. The plaintext they see goes
// through the same parser; syscalls made inside OpenSSL (ciphertext) are only
// used to learn the fd of an SSL object. Without uprobes TLS connections are
// marked opaque.
//
// The approach follows coroot-node-agent (Apache-2.0): syscall tracepoints,
// split header/body reads of mysqld, first-response-write timing.

#include <linux/types.h>
#include <linux/bpf.h>
#include <bpf/bpf_helpers.h>

char LICENSE[] SEC("license") = "GPL";

// Tracepoint contexts, relocated against the running kernel's BTF (CO-RE).
struct trace_entry {
	unsigned short type;
	unsigned char flags;
	unsigned char preempt_count;
	int pid;
} __attribute__((preserve_access_index));

struct trace_event_raw_sys_enter {
	struct trace_entry ent;
	long id;
	unsigned long args[6];
} __attribute__((preserve_access_index));

struct trace_event_raw_sys_exit {
	struct trace_entry ent;
	long id;
	long ret;
} __attribute__((preserve_access_index));

// User-space ABI structures (stable on 64-bit Linux).
struct user_iovec {
	__u64 base;
	__u64 len;
};

struct user_msghdr_min {
	__u64 msg_name;
	__u32 msg_namelen;
	__u32 _pad;
	__u64 msg_iov;
	__u64 msg_iovlen;
};

#define PAYLOAD_MAX 16384
#define PAYLOAD_MASK (PAYLOAD_MAX - 1)
#define QUERY_PREFIX 512
#define EVENT_HDR 32

#define EV_REQUEST 1
#define EV_COMPLETE 2
#define EV_CLOSE 3
#define EV_HANDSHAKE 4
#define EV_NEW 5
#define EV_OPAQUE 6
#define EV_TLS 7

#define ST_NEW 0
#define ST_CLASSIC 1
#define ST_OPAQUE 2
#define ST_EXCLUDED 3

#define COM_QUIT 0x01
#define COM_INIT_DB 0x02
#define COM_QUERY 0x03
#define COM_FIELD_LIST 0x04
#define COM_STATISTICS 0x09
#define COM_PING 0x0e
#define COM_CHANGE_USER 0x11
#define COM_BINLOG_DUMP 0x12
#define COM_STMT_PREPARE 0x16
#define COM_STMT_EXECUTE 0x17
#define COM_STMT_SEND_LONG_DATA 0x18
#define COM_STMT_CLOSE 0x19
#define COM_STMT_RESET 0x1a
#define COM_SET_OPTION 0x1b
#define COM_STMT_FETCH 0x1c
#define COM_BINLOG_DUMP_GTID 0x1e
#define COM_RESET_CONNECTION 0x1f

#define CLIENT_COMPRESS 0x00000020
#define CLIENT_PROTOCOL_41 0x00000200
#define CLIENT_SSL 0x00000800
#define CLIENT_ZSTD 0x04000000

#define MAX_BAD_READS 16
#define WAKEUP_BYTES (4 << 20)

#define CNT_COMPLETIONS 0
#define CNT_DROPS 1
#define CNT_TLS_NOFD 2
#define CNT_MAX 4

struct conn_key {
	__u32 pid;
	__u32 fd;
};

struct conn {
	__u64 req_ts;
	__u64 partial_ts;
	__u32 partial_len;
	__u32 remaining;
	__u32 stmt_id;
	__u8 state;
	__u8 cmd;
	__u8 pending;
	__u8 partial;
	__u8 partial_seq;
	__u8 bad_reads;
	__u8 tls;
	__u8 _pad;
};

// Uprobe context: the user registers of the traced thread. Only the
// argument and return registers are read, so a prefix of the kernel layout
// is enough.
#if defined(__TARGET_ARCH_x86)
struct pt_regs {
	unsigned long r15, r14, r13, r12, bp, bx, r11, r10, r9, r8;
	unsigned long ax, cx, dx, si, di, orig_ax, ip, cs, flags, sp, ss;
};
#define ARG1(x) ((x)->di)
#define ARG2(x) ((x)->si)
#define ARG3(x) ((x)->dx)
#define ARG4(x) ((x)->cx)
#define RET(x) ((x)->ax)
#elif defined(__TARGET_ARCH_arm64)
struct pt_regs {
	unsigned long regs[31];
	unsigned long sp, pc, pstate;
};
#define ARG1(x) ((x)->regs[0])
#define ARG2(x) ((x)->regs[1])
#define ARG3(x) ((x)->regs[2])
#define ARG4(x) ((x)->regs[3])
#define RET(x) ((x)->regs[0])
#else
#error "unsupported target architecture"
#endif

#define CK_READ 1
#define CK_READ_EX 2
#define CK_PEEK 3

struct ssl_key {
	__u32 pid;
	__u32 _pad;
	__u64 ssl;
};

// An SSL_read/SSL_read_ex/SSL_peek call in progress on a thread.
struct ssl_call {
	__u64 ssl;
	__u64 buf;
	__u64 readbytes;
	__u32 fd;
	__u8 kind;
	__u8 has_fd;
	__u8 _pad[2];
};

#define RK_BUF 0
#define RK_IOVEC 1
#define RK_MSGHDR 2

struct read_args {
	__u64 buf;
	__u32 fd;
	__u32 kind;
};

struct event {
	__u8 type;
	__u8 cmd;
	__u8 status;
	__u8 flags;
	__u32 pid;
	__u32 fd;
	__u32 stmt_id;
	__u64 duration_ns;
	__u16 num_params;
	__u16 _pad;
	__u32 payload_len;
	__u8 payload[PAYLOAD_MAX];
};

struct {
	__uint(type, BPF_MAP_TYPE_HASH);
	__uint(max_entries, 16);
	__type(key, __u32);
	__type(value, __u8);
} target_pids SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_LRU_HASH);
	__uint(max_entries, 65536);
	__type(key, struct conn_key);
	__type(value, struct conn);
} conns SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_LRU_HASH);
	__uint(max_entries, 16384);
	__type(key, __u64);
	__type(value, struct read_args);
} active_reads SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
	__uint(max_entries, 1);
	__type(key, __u32);
	__type(value, struct event);
} scratch SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
	__uint(max_entries, CNT_MAX);
	__type(key, __u32);
	__type(value, __u64);
} counters SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_RINGBUF);
	__uint(max_entries, 1 << 24);
} events SEC(".maps");

// SSL object -> socket fd, learned from SSL_set_fd or from a syscall made
// inside SSL_read.
struct {
	__uint(type, BPF_MAP_TYPE_LRU_HASH);
	__uint(max_entries, 65536);
	__type(key, struct ssl_key);
	__type(value, __u32);
} ssl_fds SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_LRU_HASH);
	__uint(max_entries, 16384);
	__type(key, __u64);
	__type(value, struct ssl_call);
} ssl_calls SEC(".maps");

// Set by user space after the libssl uprobes are attached.
volatile __u8 tls_enabled = 0;

// Force the event type into BTF for bpf2go.
const struct event *unused_event __attribute__((unused));

static __always_inline int is_target(__u32 tgid)
{
	return bpf_map_lookup_elem(&target_pids, &tgid) != 0;
}

static __always_inline void count(__u32 idx)
{
	__u64 *v = bpf_map_lookup_elem(&counters, &idx);
	if (v)
		__sync_fetch_and_add(v, 1);
}

// emit sends an event with up to n payload bytes copied from user memory.
static __always_inline void emit(struct conn_key *k, __u8 type, __u8 cmd, __u8 status, __u32 stmt_id,
				 __u64 duration, __u16 num_params, const void *src, __u32 n)
{
	__u32 zero = 0;
	struct event *e = bpf_map_lookup_elem(&scratch, &zero);
	if (!e)
		return;
	e->type = type;
	e->cmd = cmd;
	e->status = status;
	e->flags = 0;
	e->pid = k->pid;
	e->fd = k->fd;
	e->stmt_id = stmt_id;
	e->duration_ns = duration;
	e->num_params = num_params;
	e->_pad = 0;
	e->payload_len = 0;
	if (src && n) {
		if (n > PAYLOAD_MAX - 1)
			n = PAYLOAD_MAX - 1;
		n &= PAYLOAD_MASK;
		if (bpf_probe_read_user(e->payload, n, src) == 0)
			e->payload_len = n;
		else
			n = 0;
	} else {
		n = 0;
	}
	__u64 size = EVENT_HDR + (__u64)n;
	if (size > sizeof(*e))
		size = sizeof(*e);
	// Do not wake the reader for every event; it drains the buffer on a
	// short timer. Wake it only when the buffer starts to fill up.
	__u64 flags = BPF_RB_NO_WAKEUP;
	if (bpf_ringbuf_query(&events, BPF_RB_AVAIL_DATA) > WAKEUP_BYTES)
		flags = BPF_RB_FORCE_WAKEUP;
	if (bpf_ringbuf_output(&events, e, size, flags) != 0 && type == EV_COMPLETE)
		count(CNT_DROPS);
}

static __always_inline int valid_cmd(__u8 cmd)
{
	switch (cmd) {
	case COM_QUIT:
	case COM_INIT_DB:
	case COM_QUERY:
	case COM_FIELD_LIST:
	case COM_STATISTICS:
	case COM_PING:
	case COM_CHANGE_USER:
	case COM_BINLOG_DUMP:
	case COM_STMT_PREPARE:
	case COM_STMT_EXECUTE:
	case COM_STMT_SEND_LONG_DATA:
	case COM_STMT_CLOSE:
	case COM_STMT_RESET:
	case COM_SET_OPTION:
	case COM_STMT_FETCH:
	case COM_BINLOG_DUMP_GTID:
	case COM_RESET_CONNECTION:
		return 1;
	}
	return 0;
}

static __always_inline void mark_opaque(struct conn *c, struct conn_key *k)
{
	if (c->state != ST_OPAQUE) {
		c->state = ST_OPAQUE;
		c->pending = 0;
		emit(k, EV_OPAQUE, 0, 0, 0, 0, 0, 0, 0);
	}
}

// set_tls switches a connection to the uprobe path: from now on its
// syscalls carry ciphertext and are ignored.
static __always_inline void set_tls(struct conn *c, struct conn_key *k)
{
	if (c->tls)
		return;
	c->tls = 1;
	c->partial = 0;
	c->remaining = 0;
	c->pending = 0;
	emit(k, EV_TLS, 0, 0, 0, 0, 0, 0, 0);
}

static __always_inline void bad_read(struct conn *c, struct conn_key *k)
{
	if (c->state == ST_NEW && ++c->bad_reads >= MAX_BAD_READS)
		mark_opaque(c, k);
}

// handle_request processes one client packet: body points at the payload
// (after the 4-byte header), avail bytes of it are in the buffer.
static __always_inline void handle_request(struct conn *c, struct conn_key *k, const __u8 *body, __u32 avail,
					   __u32 total, __u8 seq, __u64 ts)
{
	if (avail == 0)
		return;
	if (c->state == ST_NEW && (seq == 1 || (seq == 2 && c->tls))) {
		// Handshake response (the server greeting had sequence 0). After a
		// TLS upgrade (SSLRequest was sequence 1) it arrives with sequence 2.
		__u32 caps = 0;
		if (avail < 4 || bpf_probe_read_user(&caps, sizeof(caps), body) != 0)
			return;
		if (!(caps & CLIENT_PROTOCOL_41)) {
			bad_read(c, k);
			return;
		}
		if (caps & (CLIENT_COMPRESS | CLIENT_ZSTD)) {
			mark_opaque(c, k);
			return;
		}
		if ((caps & CLIENT_SSL) && !c->tls) {
			// SSLRequest (32 bytes): the rest of the session is TLS.
			if (tls_enabled && seq == 1 && total == 32)
				set_tls(c, k);
			else
				mark_opaque(c, k);
			return;
		}
		c->state = ST_CLASSIC;
		c->bad_reads = 0;
		emit(k, EV_HANDSHAKE, 0, 0, 0, 0, 0, body, avail);
		return;
	}
	if (seq != 0) {
		// Authentication continuation packets and garbage.
		bad_read(c, k);
		return;
	}
	__u8 cmd = 0;
	if (bpf_probe_read_user(&cmd, 1, body) != 0)
		return;
	if (!valid_cmd(cmd)) {
		bad_read(c, k);
		return;
	}
	c->state = ST_CLASSIC;
	c->bad_reads = 0;

	__u32 stmt_id = 0;
	if (avail >= 5 && (cmd == COM_STMT_EXECUTE || cmd == COM_STMT_CLOSE || cmd == COM_STMT_RESET ||
			   cmd == COM_STMT_SEND_LONG_DATA || cmd == COM_STMT_FETCH))
		bpf_probe_read_user(&stmt_id, sizeof(stmt_id), body + 1);

	switch (cmd) {
	case COM_STMT_CLOSE:
	case COM_QUIT:
		// No response follows.
		c->pending = 0;
		emit(k, EV_REQUEST, cmd, 0, stmt_id, 0, 0, body, avail < 8 ? avail : 8);
		return;
	case COM_STMT_SEND_LONG_DATA:
		c->pending = 0;
		emit(k, EV_REQUEST, cmd, 0, stmt_id, 0, 0, body, avail < 8 ? avail : 8);
		return;
	}

	c->req_ts = ts;
	c->cmd = cmd;
	c->pending = 1;
	c->stmt_id = stmt_id;

	switch (cmd) {
	case COM_QUERY:
		emit(k, EV_REQUEST, cmd, 0, 0, 0, 0, body, avail < QUERY_PREFIX ? avail : QUERY_PREFIX);
		break;
	case COM_INIT_DB:
	case COM_STMT_PREPARE:
	case COM_STMT_EXECUTE:
	case COM_CHANGE_USER:
	case COM_RESET_CONNECTION:
		emit(k, EV_REQUEST, cmd, 0, stmt_id, 0, 0, body, avail);
		break;
	}
}

static __always_inline struct conn *get_conn(struct conn_key *k)
{
	struct conn *c = bpf_map_lookup_elem(&conns, k);
	if (c)
		return c;
	struct conn fresh = {};
	bpf_map_update_elem(&conns, k, &fresh, BPF_NOEXIST);
	c = bpf_map_lookup_elem(&conns, k);
	if (c)
		emit(k, EV_NEW, 0, 0, 0, 0, 0, 0, 0);
	return c;
}

static __always_inline void handle_read(__u32 tgid, __u32 fd, const __u8 *buf, __u32 n, __u8 from_tls)
{
	struct conn_key k = {.pid = tgid, .fd = fd};
	struct conn *c = get_conn(&k);
	if (!c || c->state == ST_OPAQUE || c->state == ST_EXCLUDED || c->tls != from_tls)
		return;
	__u64 now = bpf_ktime_get_ns();

	if (c->remaining) {
		// Rest of a packet body that did not fit into the previous read.
		if (n >= c->remaining)
			c->remaining = 0;
		else
			c->remaining -= n;
		return;
	}
	if (c->partial) {
		// Body of a packet whose 4-byte header was read separately.
		__u32 total = c->partial_len;
		c->partial = 0;
		__u32 avail = n < total ? n : total;
		if (n < total)
			c->remaining = total - n;
		handle_request(c, &k, buf, avail, total, c->partial_seq, c->partial_ts);
		return;
	}
	if (n < 4)
		return;
	__u8 hdr[4] = {};
	if (bpf_probe_read_user(hdr, sizeof(hdr), buf) != 0)
		return;
	__u32 len = hdr[0] | (hdr[1] << 8) | (hdr[2] << 16);
	__u8 seq = hdr[3];
	if (len == 0) {
		bad_read(c, &k);
		return;
	}
	if (n == 4) {
		c->partial = 1;
		c->partial_len = len;
		c->partial_ts = now;
		c->partial_seq = seq;
		return;
	}
	__u32 avail = n - 4;
	if (avail > len)
		avail = len;
	else if (avail < len)
		c->remaining = len - avail;
	handle_request(c, &k, buf + 4, avail, len, seq, now);
}

static __always_inline void handle_write(__u32 tgid, __u32 fd, const __u8 *buf, __u64 n, __u8 from_tls)
{
	struct conn_key k = {.pid = tgid, .fd = fd};
	struct conn *c = bpf_map_lookup_elem(&conns, &k);
	if (!c || !c->pending || c->tls != from_tls || n < 5)
		return;
	__u8 resp[13] = {};
	__u32 want = n < sizeof(resp) ? n : sizeof(resp);
	if (want < 5)
		return;
	if (bpf_probe_read_user(resp, want & 15, buf) != 0)
		return;
	c->pending = 0;
	__u64 dur = bpf_ktime_get_ns() - c->req_ts;
	__u8 status = resp[4] == 0xff ? 1 : 0;
	__u32 stmt_id = c->stmt_id;
	__u16 num_params = 0;
	if (c->cmd == COM_STMT_PREPARE && resp[4] == 0x00 && want >= 13) {
		stmt_id = resp[5] | (resp[6] << 8) | (resp[7] << 16) | ((__u32)resp[8] << 24);
		num_params = resp[11] | (resp[12] << 8);
	}
	count(CNT_COMPLETIONS);
	emit(&k, EV_COMPLETE, c->cmd, status, stmt_id, dur, num_params, 0, 0);
}

static __always_inline const __u8 *first_iov(__u64 iov_ptr, __u64 *len)
{
	struct user_iovec iov = {};
	if (bpf_probe_read_user(&iov, sizeof(iov), (void *)iov_ptr) != 0)
		return 0;
	*len = iov.len;
	return (const __u8 *)iov.base;
}

// mark_tls flags the connection on (tgid, fd) as TLS.
static __always_inline void mark_tls(__u32 tgid, __u32 fd)
{
	struct conn_key k = {.pid = tgid, .fd = fd};
	struct conn *c = get_conn(&k);
	if (c && c->state != ST_EXCLUDED)
		set_tls(c, &k);
}

// in_ssl handles a syscall made inside SSL_read/SSL_peek: it records the fd
// of the SSL object and tells the caller to skip the (encrypted) data.
static __always_inline int in_ssl(__u64 id, __u32 fd)
{
	if (!tls_enabled)
		return 0;
	struct ssl_call *sc = bpf_map_lookup_elem(&ssl_calls, &id);
	if (!sc)
		return 0;
	sc->fd = fd;
	sc->has_fd = 1;
	struct ssl_key sk = {.pid = id >> 32, .ssl = sc->ssl};
	bpf_map_update_elem(&ssl_fds, &sk, &fd, BPF_ANY);
	mark_tls(id >> 32, fd);
	return 1;
}

static __always_inline int save_read(struct trace_event_raw_sys_enter *ctx, __u32 kind)
{
	__u64 id = bpf_get_current_pid_tgid();
	if (!is_target(id >> 32))
		return 0;
	// Read the context once: the verifier rejects ctx pointer arithmetic
	// the compiler may emit for repeated accesses.
	__u32 fd = (__u32)ctx->args[0];
	__u64 bufp = ctx->args[1];
	if (in_ssl(id, fd))
		return 0;
	struct read_args a = {.buf = bufp, .fd = fd, .kind = kind};
	bpf_map_update_elem(&active_reads, &id, &a, BPF_ANY);
	return 0;
}

static __always_inline int finish_read(struct trace_event_raw_sys_exit *ctx)
{
	__u64 id = bpf_get_current_pid_tgid();
	struct read_args *a = bpf_map_lookup_elem(&active_reads, &id);
	if (!a)
		return 0;
	struct read_args args = *a;
	bpf_map_delete_elem(&active_reads, &id);
	long ret = ctx->ret;
	if (ret <= 0)
		return 0;
	const __u8 *buf = (const __u8 *)args.buf;
	if (args.kind != RK_BUF) {
		__u64 iov_ptr = args.buf;
		if (args.kind == RK_MSGHDR) {
			struct user_msghdr_min m = {};
			if (bpf_probe_read_user(&m, sizeof(m), (void *)args.buf) != 0)
				return 0;
			iov_ptr = m.msg_iov;
		}
		__u64 len = 0;
		buf = first_iov(iov_ptr, &len);
		if (!buf)
			return 0;
		if ((__u64)ret > len)
			ret = len;
	}
	handle_read(id >> 32, args.fd, buf, (__u32)ret, 0);
	return 0;
}

static __always_inline int do_write(struct trace_event_raw_sys_enter *ctx, __u32 kind)
{
	__u64 id = bpf_get_current_pid_tgid();
	if (!is_target(id >> 32))
		return 0;
	__u32 fd = (__u32)ctx->args[0];
	__u64 arg1 = ctx->args[1];
	__u64 n = ctx->args[2];
	if (in_ssl(id, fd))
		return 0;
	const __u8 *buf = (const __u8 *)arg1;
	if (kind != RK_BUF) {
		__u64 iov_ptr = arg1;
		if (kind == RK_MSGHDR) {
			struct user_msghdr_min m = {};
			if (bpf_probe_read_user(&m, sizeof(m), (void *)arg1) != 0)
				return 0;
			iov_ptr = m.msg_iov;
		}
		buf = first_iov(iov_ptr, &n);
		if (!buf)
			return 0;
	}
	handle_write(id >> 32, fd, buf, n, 0);
	return 0;
}

SEC("tracepoint/syscalls/sys_enter_read")
int enter_read(struct trace_event_raw_sys_enter *ctx) { return save_read(ctx, RK_BUF); }

SEC("tracepoint/syscalls/sys_enter_recvfrom")
int enter_recvfrom(struct trace_event_raw_sys_enter *ctx) { return save_read(ctx, RK_BUF); }

SEC("tracepoint/syscalls/sys_enter_readv")
int enter_readv(struct trace_event_raw_sys_enter *ctx) { return save_read(ctx, RK_IOVEC); }

SEC("tracepoint/syscalls/sys_enter_recvmsg")
int enter_recvmsg(struct trace_event_raw_sys_enter *ctx) { return save_read(ctx, RK_MSGHDR); }

SEC("tracepoint/syscalls/sys_exit_read")
int exit_read(struct trace_event_raw_sys_exit *ctx) { return finish_read(ctx); }

SEC("tracepoint/syscalls/sys_exit_recvfrom")
int exit_recvfrom(struct trace_event_raw_sys_exit *ctx) { return finish_read(ctx); }

SEC("tracepoint/syscalls/sys_exit_readv")
int exit_readv(struct trace_event_raw_sys_exit *ctx) { return finish_read(ctx); }

SEC("tracepoint/syscalls/sys_exit_recvmsg")
int exit_recvmsg(struct trace_event_raw_sys_exit *ctx) { return finish_read(ctx); }

SEC("tracepoint/syscalls/sys_enter_write")
int enter_write(struct trace_event_raw_sys_enter *ctx) { return do_write(ctx, RK_BUF); }

SEC("tracepoint/syscalls/sys_enter_sendto")
int enter_sendto(struct trace_event_raw_sys_enter *ctx) { return do_write(ctx, RK_BUF); }

SEC("tracepoint/syscalls/sys_enter_writev")
int enter_writev(struct trace_event_raw_sys_enter *ctx) { return do_write(ctx, RK_IOVEC); }

SEC("tracepoint/syscalls/sys_enter_sendmsg")
int enter_sendmsg(struct trace_event_raw_sys_enter *ctx) { return do_write(ctx, RK_MSGHDR); }

static __always_inline int new_conn(struct trace_event_raw_sys_exit *ctx)
{
	__u64 id = bpf_get_current_pid_tgid();
	if (!is_target(id >> 32) || ctx->ret < 0)
		return 0;
	struct conn_key k = {.pid = id >> 32, .fd = (__u32)ctx->ret};
	struct conn fresh = {};
	bpf_map_update_elem(&conns, &k, &fresh, BPF_ANY);
	emit(&k, EV_NEW, 0, 0, 0, 0, 0, 0, 0);
	return 0;
}

SEC("tracepoint/syscalls/sys_exit_accept")
int exit_accept(struct trace_event_raw_sys_exit *ctx) { return new_conn(ctx); }

SEC("tracepoint/syscalls/sys_exit_accept4")
int exit_accept4(struct trace_event_raw_sys_exit *ctx) { return new_conn(ctx); }

SEC("tracepoint/syscalls/sys_enter_close")
int enter_close(struct trace_event_raw_sys_enter *ctx)
{
	__u64 id = bpf_get_current_pid_tgid();
	if (!is_target(id >> 32))
		return 0;
	struct conn_key k = {.pid = id >> 32, .fd = (__u32)ctx->args[0]};
	if (bpf_map_lookup_elem(&conns, &k)) {
		bpf_map_delete_elem(&conns, &k);
		emit(&k, EV_CLOSE, 0, 0, 0, 0, 0, 0, 0);
	}
	return 0;
}

// ---- OpenSSL uprobes (libssl of the traced mysqld only) ----

static __always_inline int ssl_read_enter(struct pt_regs *ctx, __u8 kind)
{
	if (!tls_enabled)
		return 0;
	__u64 id = bpf_get_current_pid_tgid();
	if (!is_target(id >> 32))
		return 0;
	struct ssl_call sc = {.ssl = ARG1(ctx), .buf = ARG2(ctx), .kind = kind};
	if (kind == CK_READ_EX)
		sc.readbytes = ARG4(ctx);
	struct ssl_key sk = {.pid = id >> 32, .ssl = sc.ssl};
	__u32 *fd = bpf_map_lookup_elem(&ssl_fds, &sk);
	if (fd) {
		sc.fd = *fd;
		sc.has_fd = 1;
	}
	bpf_map_update_elem(&ssl_calls, &id, &sc, BPF_ANY);
	return 0;
}

static __always_inline int ssl_read_exit(struct pt_regs *ctx)
{
	__u64 id = bpf_get_current_pid_tgid();
	struct ssl_call *p = bpf_map_lookup_elem(&ssl_calls, &id);
	if (!p)
		return 0;
	struct ssl_call sc = *p;
	bpf_map_delete_elem(&ssl_calls, &id);
	if (sc.kind == CK_PEEK)
		return 0;
	int ret = (int)RET(ctx);
	__u64 n = 0;
	if (sc.kind == CK_READ_EX) {
		if (ret != 1 || !sc.readbytes)
			return 0;
		if (bpf_probe_read_user(&n, sizeof(n), (void *)sc.readbytes) != 0)
			return 0;
	} else {
		if (ret <= 0)
			return 0;
		n = (__u64)ret;
	}
	if (n == 0)
		return 0;
	if (!sc.has_fd) {
		struct ssl_key sk = {.pid = id >> 32, .ssl = sc.ssl};
		__u32 *fd = bpf_map_lookup_elem(&ssl_fds, &sk);
		if (!fd) {
			count(CNT_TLS_NOFD);
			return 0;
		}
		sc.fd = *fd;
	}
	if (n > 0xffffffff)
		n = 0xffffffff;
	mark_tls(id >> 32, sc.fd);
	handle_read(id >> 32, sc.fd, (const __u8 *)sc.buf, (__u32)n, 1);
	return 0;
}

static __always_inline int ssl_write_enter(struct pt_regs *ctx, __u8 ex)
{
	if (!tls_enabled)
		return 0;
	__u64 id = bpf_get_current_pid_tgid();
	if (!is_target(id >> 32))
		return 0;
	struct ssl_key sk = {.pid = id >> 32, .ssl = ARG1(ctx)};
	__u32 *fd = bpf_map_lookup_elem(&ssl_fds, &sk);
	if (!fd)
		return 0;
	__u64 n = ARG3(ctx);
	if (!ex) {
		int num = (int)n;
		if (num <= 0)
			return 0;
		n = (__u64)num;
	}
	handle_write(id >> 32, *fd, (const __u8 *)ARG2(ctx), n, 1);
	return 0;
}

SEC("uprobe/SSL_read")
int uprobe_ssl_read(struct pt_regs *ctx) { return ssl_read_enter(ctx, CK_READ); }

SEC("uprobe/SSL_read_ex")
int uprobe_ssl_read_ex(struct pt_regs *ctx) { return ssl_read_enter(ctx, CK_READ_EX); }

SEC("uprobe/SSL_peek")
int uprobe_ssl_peek(struct pt_regs *ctx) { return ssl_read_enter(ctx, CK_PEEK); }

SEC("uretprobe/SSL_read")
int uretprobe_ssl_read(struct pt_regs *ctx) { return ssl_read_exit(ctx); }

SEC("uprobe/SSL_write")
int uprobe_ssl_write(struct pt_regs *ctx) { return ssl_write_enter(ctx, 0); }

SEC("uprobe/SSL_write_ex")
int uprobe_ssl_write_ex(struct pt_regs *ctx) { return ssl_write_enter(ctx, 1); }

SEC("uprobe/SSL_set_fd")
int uprobe_ssl_set_fd(struct pt_regs *ctx)
{
	if (!tls_enabled)
		return 0;
	__u64 id = bpf_get_current_pid_tgid();
	if (!is_target(id >> 32))
		return 0;
	int fd = (int)ARG2(ctx);
	if (fd < 0)
		return 0;
	struct ssl_key sk = {.pid = id >> 32, .ssl = ARG1(ctx)};
	__u32 v = (__u32)fd;
	bpf_map_update_elem(&ssl_fds, &sk, &v, BPF_ANY);
	mark_tls(id >> 32, v);
	return 0;
}

SEC("uprobe/SSL_free")
int uprobe_ssl_free(struct pt_regs *ctx)
{
	__u64 id = bpf_get_current_pid_tgid();
	if (!is_target(id >> 32))
		return 0;
	struct ssl_key sk = {.pid = id >> 32, .ssl = ARG1(ctx)};
	bpf_map_delete_elem(&ssl_fds, &sk);
	return 0;
}
