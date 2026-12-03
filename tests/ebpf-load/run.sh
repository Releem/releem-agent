#!/bin/bash
# Generates binary-protocol prepared statement load on a server with the
# Releem agent, to check what the agent's eBPF collection reports.
#
# Runs ebpf-load in -mode select (statements without tables: read-only, no
# binlog, only the agent user's privileges are needed) over every available
# transport at the same time: plain TCP, TLS and the unix socket. Each
# transport gets its own statements (tag <transport>_<run id>), so the agent
# reports them as separate prepared_<hash> rows. At the end it prints the
# executions per query_id and a ClickHouse query to compare them with.
#
# Usage: run.sh [-d 5m] [-q 100] [-c 2] [-t tcp,tls,unix] [--conf FILE]
#               [--restart-agent]
#
#   -d DURATION        how long to execute (default 5m)
#   -q QPS             total executions per second, split between transports
#                      (positive finite rate, default 100)
#   -c CONNS           connections per transport (default 2)
#   -t LIST            transports (default: all that work)
#   --conf FILE        agent config to take the MySQL login from
#                      (default /opt/releem/releem.conf); MYSQL_USER,
#                      MYSQL_PASSWORD, MYSQL_HOST, MYSQL_PORT, MYSQL_SOCKET
#                      override it
#   --restart-agent    prepare the statements, restart releem-agent, then
#                      execute: checks statements prepared before the agent
#                      started; use an isolated database workload (prepared_unknown)
#
# The ebpf-load binary is taken from the script's directory:
# ebpf-load-$(uname -m) or ebpf-load. Build it with
#   CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o ebpf-load-x86_64 ./tests/ebpf-load
#   CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o ebpf-load-aarch64 ./tests/ebpf-load

set -u

duration=5m
qps=100
conns=2
transports=""
conf=/opt/releem/releem.conf
restart_agent=0

while [ $# -gt 0 ]; do
    case "$1" in
        -d) duration="$2"; shift 2 ;;
        -q) qps="$2"; shift 2 ;;
        -c) conns="$2"; shift 2 ;;
        -t) transports="$2"; shift 2 ;;
        --conf) conf="$2"; shift 2 ;;
        --restart-agent) restart_agent=1; shift ;;
        -h|--help) sed -n '2,/^$/s/^# \{0,1\}//p' "$0"; exit 0 ;;
        *) echo "Unknown option: $1" >&2; exit 2 ;;
    esac
done

if ! [[ "$qps" =~ ^([0-9]+([.][0-9]*)?|[.][0-9]+)([eE][+-]?[0-9]+)?$ && "$conns" =~ ^[1-9][0-9]*$ ]]; then
    echo "Expected a positive QPS and connection count" >&2
    exit 2
fi

dir="$(cd "$(dirname "$0")" && pwd)"
bin="${dir}/ebpf-load-$(uname -m)"
[ -x "$bin" ] || bin="${dir}/ebpf-load"
if [ ! -x "$bin" ]; then
    echo "ebpf-load binary not found next to $0 (ebpf-load-$(uname -m) or ebpf-load)" >&2
    exit 1
fi

conf_get() {
    [ -r "$conf" ] || return 0
    sed -n "s/^[[:space:]]*$1[[:space:]]*=[[:space:]]*\"\{0,1\}\([^\"]*\)\"\{0,1\}[[:space:]]*$/\1/p" "$conf" | tail -1
}

