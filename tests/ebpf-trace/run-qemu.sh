#!/usr/bin/env bash
set -euo pipefail

kernel=$(realpath "${1:?usage: run-qemu.sh KERNEL EXPECTED_MAJOR_MINOR}")
expected_version=${2:?expected kernel major.minor}
cd "$(dirname "$0")/../.."
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir -p "$work/root"/{bin,dev,proc,sys,tmp}
cp "$(command -v busybox)" "$work/root/bin/busybox"
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go test -c -o "$work/root/check" ./metrics/mysql/ebpf

cat > "$work/root/init" <<'EOF'
#!/bin/busybox sh
set -e
/bin/busybox mount -t proc proc /proc
/bin/busybox mount -t sysfs sysfs /sys
/bin/busybox mount -t tracefs tracefs /sys/kernel/tracing
echo "GUEST_KERNEL=$(/bin/busybox uname -r)"
status=0
RELEEM_TEST_BPF=1 /check -test.v -test.run '^TestLivePacketFraming$' || status=$?
echo "GUEST_TEST_EXIT=$status"
/bin/busybox poweroff -f
EOF
chmod +x "$work/root/init"
(cd "$work/root" && find . -print0 | cpio --null -o --format=newc --quiet | gzip -1 > "$work/init.gz")

timeout 120 qemu-system-x86_64 -machine accel=tcg -cpu max -smp 2 -m 1024 \
    -no-reboot -nic none -nographic -kernel "$kernel" -initrd "$work/init.gz" \
    -append 'console=ttyS0 quiet panic=-1 rdinit=/init' | tr -d '\r' | tee "$work/guest.log"
grep -F "GUEST_KERNEL=${expected_version}." "$work/guest.log"
grep -F -- '--- PASS: TestLivePacketFraming ' "$work/guest.log"
grep -Fx 'GUEST_TEST_EXIT=0' "$work/guest.log"
