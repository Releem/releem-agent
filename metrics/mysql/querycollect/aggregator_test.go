package querycollect

import (
	"context"
	"encoding/binary"
	"strings"
	"testing"
	"time"

	"github.com/Releem/mysqlconfigurer/metrics/mysql/ebpf/protocol"
)

func fixedClock() func() time.Time {
	t := time.Unix(1_700_000_000, 0)
	return func() time.Time { t = t.Add(time.Millisecond); return t }
}

func handshake(db string) []byte {
	caps := uint32(protocol.ClientProtocol41 | protocol.ClientSecureConnection | protocol.ClientConnectWithDB)
	p := make([]byte, 32)
	binary.LittleEndian.PutUint32(p, caps)
	p = append(p, "app\x00"...)
	p = append(p, 0)
	p = append(p, db...)
	return append(p, 0)
}

func execPacket(stmt uint32, v int32) []byte {
	p := []byte{protocol.ComStmtExecute, 0, 0, 0, 0, 0, 1, 0, 0, 0}
	binary.LittleEndian.PutUint32(p[1:], stmt)
	p = append(p, 0x00, 1, protocol.TypeLong, 0)
	b := make([]byte, 4)
	binary.LittleEndian.PutUint32(b, uint32(v))
	return append(p, b...)
}

func (a *Aggregator) run(evs ...Event) {
	for _, e := range evs {
		a.Handle(e)
	}
}

func prepareEvents(fd, stmt uint32, text string) []Event {
	return []Event{
		{Type: EvRequest, FD: fd, Payload: append([]byte{protocol.ComStmtPrepare}, text...)},
		{Type: EvComplete, FD: fd, Cmd: protocol.ComStmtPrepare, StmtID: stmt, NumParams: uint16(strings.Count(text, "?"))},
	}
}

func execEvents(fd, stmt uint32, v int32, dur time.Duration, status uint8) []Event {
	return []Event{
		{Type: EvRequest, FD: fd, Payload: execPacket(stmt, v)},
		{Type: EvComplete, FD: fd, Cmd: protocol.ComStmtExecute, StmtID: stmt, DurationNs: uint64(dur), Status: status},
	}
}

func TestPreparedStatementFlow(t *testing.T) {
	a := newAggregator(fixedClock())
	a.run(Event{Type: EvConnNew, FD: 10}, Event{Type: EvHandshake, FD: 10, Payload: handshake("shop")})
	a.run(prepareEvents(10, 1, "SELECT * FROM orders WHERE id = ?")...)
	a.run(execEvents(10, 1, 5, 2*time.Millisecond, 0)...)
	a.run(execEvents(10, 1, 42, 9*time.Millisecond, 0)...)
	a.run(execEvents(10, 1, 7, 1*time.Millisecond, 1)...)

	rows := a.Rows(true)
	if len(rows) != 1 {
		t.Fatalf("rows: %+v", rows)
	}
	r := rows[0]
	if r.Schema != "shop" || r.Calls != 3 || r.Errors != 1 || r.SumUs != 12000 || r.MaxUs != 9000 || r.AvgUs != 4000 {
		t.Fatalf("stats: %+v", r)
	}
	if r.Digest != "SELECT * FROM `orders` WHERE `id` = ?" {
		t.Fatalf("digest: %q", r.Digest)
	}
	if r.Example != "SELECT * FROM orders WHERE id = 42" {
		t.Fatalf("example: %q", r.Example)
	}
	if !strings.HasPrefix(r.QueryID, QueryIDPrefix) || len(r.QueryID) != len(QueryIDPrefix)+16 {
		t.Fatalf("query id: %q", r.QueryID)
	}
	if id := PreparedQueryID("shop", "SELECT * FROM orders WHERE id = ?"); id != r.QueryID {
		t.Fatalf("PreparedQueryID = %q, row has %q", id, r.QueryID)
	}

	// Every hourly row carries the digest text; the example is per hour.
	rows = a.Rows(true)
	if rows[0].Digest != r.Digest {
		t.Fatal("digest text must be sent in every hourly row")
	}
	if rows[0].Example != "" {
		t.Fatal("hourly rows reset the slowest example")
	}

	h := a.Histogram()
	if h.Count != 3 || h.SumUs != 12000 {
		t.Fatalf("histogram: %+v", h)
	}
}

