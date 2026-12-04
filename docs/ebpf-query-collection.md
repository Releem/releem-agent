# eBPF query collection (stage 1)

The agent can time every statement and collect binary-protocol prepared
statements with eBPF on the database host. performance_schema keeps working
as before; eBPF adds what it cannot see:

- `COM_STMT_EXECUTE` (binary prepared statements) is missing from
  `events_statements_summary_by_digest` on MySQL <= 9.5, 8.0, 8.4 and MariaDB;
- a latency histogram of all executions, also where
  `events_statements_histogram_global` does not exist (MariaDB, MySQL 5.7).

## Enabling

```hcl
# releem.conf
ebpf_query_collection=true
```

eBPF starts only when all of these hold; otherwise the agent logs the reason
and uses performance_schema:

- Linux on amd64 or arm64, kernel 5.8+ with BTF (`/sys/kernel/btf/vmlinux`);
- the agent runs as root (or with `CAP_BPF` + `CAP_PERFMON`);
- `instance_type=local` and `mysql_host` is local (127.0.0.1, localhost, a
  unix socket path or a local address);
- MySQL/Percona 5.7+ or MariaDB 10.4+, and a local `mysqld`/`mariadbd` process,
  on the host or in a container (see [MySQL in containers](#mysql-in-containers)).

Log lines start with `Query collection:`.

## What is collected

| | eBPF mode | performance_schema mode |
|---|---|---|
| Latency histogram of all statements (`DB.Metrics.QueriesHistogram`, every minute) | every `COM_QUERY` and `COM_STMT_EXECUTE`, from the first request read to the first response write | `events_statements_histogram_global` (MySQL 8.0+) |
| Prepared statements in `DB.Queries` (every minute: calls, avg, sum) | per digest, from eBPF | — |
| Prepared statements in `DB.Queries` (hourly: all columns) | calls/time/first/last seen from eBPF, cumulative errors observed by eBPF, slowest execution of the hour with its parameters as `query_text` | — |
| Regular statements | performance_schema, unchanged | performance_schema, unchanged |

Prepared rows use `query_id = "prepared_" + 16 hex digits` (FNV-1a 64 of the
schema and the normalized text) in both modes, plus `prepared_other` (digest
table full, 5000 entries) and `prepared_unknown` (statements whose text could
not be resolved). Counters are cumulative since the agent started, like
performance_schema counters, so the platform computes deltas for any interval
(1, 10, 60 minutes). Hourly rows carry the digest text (`query`) every time,
like performance_schema rows.

Because eBPF counters restart with the agent while MySQL keeps running, every
prepared row (per-minute and hourly) carries `FIRST_SEEN`, the unix time its
counters started, and `DB.Metrics.Status.timestamp` is the collection time
(`UNIX_TIMESTAMP()` on the server). The platform uses the pair to compute the
rate over the real interval after an agent restart instead of treating the
lower counter as a decrease.

Histogram buckets use the performance_schema grid (`grid: "pfs450"`): bucket 0
is [0, 10 us), bucket i starts at 10 us x 10^((i-1)/50). Counts are
cumulative and sparse (`{"bucket": count}`), so histograms from eBPF and from
`events_statements_histogram_global` can be merged by adding counts.

In eBPF mode, `lost_events` counts completion events dropped by the ring
buffer. `lost_request_events` counts dropped request events, which can leave
an execution without the request data needed for attribution. Both counts
are cumulative since the tracer started.

The eBPF compatibility workflow boots Linux 5.10, 6.1 and 6.12 on amd64
and loads the embedded tracer before testing MySQL packet framing. To run
the same check locally with QEMU, static BusyBox and cpio installed, use
`bash tests/ebpf-trace/run-qemu.sh /path/to/vmlinuz 6.1`, with the expected
major and minor version of the supplied kernel.

Without eBPF, binary prepared statements are not reported on MySQL <= 9.5
and MariaDB: `prepared_statements_instances` only shows statements that are
still allocated, and its counters drop when they are closed. On MySQL 9.6+,
where they also appear in the digest table as `EXECUTE <query>`, those digest
rows are sent as usual without eBPF and dropped while eBPF runs.

## How it works

- `metrics/mysql/ebpf/bpf/mysql.bpf.c`: syscall tracepoints
  (`read/recvfrom/readv/recvmsg`, `write/sendto/writev/sendmsg`, `accept`,
  `close`) filtered by the mysqld pid. Connections are keyed by (pid, fd) and
  created on first use, so TCP, unix sockets and connections opened before the
  agent started are covered. Compressed connections are counted as opaque and
  not parsed. X Protocol and Group Replication sockets are skipped.
- `metrics/mysql/ebpf/protocol`: MySQL protocol parsing (handshake,
  `COM_STMT_EXECUTE` parameters of all types, query attributes).
- `metrics/mysql/digest`: one-pass, allocation-free normalizer (about 0.8 us
  per statement), shared with future regular-query collection.
- A connection that closes before the agent has classified its socket (a
  client that connects, runs a few statements and quits) is still parsed.
- `metrics/mysql/querycollect`: per-connection state, digest table,
  histograms, payload rows. Digest identity uses the database at PREPARE.
  Incomplete templates can be recovered from performance_schema. If PREPARE
  was missed, the agent recovers the template and uses the connection's
  current database from performance_schema. This can differ from the
  prepare-time database if the application switched databases. Executions
  whose text or database cannot be recovered go to `prepared_unknown`.

## TLS connections

TLS connections are not parsed by default: they are counted in
`opaque_connections`. To parse them, add a separate flag:

```hcl
# releem.conf
ebpf_query_collection=true
ebpf_tls=true
```

It is off by default because it adds CPU time inside mysqld to every
statement over TLS (see [Cost](#cost-of-ebpf_tls)). Turn it on after checking
the cost on the host's workload.

When mysqld uses a shared OpenSSL library (`libssl.so*` in
`/proc/<pid>/maps`: distribution packages, MySQL Community/Percona packages, or
the `lib/private` libraries of a generic tarball), the agent attaches uprobes
to `SSL_read`, `SSL_write` (and `SSL_read_ex`, `SSL_write_ex`, `SSL_peek`,
`SSL_set_fd`, `SSL_free` when present) of that library, for the mysqld process
only. The plaintext goes through the same parser, so TLS connections give the
same data as plain ones, including connections opened before the agent
started. No OpenSSL structure offsets are used: OpenSSL 1.0.2, 1.1.x and 3.x
work the same way.

- A library replaced on disk after mysqld started (`libssl.so.3 (deleted)`
  after a security update) is attached through `/proc/<pid>/map_files`.
- The library is opened through `/proc/<pid>/root`, so mysqld in a container
  works too.
- `tls_connections` in `QueriesHistogram` is the number of open TLS
  connections being parsed.
- Statically linked OpenSSL, wolfSSL and BoringSSL are not supported: TLS
  connections are then counted in `opaque_connections` and the log says why.

The log shows one of:

```
Query collection: TLS connections are parsed through /usr/lib/x86_64-linux-gnu/libssl.so.3
Query collection: TLS connections are not parsed (ebpf_tls is off)
Query collection: TLS connections are not parsed (<reason>)
```

### Cost of `ebpf_tls`

The syscall tracepoints used for plain connections are cheap: the thread is
already in the kernel when they run. Uprobes are much more expensive, and the
cost is paid by the mysqld thread that runs the statement, not by the agent.

**Why.** A uprobe replaces the first instruction of the function with a
breakpoint. Each call then traps into the kernel, runs the BPF program,
executes the replaced instruction out of line (one more trap to single-step
it, unless the kernel can emulate it) and returns to user space. A uretprobe
also swaps the return address, so the return traps once more (cheaper since
kernel 6.11 on x86-64, which uses the `uretprobe` syscall). The BPF program
itself is a small part of this: almost all of the time is the kernel
entries and exits. CPUs affected by Meltdown (Intel before Cascade Lake)
run with KPTI, which makes every kernel entry more expensive, and in a VM
the traps cost more again.

**Hits per statement.** One `COM_QUERY` or `COM_STMT_EXECUTE` with a small
result costs 3-4 uprobe hits:

| Call | Why | Probes |
|---|---|---|
| `SSL_read` of the 4-byte packet header | mysqld reads the header first | entry + return |
| `SSL_read` that returns `WANT_READ` | often: mysqld reads before the next request has arrived, then waits in `poll` and reads again | entry + return |
| `SSL_read` of the packet body | | entry + return |
| `SSL_write` of the response | one call while the result fits in the network buffer | entry |

More hits come from results larger than `net_buffer_length` (one
`SSL_write` per flushed buffer) and requests larger than the read buffer.
Connection setup adds a few hits once per connection (`SSL_set_fd`, reading
the handshake response, writing the auth result).

**Measured** with MySQL 8.4, OpenSSL 3.5, `tests/ebpf-load` (short binary
prepared point selects, the worst case: the statement itself is cheap):

| Host | Per hit | Added mysqld CPU per statement | mysqld CPU per statement | Throughput |
|---|---|---|---|---|
| bare metal, Ryzen 7 8845HS, kernel 7.0, mysqld in Docker | ~6 us | ~25 us | 136 -> 163 us (+18%) | not measured |
| KVM guest, 2 vCPU Haswell, kernel 6.12 | ~18 us | ~60 us | 320 -> 387 us (+20%) | -12% (CPU-bound) |

On the KVM host the counts matched `Com_stmt_execute` exactly, and the
tracer itself used about 1% of a core and 65 MB RSS.

Attaching the write probe inside `SSL_write` (after the first instruction,
to avoid the single-step) gave no measurable gain for the full probe set,
so the plain entry probes are used.

**Estimating it for a host.** The added cost is per TLS statement, not per
byte or per row:

- added CPU = TLS statements per second x 25-60 us. For example 5,000
  TLS statements/s is 0.12-0.3 of a core, 20,000/s is 0.5-1.2 cores.
- relative cost = 25-60 us / mysqld CPU per statement. It is about 20% for
  sub-millisecond point selects and under 2-5% for statements that use a
  millisecond of CPU or more.
- each TLS statement's response is delayed by the same 25-60 us.
- throughput drops only when mysqld is CPU-bound, by about the relative
  cost.

**What does not pay.** Plain TCP and unix socket connections, and every
other process on the host: the uprobes are attached for the mysqld pid
only, so the breakpoints are not installed in other processes that use the
same libssl.

## MySQL in containers

The agent runs on the host; `mysqld` or `mariadbd` runs in a container
(Docker, Podman, a Kubernetes pod on the same node). Configure the agent with
the published port, as for any local server:

```hcl
# releem.conf
instance_type="local"
mysql_host="127.0.0.1"
mysql_port="33063"   # docker run -p 33063:3306 ...
ebpf_query_collection=true
```

**Which process is traced.** A host can run several servers: a host
`mysqld` and containers that all listen on 3306 inside their own network
namespaces, with docker-proxy holding the published ports on the host. The
port from the configuration does not identify the process, so the agent
uses its own connection instead: it asks the server for the client port of
that connection (`information_schema.PROCESSLIST.HOST` of
`CONNECTION_ID()`) and looks for the process whose sockets
(`/proc/<pid>/net/tcp`) hold the server side of it. This works behind
docker-proxy and with any number of containers (checked), and by the same
logic with iptables port forwarding and host networking (not checked).

When the server is not a local process at all, for example a proxy on
localhost in front of a remote server, no local process owns the
connection and eBPF is not used:

```
Query collection: eBPF is not available (the server the agent is connected to is not a local mysqld/mariadbd process (...)); using performance_schema
```

For a Unix socket the agent checks the peer PID with `SO_PEERCRED`.
A proxy or an unverified TCP connection causes fallback to performance_schema,
including when only one local mysqld is running.

**TLS.** The container's `libssl` is opened through `/proc/<pid>/root`, so
the OpenSSL of the image is used whatever the host has. Images with OpenSSL
1.0.2 (MySQL 5.7), 1.1 and 3 work.

**What the host needs** is the same as without containers: kernel BTF and
the agent running as root (or with `CAP_BPF` + `CAP_PERFMON`). Nothing is
installed in the container.

**The agent in a container** (instead of on the host) is not tested. It
would need the host PID namespace (`--pid=host`), `CAP_BPF`, `CAP_PERFMON`
and `CAP_SYS_RESOURCE` (or `--privileged`), and `/sys/kernel/btf` and
`/sys/kernel/tracing` from the host.

Checked on Ubuntu 24.04 (kernel 6.8) with Docker and docker-proxy: a host
MySQL 8.0.46 and containers with MySQL 5.7.44, MariaDB 11.8.6 and MariaDB
12.3.2 on one host. Every server was found by its connection, and counts
over TCP and TLS, through the published port and from clients inside the
container (TCP and the unix socket), matched what was executed.

## Database privileges

`SELECT` on `performance_schema.socket_instances`, `threads`,
`prepared_statements_instances`, `events_statements_histogram_global` and
`events_statements_summary_global_by_event_name` (a global `SELECT` covers
them).

## Rebuilding the eBPF object

The generated `mysql_{x86,arm64}_bpfel.{go,o}` are committed (one object per
architecture, because uprobes read architecture-specific registers), so `build.sh`
needs nothing extra. After changing `bpf/mysql.bpf.c`:

```sh
make -C metrics/mysql/ebpf generate   # runs clang + bpf2go in Docker
```

## Test tools

- `tests/ebpf-load`: load generator with real binary prepared statements over
  TCP or a unix socket; `-hold` prepares statements before executing them.
- `tests/ebpf-trace`: runs the collector alone and prints what it aggregates.

## Limitations (stage 1)

- Compressed connections, TLS connections without `ebpf_tls=true`, and TLS
  with a static or non-OpenSSL library are not parsed (counted as opaque).
- The agent checks which mysqld serves its connection before each metrics
  collection. After a database restart or container recreation it attaches
  to the new process and starts a fresh set of eBPF counters. While the
  process cannot be verified or attached, it collects from performance_schema
  and retries at the next collection.
- Time is measured to the first response packet; queueing in a thread pool
  before the first read is not included.
- After an agent restart the cumulative eBPF counters start from zero.
- SQL-level `PREPARE`/`EXECUTE` is timed as `COM_QUERY` but not attributed to
  a prepared digest.
