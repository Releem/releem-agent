//go:build !(linux && (amd64 || arm64))

package ebpf

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"runtime"

	"github.com/Releem/mysqlconfigurer/metrics/mysql/querycollect"
)

// Supported reports whether eBPF collection can be built into this binary.
const Supported = false

var errUnsupported = errors.New("eBPF query collection requires linux on amd64 or arm64")

// Options configure the tracer.
type Options struct {
	PID          uint32
	ExcludePorts []uint16
	TLS          bool
	Logf         func(format string, args ...interface{})
}

// Tracer is not available on this platform.
type Tracer struct{ Err chan error }

// Check always fails on this platform.
func Check() error {
	return fmt.Errorf("%w (running %s/%s)", errUnsupported, runtime.GOOS, runtime.GOARCH)
}

// Start always fails on this platform.
func Start(context.Context, *querycollect.Aggregator, Options) (*Tracer, error) { return nil, Check() }

// Close does nothing.
func (t *Tracer) Close() {}

// FindMysqldPID always fails on this platform.
func FindMysqldPID(int, string) (uint32, error) { return 0, Check() }

// FindMysqldPIDForConn always fails on this platform.
func FindMysqldPIDForConn(context.Context, *sql.DB, int, string) (uint32, error) {
	return 0, Check()
}

// ProcessStartTime is unavailable on this platform.
func ProcessStartTime(uint32) (uint64, error) { return 0, Check() }