func TestStatementKeepsPrepareSchema(t *testing.T) {
	a := newAggregator(fixedClock())
	a.run(Event{Type: EvHandshake, FD: 1, Payload: handshake("a")})
	a.run(prepareEvents(1, 1, "select 1 from t where x = ?")...)
	a.run(execEvents(1, 1, 1, time.Millisecond, 0)...)
	a.run(Event{Type: EvRequest, FD: 1, Payload: append([]byte{protocol.ComInitDB}, "b"...)},
		Event{Type: EvComplete, FD: 1, Cmd: protocol.ComInitDB})
	a.run(execEvents(1, 1, 1, time.Millisecond, 0)...)
	a.run(Event{Type: EvRequest, FD: 1, Payload: append([]byte{protocol.ComQuery}, "USE c"...)},
		Event{Type: EvComplete, FD: 1, Cmd: protocol.ComQuery, DurationNs: 1000})
	a.run(execEvents(1, 1, 1, time.Millisecond, 0)...)
	schemas := map[string]bool{}
	for _, r := range a.Rows(false) {
		schemas[r.Schema] = true
	}
	if len(schemas) != 1 || !schemas["a"] || a.Rows(false)[0].Calls != 3 {
		t.Fatalf("schemas: %v", schemas)
	}
	// COM_QUERY executions count in the global histogram too.
	if h := a.Histogram(); h.Count != 4 {
		t.Fatalf("histogram count %d", h.Count)
	}
}

func TestPreExistingStatementRecoversFromPerformanceSchema(t *testing.T) {
	a := newAggregator(fixedClock())
	a.run(execEvents(20, 5, 3, 4*time.Millisecond, 0)...)
	a.run(execEvents(20, 5, 8, 6*time.Millisecond, 0)...)
	us := a.Unresolved()
	if len(us) != 1 || len(us[0].StmtIDs) != 1 || us[0].StmtIDs[0] != 5 {
		t.Fatalf("Unresolved() = %+v, want statement 5", us)
	}
	sql := "SELECT name FROM users WHERE id = ?"
	a.ApplyResolutions([]Resolution{{Unresolved: us[0], Found: true, Schema: "shop", StmtTexts: map[uint32]string{5: sql}}})
	a.run(execEvents(20, 5, 1, time.Millisecond, 0)...)
	rows := a.Rows(true)
	if len(rows) != 1 || rows[0].QueryID != PreparedQueryID("shop", sql) || rows[0].Calls != 3 ||
		rows[0].Example != "SELECT name FROM users WHERE id = 8" {
		t.Fatalf("Rows() = %+v, want three calls attributed to shop with the slowest sample", rows)
	}
}

func TestUnresolvedGoesToUnknownRow(t *testing.T) {
	a := newAggregator(fixedClock())
	a.run(execEvents(30, 9, 1, time.Millisecond, 0)...)
	for i := 0; i < resolveAttempts; i++ {
		// The connection exists, but Performance Schema has no text for this ID.
		a.ApplyResolutions([]Resolution{{Unresolved: a.Unresolved()[0], Found: true, Schema: "shop"}})
	}
	a.run(execEvents(30, 9, 2, time.Millisecond, 0)...)
	rows := a.Rows(false)
	if len(rows) != 1 || rows[0].QueryID != QueryIDPrefix+"unknown" || rows[0].Calls != 2 || len(a.Unresolved()) != 0 {
		t.Fatalf("unresolved statement should report two unknown calls without retrying: %+v", rows)
	}
}

func TestCloseAndOpaque(t *testing.T) {
	a := newAggregator(fixedClock())
	a.run(Event{Type: EvHandshake, FD: 1, Payload: handshake("s")})
	a.run(prepareEvents(1, 1, "select ?")...)
	a.run(Event{Type: EvRequest, FD: 1, Payload: []byte{protocol.ComStmtClose, 1, 0, 0, 0}})
	a.run(execEvents(1, 1, 1, time.Millisecond, 1)...) // execution fails after close
	if rows := a.Rows(false); len(rows) != 1 || rows[0].QueryID != "prepared_unknown" {
		t.Fatal("closed statement must be forgotten")
	}
	a.run(Event{Type: EvOpaque, FD: 2})
	if a.Histogram().OpaqueConnections != 1 {
		t.Fatal("opaque connection not counted")
	}
	a.run(Event{Type: EvConnClose, FD: 2})
	if a.Histogram().OpaqueConnections != 0 {
		t.Fatal("closed opaque connection still counted")
	}
}

func TestTLSConnectionIsParsed(t *testing.T) {
	a := newAggregator(fixedClock())
	// After the TLS upgrade the full handshake response repeats CLIENT_SSL.
	hs := handshake("shop")
	binary.LittleEndian.PutUint32(hs, binary.LittleEndian.Uint32(hs)|protocol.ClientSSL)
	a.run(Event{Type: EvConnNew, FD: 7}, Event{Type: EvTLS, FD: 7}, Event{Type: EvHandshake, FD: 7, Payload: hs})
	a.run(prepareEvents(7, 1, "SELECT * FROM orders WHERE id = ?")...)
	a.run(execEvents(7, 1, 5, time.Millisecond, 0)...)
	h := a.Histogram()
	if h.TLSConnections != 1 || h.OpaqueConnections != 0 {
		t.Fatalf("tls=%d opaque=%d, want 1 and 0", h.TLSConnections, h.OpaqueConnections)
	}
	rows := a.Rows(false)
	if len(rows) != 1 || rows[0].Schema != "shop" || rows[0].Calls != 1 {
		t.Fatalf("rows = %+v", rows)
	}
	a.run(Event{Type: EvConnClose, FD: 7})
	if a.Histogram().TLSConnections != 0 {
		t.Fatal("closed TLS connection still counted")
	}
}