user="${MYSQL_USER:-$(conf_get mysql_user)}"
password="${MYSQL_PASSWORD:-$(conf_get mysql_password)}"
host="${MYSQL_HOST:-$(conf_get mysql_host)}"
port="${MYSQL_PORT:-$(conf_get mysql_port)}"
socket="${MYSQL_SOCKET:-}"
host="${host:-127.0.0.1}"
port="${port:-3306}"
case "$host" in
    /*) socket="${socket:-$host}"; host=127.0.0.1 ;;
    localhost) host=127.0.0.1 ;;
esac
if [ -z "$user" ]; then
    echo "No MySQL user: set MYSQL_USER or check $conf" >&2
    exit 1
fi
export EBPF_LOAD_PASSWORD="$password"
tcp_addr="${host}:${port}"

echo "== host $(hostname), kernel $(uname -r), ebpf-load $(basename "$bin")"

# What the agent is expected to do.
ebpf=$(conf_get ebpf_query_collection)
ebpf_tls=$(conf_get ebpf_tls)
echo "== agent config: ebpf_query_collection=${ebpf:-false} ebpf_tls=${ebpf_tls:-false}"
[ "$ebpf" = "true" ] || echo "   WARNING: eBPF collection is off, the agent will not report these statements"
if command -v systemctl >/dev/null 2>&1; then
    echo "== releem-agent service: $(systemctl is-active releem-agent 2>/dev/null)"
fi
if command -v journalctl >/dev/null 2>&1; then
    journalctl -u releem-agent -o cat --no-pager 2>/dev/null | grep 'Query collection' | tail -4 | sed 's/^/   /'
fi

# Transports.
if [ -z "$socket" ]; then
    socket=$("$bin" -user "$user" -net tcp -addr "$tcp_addr" -print "SELECT @@socket" 2>/dev/null)
fi
set_args() {
    case "$1" in
        tcp) args=(-net tcp -addr "$tcp_addr" -tls false) ;;
        tls) args=(-net tcp -addr "$tcp_addr" -tls skip-verify) ;;
        unix) args=(-net unix -addr "$socket") ;;
        *) echo "Unknown transport: $1" >&2; exit 2 ;;
    esac
}
if [ -z "$transports" ]; then
    # Keep the transports this login can use: the agent user often exists
    # only for 127.0.0.1 (no unix socket, which is 'localhost') or only for
    # localhost (no TCP), and TLS may be off.
    for t in tcp tls unix; do
        if [ "$t" = unix ] && { [ -z "$socket" ] || [ ! -S "$socket" ]; }; then
            echo "== unix: socket not found (${socket:-none}), skipped"
            continue
        fi
        set_args "$t"
        if err=$("$bin" -user "$user" "${args[@]}" -print "SELECT 1" 2>&1 >/dev/null); then
            transports="${transports:+${transports},}${t}"
        else
            echo "== ${t}: cannot connect, skipped: ${err##*: Error }"
        fi
    done
    if [ -z "$transports" ]; then
        echo "No transport works for user ${user}" >&2
        exit 1
    fi
fi
IFS=, read -r -a list <<<"$transports"
n=${#list[@]}
per_qps=$(LC_ALL=C awk -v q="$qps" -v n="$n" 'BEGIN {
    if (n < 1) exit 1
    rate = q / n
    formatted = sprintf("%.17g", rate)
    if (rate <= 0 || formatted !~ /^[0-9.eE+-]+$/) exit 1
    print formatted
}') || { echo "Invalid or unrepresentable QPS" >&2; exit 2; }
for t in "${list[@]}"; do
    set_args "$t"
    case ",${seen:-}," in *",$t,"*) echo "Duplicate transport $t" >&2; exit 2;; esac
    seen="${seen:+${seen},}${t}"
done

run_id=$(date -u +%m%d%H%M)
out_dir=$(mktemp -d "${TMPDIR:-/tmp}/releem-ebpf-load.XXXXXX") || exit 1
hold_args=()
[ "$restart_agent" = 1 ] && hold_args=(-hold 120s -start-file "$out_dir/start")

echo "== run ${run_id}: ${transports}, ${duration}, ${qps} qps total, ${conns} connections each; output in ${out_dir}"
pids=()
cleanup_workers() {
    for pid in "${pids[@]}"; do kill "$pid" 2>/dev/null || true; done
    wait || true
}
trap cleanup_workers EXIT
trap 'exit 1' INT TERM
for t in "${list[@]}"; do
    set_args "$t"
    "$bin" -user "$user" "${args[@]}" -mode select -tag "${t}_${run_id}" \
        -duration "$duration" -qps "$per_qps" -conns "$conns" ${hold_args[@]+"${hold_args[@]}"} \
        >"${out_dir}/${t}.out" 2>"${out_dir}/${t}.log" &
    pids+=($!)
done

if [ "$restart_agent" = 1 ]; then
    deadline=$((SECONDS + 120))
    check_workers() {
        for pid in "${pids[@]}"; do
            kill -0 "$pid" 2>/dev/null || { echo "Worker exited before release" >&2; exit 1; }
        done
        (( SECONDS < deadline )) || { echo "Restart readiness timed out" >&2; exit 1; }
    }
    for t in "${list[@]}"; do
        until grep -q 'all connections prepared; waiting for release$' "${out_dir}/${t}.log"; do
            check_workers
            sleep 0.2
        done
    done
    check_workers
    restart_epoch=$(date +%s)
    echo "== restarting releem-agent after all transports prepared"
    remaining=$((deadline - SECONDS))
    (( remaining > 0 )) || { echo "Restart readiness timed out" >&2; exit 1; }
    timeout "$remaining" systemctl restart releem-agent || exit 1
    invocation=$(systemctl show -p InvocationID --value releem-agent) || exit 1
    [[ "$invocation" =~ ^[[:xdigit:]]{32}$ ]] || { echo "Missing agent invocation ID" >&2; exit 1; }
    until journalctl --no-pager -o cat "_SYSTEMD_INVOCATION_ID=$invocation" | grep 'eBPF tracer attached to mysqld pid' >/dev/null; do
        check_workers
        sleep 0.2
    done
    check_workers
    systemctl is-active --quiet releem-agent || exit 1
    touch "$out_dir/start" || exit 1
fi

failed=0
for i in "${!pids[@]}"; do
    if ! wait "${pids[$i]}"; then
        echo "== ${list[$i]}: ebpf-load failed:" >&2
        tail -5 "${out_dir}/${list[$i]}.log" >&2
        failed=1
    fi
done

trap - EXIT INT TERM
(( failed == 0 )) || exit 1
all_ids=()
visible_total=0
total=0
for t in "${list[@]}"; do
    f="${out_dir}/${t}.out"
    [ -s "$f" ] || { echo "Missing workload report for $t" >&2; exit 1; }
    echo
    echo "== ${t}"
    grep -v '^query_ids:' "$f"
    ids=$(sed -n "s/^query_ids: //p" "$f")
    all_ids+=("$ids")
    executions=$(sed -n 's/^total executions: //p' "$f")
    [[ "$executions" =~ ^[0-9]+$ ]] || exit 1
    total=$((total + executions))
    if [[ "$t" != tls || "$ebpf_tls" == true ]]; then visible_total=$((visible_total + executions)); fi
done

window_start=$(sed -n 's/^window: *\([0-9-]* [0-9:]*\) .*/\1/p' "${out_dir}"/*.out 2>/dev/null | sort | head -1)
echo
echo "== total executions of the generated statements: ${total}"
if [ "${ebpf_tls:-false}" != "true" ] && [[ ",${transports}," == *",tls,"* ]]; then
    echo "   ebpf_tls is off: the tls statements are expected to be missing (counted as opaque connections)"
