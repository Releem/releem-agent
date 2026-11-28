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
- MySQL/Percona 5.7+ or MariaDB 10.4+, and a local `mysqld`/`mariadbd` process.

Log lines start with `Query collection:`.

## What is collected

| | eBPF mode | performance_schema mode |
|---|---|---|
| Latency histogram of all statements (`DB.Metrics.QueriesHistogram`, every minute) | every `COM_QUERY` and `COM_STMT_EXECUTE`, from the first request read to the first response write | `events_statements_histogram_global` (MySQL 8.0+) |
| Prepared statements in `DB.Queries` (every minute: calls, avg, sum) | per digest, from eBPF | — |
| Prepared statements in `DB.Queries` (hourly: all columns) | calls/time/first/last seen from eBPF, `SUM_*` from `prepared_statements_instances`, slowest execution of the hour with its parameters as `query_text` | `prepared_statements_instances` (MySQL < 9.6) |
| Regular statements | performance_schema, unchanged | performance_schema, unchanged |

Prepared rows use `query_id = "prepared_" + 16 hex digits` (FNV-1a 64 of the
schema and the normalized text) in both modes, plus `prepared_other` (digest
table full, 5000 entries) and `prepared_unknown` (statements whose text could
not be resolved). Counters are cumulative since the agent started, like
performance_schema counters, so the platform computes deltas for any interval
(1, 10, 60 minutes). The digest text (`query`) is sent once per digest; later
rows carry an empty `query`.

Histogram buckets use the performance_schema grid (`grid: "pfs450"`): bucket 0
is [0, 10 us), bucket i starts at 10 us x 10^((i-1)/50). Counts are
cumulative and sparse (`{"bucket": count}`), so histograms from eBPF and from
`events_statements_histogram_global` can be merged by adding counts.

On MySQL 9.6+, where binary prepared statements also appear in the digest
table as `EXECUTE <query>`, those digest rows are dropped while eBPF runs, and
`prepared_statements_instances` rows are not added in performance_schema mode.

## How it works

- `metrics/mysql/ebpf/bpf/mysql.bpf.c`: syscall tracepoints
  (`read/recvfrom/readv/recvmsg`, `write/sendto/writev/sendmsg`, `accept`,
  `close`) filtered by the mysqld pid. Connections are keyed by (pid, fd) and
  created on first use, so TCP, unix sockets and connections opened before the
  agent started are covered. TLS and compressed connections are counted as
  opaque and not parsed. X Protocol and Group Replication sockets are skipped.
- `metrics/mysql/ebpf/protocol`: MySQL protocol parsing (handshake,
  `COM_STMT_EXECUTE` parameters of all types, query attributes).
- `metrics/mysql/digest`: one-pass, allocation-free normalizer (about 0.8 us
  per statement), shared with future regular-query collection.
- `metrics/mysql/querycollect`: per-connection state, digest table,
  histograms, payload rows. Statements prepared before the agent started are
  resolved from performance_schema: `socket_instances.SOCKET_ID` is the
  server-side fd and `prepared_statements_instances.STATEMENT_ID` is the
  protocol statement id.

## Database privileges

`SELECT` on `performance_schema.socket_instances`, `threads`,
`prepared_statements_instances`, `events_statements_histogram_global` and
`events_statements_summary_global_by_event_name` (a global `SELECT` covers
them).

## Rebuilding the eBPF object

The generated `mysql_bpfel.go`/`mysql_bpfel.o` are committed, so `build.sh`
needs nothing extra. After changing `bpf/mysql.bpf.c`:

```sh
make -C metrics/mysql/ebpf generate   # runs clang + bpf2go in Docker
```

## Test tools

- `tests/ebpf-load`: load generator with real binary prepared statements over
  TCP or a unix socket; `-hold` prepares statements before executing them.
- `tests/ebpf-trace`: runs the collector alone and prints what it aggregates.

## Limitations (stage 1)

- TLS and compressed connections are not parsed (counted as opaque).
- Time is measured to the first response packet; queueing in a thread pool
  before the first read is not included.
- After an agent restart the cumulative eBPF counters start from zero.
- SQL-level `PREPARE`/`EXECUTE` is timed as `COM_QUERY` but not attributed to
  a prepared digest.