func TestDigestLimit(t *testing.T) {
	a := newAggregator(fixedClock())
	a.run(Event{Type: EvHandshake, FD: 1, Payload: handshake("s")})
	for i := 0; i < MaxDigests+10; i++ {
		id := uint32(i + 1)
		a.run(prepareEvents(1, id, "select c"+itoa(i)+" from t where x = ?")...)
		a.run(execEvents(1, id, 1, time.Microsecond*100, 0)...)
	}
	rows := a.Rows(false)
	if len(rows) != MaxDigests+1 {
		t.Fatalf("rows %d", len(rows))
	}
	var other *Row
	for i := range rows {
		if rows[i].QueryID == QueryIDPrefix+"other" {
			other = &rows[i]
		}
	}
	if other == nil || other.Calls != 10 {
		t.Fatalf("other row: %+v", other)
	}
}

func TestHourlyRowsShape(t *testing.T) {
	a := newAggregator(fixedClock())
	a.run(Event{Type: EvHandshake, FD: 1, Payload: handshake("s")})
	a.run(prepareEvents(1, 1, "select * from t where id = ?")...)
	a.run(execEvents(1, 1, 3, time.Millisecond, 0)...)
	rows := a.Rows(true)
	out := HourlyRows(rows)
	v := out[0]
	for _, k := range []string{"schema_name", "query_id", "query", "query_text", "calls", "avg_time_us", "sum_time_us", "FIRST_SEEN", "LAST_SEEN", "SUM_ERRORS"} {
		if _, ok := v[k]; !ok {
			t.Errorf("missing key %s", k)
		}
	}
	if v["SUM_ROWS_EXAMINED"] != nil || v["calls"].(int) != 1 {
		t.Fatalf("values: %+v", v)
	}
	m := MinuteRows(rows)[0]
	if len(m) != 6 || m["sum_time_us"].(int) != 1000 {
		t.Fatalf("minute row: %+v", m)
	}
	if first := m["FIRST_SEEN"].(float64); first != unixSeconds(rows[0].First) || first == 0 {
		t.Fatalf("minute row FIRST_SEEN = %v, want %v", first, unixSeconds(rows[0].First))
	}
}

func TestBucketIndexMatchesPerformanceSchema(t *testing.T) {
	// Bounds read from events_statements_histogram_global on MySQL 8.4.
	cases := []struct {
		ns   uint64
		want int
	}{
		{0, 0}, {9999, 0}, {10000, 1}, {10471, 1}, {10472, 2}, {100000, 51}, {1000000, 101},
		{9120108393559, 448}, {9120108393560, 449}, {1 << 62, 449},
	}
	for _, c := range cases {
		if got := BucketIndex(c.ns); got != c.want {
			t.Errorf("BucketIndex(%d) = %d, want %d", c.ns, got, c.want)
		}
	}
	h := map[uint16]uint64{uint16(BucketIndex(1_000_000)): 99, uint16(BucketIndex(50_000_000)): 1}
	if q := Quantile(h, 0.5); q < 1000 || q > 1050 {
		t.Fatalf("p50 %f", q)
	}
	if q := Quantile(h, 0.999); q < 47000 || q > 53000 {
		t.Fatalf("p99.9 %f", q)
	}
}

