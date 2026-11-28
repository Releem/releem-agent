# Regenerates mysql_bpfel.go / mysql_bpfel.o from bpf/mysql.bpf.c inside a
# container, so neither clang nor libbpf is needed on the build host. The
# generated files are committed; build.sh does not need this step.
REPO := $(abspath ../../..)
IMAGE := releem-ebpf-builder

.PHONY: generate image
image:
	docker build -t $(IMAGE) bpf

generate: image
	docker run --rm -u $$(id -u):$$(id -g) -e HOME=/tmp -e GOCACHE=/tmp/gocache -e GOMODCACHE=/tmp/gomod \
		-v $(REPO):/src -w /src/metrics/mysql/ebpf $(IMAGE) go generate ./...