fi
if [ "$restart_agent" = 1 ]; then
    (( visible_total > 0 )) || { echo "No traceable executions for restart comparison" >&2; exit 1; }
    end_epoch=$(date +%s)
    cat <<EOF

Run after the final monitoring sample, on the isolated workload's sid.
The fresh tracer starts at zero. Other prepared_unknown traffic or a second
restart in this window invalidates the comparison. Set sid for this server.

SELECT observed, ${visible_total} AS expected, samples > 0 AND observed = expected AS matches
FROM (
    SELECT countIf(timestamp >= toDateTime('${window_start}', 'UTC')) AS samples,
           toInt64(max(calls)) - toInt64(argMaxIf(calls, timestamp, timestamp < toDateTime('${window_start}', 'UTC'))) AS observed
    FROM releemdb.queries
    WHERE sid = {sid:UInt32} AND query_id = 'prepared_unknown'
      AND timestamp > toDateTime(${restart_epoch})
      AND timestamp <= toDateTime(${end_epoch}) + INTERVAL 2 MINUTE
);
EOF
    exit 0
fi
cat <<EOF

Wait 2 minutes for the agent to send the last minute, then compare in ClickHouse
(calls are cumulative, the last value must equal the executions above):

SELECT query_id, max(calls) AS calls, max(timestamp) AS last
FROM releemdb.queries
WHERE timestamp >= toDateTime('${window_start}', 'UTC') - INTERVAL 5 MINUTE
  AND query_id IN ($(IFS=,; echo "${all_ids[*]-}"))
GROUP BY query_id
ORDER BY query_id;
EOF
exit "$failed"
