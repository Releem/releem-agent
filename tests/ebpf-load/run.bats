#!/usr/bin/env bats

setup() {
    export TMPDIR="$BATS_TEST_TMPDIR"
    export MYSQL_USER=fixture MYSQL_SOCKET=/unused
    cp "$BATS_TEST_DIRNAME/run.sh" "$TMPDIR/run.sh"
    export PATH="$TMPDIR:$PATH"
    cat > "$TMPDIR/ebpf-load" <<'MOCK'
#!/bin/bash
while (($#)); do
    case "$1" in
        -start-file) gate="$2";;
        -tag) transport="${2%%_*}";;
        -qps) qps="$2";;
    esac
    shift 2
done
echo "$qps" > "$TMPDIR/rate.$transport"
if [[ -n "${gate:-}" ]]; then
    if [[ "$transport" == tls ]]; then sleep 0.3; fi
    touch "$TMPDIR/ready.$transport"
    echo 'all connections prepared; waiting for release' >&2
    until [[ -e "$gate" ]]; do sleep 0.05; done
    touch "$TMPDIR/executed.$transport"
fi
echo 'window:    2026-12-03 01:00:00 .. 2026-12-03 01:00:01 UTC'
echo 'total executions: 5'
echo "query_ids: 'prepared_example'"
MOCK
    cat > "$TMPDIR/systemctl" <<'MOCK'
#!/bin/bash
case "$1" in
    restart)
        [[ -e "$TMPDIR/ready.tcp" && -e "$TMPDIR/ready.tls" ]] || exit 7
        exit "${RESTART_STATUS:-0}";;
    show) echo 0123456789abcdef0123456789abcdef;;
esac
MOCK
    cat > "$TMPDIR/journalctl" <<'MOCK'
#!/bin/bash
echo 'eBPF tracer attached to mysqld pid 10'
MOCK
    chmod +x "$TMPDIR"/{ebpf-load,systemctl,journalctl}
}

@test "positive fractional total QPS remains positive across three transports" {
    run bash "$TMPDIR/run.sh" -q 0.01 -t tcp,tls,unix
    [ "$status" -eq 0 ]
    for t in tcp tls unix; do
        awk '$1>0.0033333 && $1<0.0033334{ok=1} END{exit !ok}' "$TMPDIR/rate.$t"
    done
}

@test "bad and zero rates reject before starting workers" {
    for q in slow 0 NaN -3 1e-999; do
        run bash "$TMPDIR/run.sh" -q "$q" -t tcp
        [ "$status" -ne 0 ]
    done
    [ ! -e "$TMPDIR/rate.tcp" ]
}

@test "restart releases every transport after readiness and prints scoped digest comparison" {
    run bash "$TMPDIR/run.sh" --restart-agent -t tcp,tls
    [ "$status" -eq 0 ]
    [ -e "$TMPDIR/executed.tcp" ] && [ -e "$TMPDIR/executed.tls" ]
    [[ "$output" == *"query_id IN ('prepared_example')"* && "$output" == *'5 AS expected'* ]]
}

@test "failed restart cancels all workers before execution" {
    export RESTART_STATUS=1
    run bash "$TMPDIR/run.sh" --restart-agent -t tcp,tls
    [ "$status" -ne 0 ]
    [ ! -e "$TMPDIR/executed.tcp" ] && [ ! -e "$TMPDIR/executed.tls" ]
}