func TestQueriesHistogramReportsRequestAndCompletionLosses(t *testing.T) {
	a := newAggregator(fixedClock())
	SetActive(a)
	t.Cleanup(func() { ClearActive(a) })
	a.SetLostEvents(2, 5)

	h, err := QueriesHistogram(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if h.LostEvents != 2 || h.LostRequestEvents != 5 {
		t.Errorf("QueriesHistogram losses (completion, request) = (%d, %d), want (2, 5)", h.LostEvents, h.LostRequestEvents)
	}
}

func TestFasterExecuteUpdatesTypeCache(t *testing.T) {
	a := newAggregator(fixedClock())
	a.run(Event{Type: EvHandshake, FD: 1, Payload: handshake("db")})
	a.run(prepareEvents(1, 1, "SELECT ?")...)
	a.run(execEvents(1, 1, 7, 5*time.Millisecond, 0)...)
	for _, tc := range []struct {
		suffix   []byte
		duration time.Duration
	}{
		{[]byte{0, 1, protocol.TypeTiny, 0, 8}, time.Millisecond},
		{[]byte{0, 0, 9}, 9 * time.Millisecond},
	} {
		ev := execEvents(1, 1, 0, tc.duration, 0)
		ev[0].Payload = append(ev[0].Payload[:10], tc.suffix...)
		a.run(ev...)
	}
	if got := a.Rows(true)[0].Example; got != "SELECT 9" {
		t.Fatal(got)
	}
}

func TestResolverIgnoresReusedIdentities(t *testing.T) {
	for _, replaceConnection := range []bool{true, false} {
		a := newAggregator(fixedClock())
		a.run(Event{Type: EvHandshake, FD: 3, Payload: handshake("shop")})
		truncated := prepareEvents(3, 1, "SELECT ?")
		truncated[0].Truncated = true
		a.run(truncated...)
		a.run(execEvents(3, 1, 1, time.Millisecond, 0)...)
		stale := Resolution{Unresolved: a.Unresolved()[0], Found: true, StmtTexts: map[uint32]string{1: "SELECT ? FROM old_table"}}
		if replaceConnection {
			a.run(Event{Type: EvConnClose, FD: 3}, Event{Type: EvHandshake, FD: 3, Payload: handshake("other")})
		}
		a.run(truncated...)
		a.run(execEvents(3, 1, 2, time.Millisecond, 0)...)
		a.ApplyResolutions([]Resolution{stale})
		if us := a.Unresolved(); len(us) != 1 || len(us[0].StmtIDs) != 1 {
			t.Fatalf("stale result applied: %+v", us)
		}
		a.ApplyResolutions([]Resolution{{Unresolved: a.Unresolved()[0], Found: true, StmtTexts: map[uint32]string{1: "SELECT ? FROM new_table"}}})
		rows := a.Rows(true)
		if len(rows) != 2 {
			t.Fatal(rows)
		}
		for _, r := range rows {
			if r.QueryID != "prepared_unknown" && r.Example != "SELECT 2 FROM new_table" {
				t.Fatal(r)
			}
		}
	}
}

func TestMissingPrepareSchemaExpires(t *testing.T) {
	a := newAggregator(fixedClock())
	a.run(prepareEvents(3, 1, "SELECT ?")...)
	a.run(execEvents(3, 1, 1, time.Millisecond, 0)...)
	a.run(Event{Type: EvRequest, FD: 3, Payload: append([]byte{protocol.ComInitDB}, "new"...)}, Event{Type: EvComplete, FD: 3, Cmd: protocol.ComInitDB})
	for i := 0; i < resolveAttempts; i++ {
		a.ApplyResolutions(resolutionsNotFound(a.Unresolved()))
	}
	rows := a.Rows(true)
	if len(rows) != 1 || rows[0].QueryID != "prepared_unknown" || rows[0].Calls != 1 || rows[0].Example != "" {
		t.Fatal(rows)
	}
}

func TestHourlyCountersSurviveStatementClose(t *testing.T) {
	a := newAggregator(fixedClock())
	a.run(Event{Type: EvHandshake, FD: 1, Payload: handshake("shop")})
	for _, id := range []uint32{1, 2} {
		a.run(prepareEvents(1, id, "SELECT ?")...)
		a.run(execEvents(1, id, 1, time.Millisecond, 1)...)
	}
	for _, id := range []byte{1, 2} {
		a.run(Event{Type: EvRequest, FD: 1, Payload: []byte{protocol.ComStmtClose, id, 0, 0, 0}})
		rows := HourlyRows(a.Rows(true))
		if len(rows) != 1 || rows[0]["calls"] != 2 || rows[0]["SUM_ERRORS"] != uint64(2) || rows[0]["SUM_ROWS_SENT"] != nil {
			t.Fatal(rows)
		}
	}
}

func TestInitDBWithMissingNameInvalidatesSchema(t *testing.T) {
	a := newAggregator(fixedClock())
	a.run(Event{Type: EvHandshake, FD: 1, Payload: handshake("old")}, Event{Type: EvRequest, FD: 1, Payload: []byte{protocol.ComInitDB}, Truncated: true}, Event{Type: EvComplete, FD: 1, Cmd: protocol.ComInitDB})
	a.run(prepareEvents(1, 1, "SELECT ?")...)
	a.run(execEvents(1, 1, 1, time.Millisecond, 0)...)
	us := a.Unresolved()
	if len(us) != 1 || !us[0].NeedSchema || us[0].schemaEpoch != 1 || len(a.Rows(false)) != 0 {
		t.Fatal(us)
	}
	a.ApplyResolutions([]Resolution{{Unresolved: us[0], Found: true, Schema: "new"}})
	if rows := a.Rows(false); len(rows) != 1 || rows[0].Schema != "new" {
		t.Fatal(rows)
	}
}
