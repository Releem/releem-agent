package querycollect

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/Releem/mysqlconfigurer/metrics/mysql/digest"
	"github.com/Releem/mysqlconfigurer/models"
)

// SumColumns are the performance_schema statement counters that the agent
// sends for every digest, in payload order.
var SumColumns = []string{
	"SUM_LOCK_TIME", "SUM_ERRORS", "SUM_WARNINGS", "SUM_ROWS_AFFECTED", "SUM_ROWS_SENT", "SUM_ROWS_EXAMINED",
	"SUM_CREATED_TMP_DISK_TABLES", "SUM_CREATED_TMP_TABLES", "SUM_SELECT_FULL_JOIN", "SUM_SELECT_FULL_RANGE_JOIN",
	"SUM_SELECT_RANGE", "SUM_SELECT_RANGE_CHECK", "SUM_SELECT_SCAN", "SUM_SORT_MERGE_PASSES", "SUM_SORT_RANGE",
	"SUM_SORT_ROWS", "SUM_SORT_SCAN", "SUM_NO_INDEX_USED", "SUM_NO_GOOD_INDEX_USED",
}

// PreparedInstance is one row of performance_schema.prepared_statements_instances
// folded to our digest key.
type PreparedInstance struct {
	Key          uint64
	Schema       string
	Digest       string
	SQLText      string
	CountExecute uint64
	SumTimerPs   uint64
	MaxTimerPs   uint64
	Sums         []uint64 // in SumColumns order
}

// ReadPreparedInstances reads prepared_statements_instances once and folds
// the rows by (schema, digest). Rows are summed per digest.
func ReadPreparedInstances(ctx context.Context, db *sql.DB) (map[uint64]*PreparedInstance, error) {
	cols := make([]string, len(SumColumns))
	for i, c := range SumColumns {
		cols[i] = "IFNULL(psi." + c + ",0)"
	}
	q := "SELECT IFNULL(psi.OWNER_OBJECT_SCHEMA, IFNULL(t.PROCESSLIST_DB, '')), psi.SQL_TEXT, psi.COUNT_EXECUTE, " +
		"psi.SUM_TIMER_EXECUTE, psi.MAX_TIMER_EXECUTE, " + strings.Join(cols, ", ") +
		" FROM performance_schema.prepared_statements_instances psi" +
		" LEFT JOIN performance_schema.threads t ON t.THREAD_ID = psi.OWNER_THREAD_ID" +
		" WHERE psi.SQL_TEXT IS NOT NULL"
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	rows, err := db.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[uint64]*PreparedInstance{}
	buf := make([]byte, 0, 4096)
	for rows.Next() {
		var schema, text string
		var count, sum, max uint64
		sums := make([]uint64, len(SumColumns))
		dest := []interface{}{&schema, &text, &count, &sum, &max}
		for i := range sums {
			dest = append(dest, &sums[i])
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		schema = schemaOrNull(schema)
		buf = digest.Normalize(buf[:0], []byte(text))
		key := digest.Hash(schema, buf)
		if key == otherKey || key == unknownKey {
			key += 2
		}
		p := out[key]
		if p == nil {
			p = &PreparedInstance{Key: key, Schema: schema, Digest: string(buf), SQLText: text, Sums: make([]uint64, len(SumColumns))}
			out[key] = p
		}
		p.CountExecute += count
		p.SumTimerPs += sum
		if max > p.MaxTimerPs {
			p.MaxTimerPs = max
		}
		for i := range sums {
			p.Sums[i] += sums[i]
		}
	}
	return out, rows.Err()
}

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

// HourlyRows renders rows in the shape of the hourly DB.Queries rows. SUM_*
// counters come from prepared_statements_instances when available.
func HourlyRows(rows []Row, psi map[uint64]*PreparedInstance) []models.MetricGroupValue {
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
		p := psi[r.Key]
		for i, c := range SumColumns {
			if p != nil {
				v[c] = p.Sums[i]
			} else {
				v[c] = uint64(0)
			}
		}
		if p == nil {
			v["SUM_ERRORS"] = r.Errors
		}
		out = append(out, v)
	}
	return out
}

// FallbackRows renders prepared statements from performance_schema only,
// for systems where eBPF collection is off. Counters are those of the
// statements that are still allocated.
func FallbackRows(psi map[uint64]*PreparedInstance, sent map[uint64]bool) []models.MetricGroupValue {
	out := make([]models.MetricGroupValue, 0, len(psi))
	for key, p := range psi {
		if p.CountExecute == 0 {
			continue
		}
		sumUs := p.SumTimerPs / 1e6
		v := models.MetricGroupValue{
			"schema_name": p.Schema, "query_id": queryID(key),
			"query": "", "query_text": "",
			"calls": int(p.CountExecute), "avg_time_us": int(sumUs / p.CountExecute), "sum_time_us": int(sumUs),
			"max_time_us": p.MaxTimerPs / 1e6,
			"FIRST_SEEN":  float64(0), "LAST_SEEN": float64(time.Now().Unix()),
			"source": "performance_schema",
		}
		if sent == nil || !sent[key] {
			v["query"] = p.Digest
		}
		for i, c := range SumColumns {
			v[c] = p.Sums[i]
		}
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
