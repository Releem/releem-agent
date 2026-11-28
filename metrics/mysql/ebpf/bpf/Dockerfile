# Toolchain for regenerating the eBPF objects: `make -C metrics/mysql/ebpf generate`.
FROM golang:1.27.2-trixie
RUN apt-get update \
 && apt-get install -y --no-install-recommends clang llvm libbpf-dev linux-libc-dev \
 && apt-get clean
WORKDIR /src
