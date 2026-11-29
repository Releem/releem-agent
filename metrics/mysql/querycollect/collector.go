package querycollect

import (
	"context"
	"database/sql"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Releem/mysqlconfigurer/models"
)

// Mode names reported in logs and payloads.
const (
	ModeEBPF             = "ebpf"
	ModePerformanceSchem = "performance_schema"
)

var active atomic.Pointer[Aggregator]

// SetActive publishes the aggregator of a running eBPF tracer (nil stops it).
func SetActive(a *Aggregator) { active.Store(a) }

// Active returns the aggregator of the running eBPF tracer, or nil when the
// agent works from performance_schema only.
func Active() *Aggregator { return active.Load() }

// RunResolver periodically resolves connections and statements that the
// tracer saw without their handshake or PREPARE.
func RunResolver(ctx context.Context, a *Aggregator, db func() *sql.DB, every time.Duration, logf func(string, ...interface{})) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		us := a.Unresolved()
		if len(us) == 0 {
			continue
		}
		d := db()
		if d == nil {
			continue
		}
		rs, err := Resolve(ctx, d, us)
		if err != nil {
			logf("query collection: resolving connections failed: %v", err)
			continue
		}
		a.ApplyResolutions(rs)
	}
}

// fallbackSent remembers which prepared digests had their text sent in
// performance_schema mode.
var fallbackSent = struct {
	sync.Mutex
	sent, pending map[uint64]bool
}{sent: map[uint64]bool{}, pending: map[uint64]bool{}}

// PreparedRowsHourly returns the hourly prepared-statement rows: from the
// eBPF aggregator when it runs, otherwise from prepared_statements_instances.
func PreparedRowsHourly(ctx context.Context, db *sql.DB, logf func(string, ...interface{})) []models.MetricGroupValue {
	psi, err := ReadPreparedInstances(ctx, db)
	if err != nil {
		logf("query collection: reading prepared_statements_instances failed: %v", err)
		psi = nil
	}
	if a := Active(); a != nil {
		return HourlyRows(a.Rows(true), psi)
	}
	if len(psi) == 0 {
		return nil
	}
	fallbackSent.Lock()
	defer fallbackSent.Unlock()
	rows := FallbackRows(psi, fallbackSent.sent)
	for key := range psi {
		if !fallbackSent.sent[key] {
			fallbackSent.pending[key] = true
		}
	}
	return rows
}

// ConfirmHourlySent is called after the hourly payload was delivered.
func ConfirmHourlySent() {
	if a := Active(); a != nil {
		a.ConfirmSent()
	}
	fallbackSent.Lock()
	for k := range fallbackSent.pending {
		fallbackSent.sent[k] = true
	}
	fallbackSent.pending = map[uint64]bool{}
	fallbackSent.Unlock()
}

// PreparedRowsMinute returns the per-minute prepared-statement rows of the
// eBPF aggregator (nil in performance_schema mode).
func PreparedRowsMinute() []models.MetricGroupValue {
	a := Active()
	if a == nil {
		return nil
	}
	return MinuteRows(a.Rows(false))
}

// QueriesHistogram returns the histogram for the per-minute payload: from
// eBPF when it runs, otherwise from events_statements_histogram_global
// (MySQL 8.0+; nil when the table is missing).
func QueriesHistogram(ctx context.Context, db *sql.DB) (*models.QueriesHistogram, error) {
	if a := Active(); a != nil {
		h := a.Histogram()
		return &models.QueriesHistogram{
			Source: ModeEBPF, Grid: HistogramGrid, Buckets: h.Buckets,
			Count: h.Count, SumUs: h.SumUs, LostEvents: h.LostEvents,
			OpaqueConnections: h.OpaqueConnections, TLSConnections: h.TLSConnections,
			Since: h.Since.Unix(),
		}, nil
	}
	return readHistogramGlobal(ctx, db)
}

func readHistogramGlobal(ctx context.Context, db *sql.DB) (*models.QueriesHistogram, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	rows, err := db.QueryContext(ctx, "SELECT BUCKET_NUMBER, COUNT_BUCKET FROM performance_schema.events_statements_histogram_global WHERE COUNT_BUCKET > 0")
	if err != nil {
		return nil, err
	}
	h := &models.QueriesHistogram{Source: ModePerformanceSchem, Grid: HistogramGrid, Buckets: map[string]uint64{}}
	for rows.Next() {
		var bucket int
		var count uint64
		if err := rows.Scan(&bucket, &count); err != nil {
			rows.Close()
			return nil, err
		}
		h.Buckets[itoa(bucket)] = count
		h.Count += count
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	var sumPs sql.NullFloat64
	if err := db.QueryRowContext(ctx, "SELECT SUM(SUM_TIMER_WAIT) FROM performance_schema.events_statements_summary_global_by_event_name").Scan(&sumPs); err == nil && sumPs.Valid {
		h.SumUs = uint64(sumPs.Float64 / 1e6)
	}
	return h, nil
}
