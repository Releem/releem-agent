package querycollect

import (
	"fmt"
	"strings"
	"time"

	"github.com/Releem/mysqlconfigurer/models"
)

func unixSeconds(t time.Time) float64 {
	if t.IsZero() {
		return 0
	}
	return float64(t.UnixNano()) / 1e9
}

// MinuteRows renders rows in the shape of the per-minute DB.Queries rows.
// FIRST_SEEN marks when the counters of the row started (eBPF counters start
// with the agent), so the platform can tell a counter reset from a decrease
// without a MySQL restart.
func MinuteRows(rows []Row) []models.MetricGroupValue {
	out := make([]models.MetricGroupValue, 0, len(rows))
	for _, r := range rows {
		out = append(out, models.MetricGroupValue{
			"schema_name": r.Schema, "query_id": r.QueryID,
			"calls": int(r.Calls), "avg_time_us": int(r.AvgUs), "sum_time_us": int(r.SumUs),
			"FIRST_SEEN": unixSeconds(r.First),
		})
	}
	return out
}

// HourlyRows reports only cumulative counters owned by the tracer.
func HourlyRows(rows []Row) []models.MetricGroupValue {
	out := make([]models.MetricGroupValue, 0, len(rows))
	for _, r := range rows {
		v := models.MetricGroupValue{
			"schema_name": r.Schema, "query_id": r.QueryID,
			"query": r.Digest, "query_text": r.Example,
			"calls": int(r.Calls), "avg_time_us": int(r.AvgUs), "sum_time_us": int(r.SumUs),
			"max_time_us": r.MaxUs, "errors": r.Errors,
			"FIRST_SEEN": unixSeconds(r.First), "LAST_SEEN": unixSeconds(r.Last),
			"source": "ebpf", "latency_histogram": r.Histogram,
		}
		v["SUM_ERRORS"] = r.Errors
		out = append(out, v)
	}
	return out
}

// inList renders an IN list of integers.
func inList(ids []uint64) string {
	var sb strings.Builder
	for i, id := range ids {
		if i > 0 {
			sb.WriteByte(',')
		}
		fmt.Fprintf(&sb, "%d", id)
	}
	return sb.String()
}
