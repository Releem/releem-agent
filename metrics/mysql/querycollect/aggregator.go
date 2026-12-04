// Package querycollect turns MySQL protocol events captured by eBPF into
// per-digest statistics for prepared statements and a latency histogram of
// all statements, and renders them into the agent payload.
package querycollect

import (
	"encoding/hex"
	"sort"
	"sync"
	"time"

	"github.com/Releem/mysqlconfigurer/metrics/mysql/digest"
	"github.com/Releem/mysqlconfigurer/metrics/mysql/ebpf/protocol"
)

// Event types sent by the tracer.
const (
	EvRequest   = 1 // a client command with its payload (selected commands)
	EvComplete  = 2 // the first response packet of a command
	EvConnClose = 3
	EvHandshake = 4 // handshake response payload
	EvConnNew   = 5 // connection accepted
	EvOpaque    = 6 // compressed (or TLS without uprobes) connection, not parsed
	EvTLS       = 7 // TLS connection parsed through the libssl uprobes
)

// Event is one record from the tracer.
type Event struct {
	Truncated  bool
	Type       uint8
	Cmd        uint8
	Status     uint8 // 0 ok, 1 error packet
	PID        uint32
	FD         uint32
	StmtID     uint32
	NumParams  uint16
	DurationNs uint64
	Payload    []byte // the command packet payload, starting with the command byte
}

const (
	// MaxDigests bounds the digest table; executions of new digests beyond
	// it are counted in the prepared_other row.
	MaxDigests = 5000
	// maxStmtText caps the stored PREPARE text.
	maxStmtText = 16 * 1024
	// resolveAttempts is how many resolver passes an unknown statement gets
	// before its executions are moved to prepared_unknown.
	resolveAttempts = 30

	otherKey   uint64 = 0
	unknownKey uint64 = 1
)

// QueryIDPrefix marks prepared-statement rows in DB.Queries.
const QueryIDPrefix = "prepared_"

type connKey struct{ pid, fd uint32 }

type stmt struct {
	known         bool
	text          []byte // original PREPARE text
	digest        string
	numParams     int
	types         []protocol.ParamType
	longData      bool
	missedPrepare bool

	// Empty schema means the database is unknown.
	schema      string
	schemaEpoch uint64
	key         uint64

	// executions while the text or the schema is still unknown
	pending   stats
	attempts  int
	slowRaw   []byte // payload of the slowest pending execution
	slowRawNs uint64
	slowTypes []protocol.ParamType
}

type stats struct {
	calls, errors uint64
	sumNs, maxNs  uint64
	first, last   time.Time
	hist          sparseHist
}

func (s *stats) add(durNs uint64, failed bool, now time.Time) {
	if s.hist == nil {
		s.hist = sparseHist{}
	}
	s.calls++
	if failed {
		s.errors++
	}
	s.sumNs += durNs
	if durNs > s.maxNs {
		s.maxNs = durNs
	}
	if s.first.IsZero() {
		s.first = now
	}
	s.last = now
	s.hist.add(durNs)
}

func (s *stats) merge(o *stats) {
	if o.calls == 0 {
		return
	}
	if s.hist == nil {
		s.hist = sparseHist{}
	}
	s.calls += o.calls
	s.errors += o.errors
	s.sumNs += o.sumNs
	if o.maxNs > s.maxNs {
		s.maxNs = o.maxNs
	}
	if s.first.IsZero() || (!o.first.IsZero() && o.first.Before(s.first)) {
		s.first = o.first
	}
	if o.last.After(s.last) {
		s.last = o.last
	}
	for k, v := range o.hist {
		s.hist[k] += v
	}
}

type conn struct {
	schema           string
	schemaKnown      bool
	caps             uint32
	capsKnown        bool
	opaque           bool
	schemaEpoch      uint64
	pendingTruncated bool
	pendingCmd       uint8
	pendingReq       []byte
	stmts            map[uint32]*stmt
}

type example struct {
	durNs uint64
	sql   string
}

type entry struct {
	schema string
	digest string
	st     stats
	slow   example
}

// Aggregator is safe for concurrent use.
type Aggregator struct {
	mu      sync.Mutex
	now     func() time.Time
	since   time.Time
	conns   map[connKey]*conn
	digests map[uint64]*entry

	hist            sparseHist
	histCount       uint64
	histSumNs       uint64
	opaque          map[connKey]struct{}
	opaqueSeen      uint64
	tls             map[connKey]struct{}
	lostCompletions uint64
	lostRequests    uint64
	buf             []byte
}

// NewAggregator returns an empty aggregator.
func NewAggregator() *Aggregator {
	return newAggregator(time.Now)
}

func newAggregator(now func() time.Time) *Aggregator {
	return &Aggregator{
		now:     now,
		since:   now(),
		conns:   map[connKey]*conn{},
		digests: map[uint64]*entry{},
		hist:    sparseHist{},
		opaque:  map[connKey]struct{}{},
		tls:     map[connKey]struct{}{},
		buf:     make([]byte, 0, 4096),
	}
}

// SetLostEvents records cumulative completion and request losses in the ring buffer.
func (a *Aggregator) SetLostEvents(completions, requests uint64) {
	a.mu.Lock()
	a.lostCompletions = completions
	a.lostRequests = requests
	a.mu.Unlock()
}

func (a *Aggregator) conn(k connKey) *conn {
	c := a.conns[k]
	if c == nil {
		c = &conn{stmts: map[uint32]*stmt{}}
		a.conns[k] = c
	}
	return c
}

// Handle processes one event.
func (a *Aggregator) Handle(ev Event) {
	a.mu.Lock()
	defer a.mu.Unlock()
	k := connKey{ev.PID, ev.FD}
	switch ev.Type {
	case EvConnNew:
		a.dropConn(k)
		a.conns[k] = &conn{stmts: map[uint32]*stmt{}}
	case EvConnClose:
		a.dropConn(k)
	case EvOpaque:
		c := a.conn(k)
		if !c.opaque {
			c.opaque = true
			a.opaque[k] = struct{}{}
			a.opaqueSeen++
		}
	case EvTLS:
		a.conn(k)
		a.tls[k] = struct{}{}
	case EvHandshake:
		a.handshake(k, ev.Payload)
	case EvRequest:
		a.request(k, ev)
	case EvComplete:
		a.complete(k, ev)
	}
}

func (a *Aggregator) dropConn(k connKey) {
	c := a.conns[k]
	if c != nil {
		// Executions of statements that were never resolved go to the
		// unknown row instead of being lost.
		for _, s := range c.stmts {
			a.flushPending(c, s, true)
		}
	}
	delete(a.conns, k)
	delete(a.opaque, k)
	delete(a.tls, k)
}

func (a *Aggregator) handshake(k connKey, p []byte) {
	c := &conn{stmts: map[uint32]*stmt{}}
	a.conns[k] = c
	r, err := protocol.ParseHandshakeResponse(p)
	if err != nil {
		return
	}
	c.caps, c.capsKnown = r.Capabilities, true
	if r.SSLRequest || r.Capabilities&(protocol.ClientCompress|protocol.ClientZstdCompression) != 0 {
		c.opaque = true
		if _, ok := a.opaque[k]; !ok {
			a.opaque[k] = struct{}{}
			a.opaqueSeen++
		}
		return
	}
	c.schema, c.schemaKnown = schemaOrNull(r.DB), true
}

func schemaOrNull(s string) string {
	if s == "" {
		return "NULL"
	}
	return s
}

func (a *Aggregator) request(k connKey, ev Event) {
	c := a.conn(k)
	if len(ev.Payload) == 0 {
		return
	}
	switch ev.Payload[0] {
	case protocol.ComStmtClose:
		if id, ok := protocol.StmtID(ev.Payload); ok {
			if s := c.stmts[id]; s != nil {
				a.flushPending(c, s, true)
			}
			delete(c.stmts, id)
		}
		return
	case protocol.ComStmtSendLongData:
		if id, ok := protocol.StmtID(ev.Payload); ok {
			s := c.stmts[id]
			if s == nil {
				s = &stmt{missedPrepare: true, schemaEpoch: c.schemaEpoch}
				c.stmts[id] = s
			}
			s.longData = true
		}
		return
	case protocol.ComQuit:
		a.dropConn(k)
		return
	}
	c.pendingTruncated = ev.Truncated
	c.pendingCmd = ev.Payload[0]
	c.pendingReq = append(c.pendingReq[:0], ev.Payload...)
}

func (a *Aggregator) complete(k connKey, ev Event) {
	now := a.now()
	failed := ev.Status != 0
	if ev.Cmd == protocol.ComQuery || ev.Cmd == protocol.ComStmtExecute {
		a.hist.add(ev.DurationNs)
		a.histCount++
		a.histSumNs += ev.DurationNs
	}
	c := a.conn(k)
	var req []byte
	if c.pendingCmd == ev.Cmd {
		req = c.pendingReq
	}
	c.pendingCmd = 0
	switch ev.Cmd {
	case protocol.ComInitDB:
		if !failed {
			c.schemaEpoch++
			c.schema, c.schemaKnown = "", false
			if len(req) > 1 && !c.pendingTruncated {
				c.schema, c.schemaKnown = string(req[1:]), true
			}
		}
	case protocol.ComQuery:
		if !failed && len(req) > 1 {
			if q, err := protocol.QueryText(req, c.caps, c.capsKnown); err == nil {
				if db := protocol.UseSchema(q); db != "" {
					c.schemaEpoch++
					c.schema, c.schemaKnown = db, !c.pendingTruncated
				}
			}
		}
	case protocol.ComChangeUser, protocol.ComResetConnection:
		if !failed {
			for _, s := range c.stmts {
				a.flushPending(c, s, true)
			}
			c.stmts = map[uint32]*stmt{}
			c.schemaEpoch++
			c.schemaKnown = false
		}
	case protocol.ComStmtPrepare:
		if !failed {
			var text []byte
			if len(req) > 1 {
				text = req[1:]
			}
			a.prepare(c, ev.StmtID, int(ev.NumParams), text)
		}
	case protocol.ComStmtExecute:
		a.execute(c, ev, req, failed, now)
	}
}

func (a *Aggregator) prepare(c *conn, id uint32, numParams int, text []byte) {
	s := &stmt{schemaEpoch: c.schemaEpoch, numParams: numParams}
	if c.schemaKnown {
		s.schema = c.schema
	}
	if !c.pendingTruncated && len(text) > 0 && len(text) <= maxStmtText {
		a.setText(s, text)
	}
	if old := c.stmts[id]; old != nil {
		a.flushPending(c, old, true)
	}
	c.stmts[id] = s
}

func (a *Aggregator) setText(s *stmt, text []byte) {
	s.known = true
	s.text = append([]byte(nil), text...)
	a.buf = digest.Normalize(a.buf[:0], s.text)
	s.digest = string(a.buf)
}

func (a *Aggregator) execute(c *conn, ev Event, req []byte, failed bool, now time.Time) {
	id := ev.StmtID
	if id == 0 && len(req) >= 5 {
		id, _ = protocol.StmtID(req)
	}
	s := c.stmts[id]
	if s == nil && failed {
		// A failed execution with no known statement may refer to a closed ID.
		a.special(unknownKey).st.add(ev.DurationNs, failed, now)
		return
	}
	if s == nil {
		s = &stmt{missedPrepare: true, schemaEpoch: c.schemaEpoch}
		c.stmts[id] = s
	}
	if (s.schema == "" && s.schemaEpoch != c.schemaEpoch) || (!s.known || s.schema == "") && s.attempts >= resolveAttempts {
		a.flushPending(c, s, true)
		s.longData = false
		a.special(unknownKey).st.add(ev.DurationNs, failed, now)
		return
	}
	if s.missedPrepare && !s.known {
		s.pending.add(ev.DurationNs, failed, now)
		if !s.longData && !c.pendingTruncated && len(req) > 0 && ev.DurationNs > s.slowRawNs {
			s.slowRawNs = ev.DurationNs
			s.slowRaw = append(s.slowRaw[:0], req...)
		}
		s.longData = false
		return
	}
	var entry *entry
	if s.known && s.schema != "" {
		entry = a.entryFor(s)
		entry.st.add(ev.DurationNs, failed, now)
	}
	cached := s.types
	canSample := !s.longData && !c.pendingTruncated
	if entry != nil {
		canSample = canSample && ev.DurationNs > entry.slow.durNs
	}
	if c.capsKnown && (entry == nil || !canSample) {
		s.types, _ = protocol.ExecuteTypes(req, s.numParams, cached, c.caps)
	} else {
		x, err := protocol.ParseExecute(req, s.numParams, cached, c.caps, c.capsKnown)
		s.types = x.Types
		if err == nil {
			if x.QueryAttributes {
				c.caps |= protocol.ClientQueryAttributes
			}
			c.capsKnown = true
			if entry != nil && canSample {
				recordExample(s, entry, x, ev.DurationNs)
			}
		}
	}
	if entry == nil {
		s.pending.add(ev.DurationNs, failed, now)
		if ev.DurationNs > s.slowRawNs && len(req) > 0 && canSample {
			s.slowRawNs = ev.DurationNs
			s.slowRaw = append(s.slowRaw[:0], req...)
			s.slowTypes = cached
		}
	}
	s.longData = false
}

// entryFor returns the digest entry of a resolved statement.
func (a *Aggregator) entryFor(s *stmt) *entry {
	if s.key == 0 {
		s.key = digestKey(s.schema, []byte(s.digest))
	}
	e := a.digests[s.key]
	if e == nil {
		if len(a.digests) >= MaxDigests {
			return a.special(otherKey)
		}
		e = &entry{schema: s.schema, digest: s.digest}
		a.digests[s.key] = e
	}
	return e
}

func (a *Aggregator) special(key uint64) *entry {
	e := a.digests[key]
	if e == nil {
		e = &entry{schema: "NULL"}
		a.digests[key] = e
	}
	return e
}

func recordExample(s *stmt, e *entry, x protocol.Execute, durNs uint64) {
	if sql, ok := digest.Substitute(s.text, x.Literals); ok {
		e.slow = example{durNs: durNs, sql: sql}
	}
}

// flushPending moves executions collected while a statement was unresolved
// to its digest entry, or to prepared_unknown when force is set and it is
// still unresolved.
func (a *Aggregator) flushPending(c *conn, s *stmt, force bool) {
	if s.pending.calls == 0 {
		return
	}
	var e *entry
	switch {
	case s.known && s.schema != "":
		e = a.entryFor(s)
	case force:
		e = a.special(unknownKey)
	default:
		return
	}
	e.st.merge(&s.pending)
	if s.known && s.schema != "" && s.slowRawNs > e.slow.durNs {
		if x, err := protocol.ParseExecute(s.slowRaw, s.numParams, s.slowTypes, c.caps, c.capsKnown); err == nil {
			recordExample(s, e, x, s.slowRawNs)
		}
	}
	s.pending = stats{}
	s.slowTypes = nil
	s.slowRaw = nil
	s.slowRawNs = 0
}

// Unresolved describes a connection that needs data from performance_schema.
type Unresolved struct {
	PID, FD    uint32
	NeedSchema bool
	StmtIDs    []uint32
	// Pointers identify the connection and statement lifetimes across the asynchronous lookup.
	connection  *conn
	statements  map[uint32]*stmt
	schemaEpoch uint64
}

// Unresolved lists connections with an unknown schema or statements whose
// text is unknown (prepared before the agent started).
func (a *Aggregator) Unresolved() []Unresolved {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []Unresolved
	for k, c := range a.conns {
		if c.opaque {
			continue
		}
		u := Unresolved{PID: k.pid, FD: k.fd, NeedSchema: !c.schemaKnown, connection: c, schemaEpoch: c.schemaEpoch, statements: map[uint32]*stmt{}}
		for id, s := range c.stmts {
			if s.pending.calls == 0 {
				continue
			}
			u.statements[id] = s
			if !s.known {
				u.StmtIDs = append(u.StmtIDs, id)
			}
		}
		if len(u.statements) > 0 {
			out = append(out, u)
		}
	}
	return out
}

// Resolution is what the resolver found for one connection.
type Resolution struct {
	Unresolved
	// Found is false when the connection is unknown to performance_schema.
	Found     bool
	Schema    string // "" if unknown
	StmtTexts map[uint32]string
}

// ApplyResolutions applies resolver results and gives up on statements that
// stayed unknown for too long.
func (a *Aggregator) ApplyResolutions(rs []Resolution) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, r := range rs {
		c := a.conns[connKey{r.PID, r.FD}]
		if c == nil || c != r.connection {
			continue
		}
		if r.Found && r.schemaEpoch == c.schemaEpoch && !c.schemaKnown {
			c.schema, c.schemaKnown = schemaOrNull(r.Schema), true
		}
		for id, s := range r.statements {
			if c.stmts[id] != s {
				continue
			}
			if s.missedPrepare && s.schema == "" && s.schemaEpoch == c.schemaEpoch && r.schemaEpoch == c.schemaEpoch && r.Found {
				// Performance Schema exposes the connection's current database.
				s.schema = schemaOrNull(r.Schema)
			} else if !s.missedPrepare && s.schema == "" && s.schemaEpoch == c.schemaEpoch && c.schemaKnown {
				s.schema = c.schema
			}
			if text := r.StmtTexts[id]; !s.known && len(text) > 0 && len(text) <= maxStmtText {
				a.setText(s, []byte(text))
				if s.missedPrepare {
					s.numParams = digest.CountPlaceholders(s.text)
				}
			}
			if s.known && s.schema != "" {
				a.flushPending(c, s, false)
				continue
			}
			s.attempts++
			if s.attempts >= resolveAttempts {
				a.flushPending(c, s, true)
			}
		}
	}
}

// Row is one prepared digest prepared for the payload.
type Row struct {
	Key         uint64
	QueryID     string
	Schema      string
	Digest      string
	Calls       uint64
	Errors      uint64
	SumUs       uint64
	AvgUs       uint64
	MaxUs       uint64
	First, Last time.Time
	Example     string
	Histogram   map[string]uint64
}

// digestKey is the digest table key of a digest text in schema; the two
// values reserved for the special rows are moved out of the way.
func digestKey(schema string, digestText []byte) uint64 {
	key := digest.Hash(schema, digestText)
	if key == otherKey || key == unknownKey {
		key += 2
	}
	return key
}

// PreparedQueryID returns the query_id that DB.Queries rows carry for a
// prepared statement with this text, prepared on a connection whose default
// database is schema ("" when the connection has none).
func PreparedQueryID(schema, sql string) string {
	return queryID(digestKey(schemaOrNull(schema), digest.Normalize(nil, []byte(sql))))
}

func queryID(key uint64) string {
	switch key {
	case otherKey:
		return QueryIDPrefix + "other"
	case unknownKey:
		return QueryIDPrefix + "unknown"
	}
	var b [8]byte
	for i := 0; i < 8; i++ {
		b[i] = byte(key >> (56 - 8*i))
	}
	return QueryIDPrefix + hex.EncodeToString(b[:])
}

// Rows returns all digest rows. With hourly set, rows also carry the digest
// text, the latency histogram and the slowest execution since the previous
// hourly call; the examples are reset so that each hour has its own.
func (a *Aggregator) Rows(hourly bool) []Row {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]Row, 0, len(a.digests))
	for key, e := range a.digests {
		if e.st.calls == 0 {
			continue
		}
		r := Row{
			Key: key, QueryID: queryID(key), Schema: e.schema,
			Calls: e.st.calls, Errors: e.st.errors,
			SumUs: e.st.sumNs / 1000, MaxUs: e.st.maxNs / 1000,
			First: e.st.first, Last: e.st.last,
		}
		r.AvgUs = r.SumUs / r.Calls
		if hourly {
			r.Histogram = e.st.hist.export()
			r.Example = e.slow.sql
			r.Digest = e.digest
			e.slow = example{}
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SumUs > out[j].SumUs })
	return out
}

// HistogramSnapshot is the cumulative histogram of all statements.
type HistogramSnapshot struct {
	Buckets           map[string]uint64
	Count             uint64
	SumUs             uint64
	LostEvents        uint64
	LostRequestEvents uint64
	OpaqueConnections uint64
	TLSConnections    uint64
	Since             time.Time
}

// Histogram returns a snapshot of the global histogram.
func (a *Aggregator) Histogram() HistogramSnapshot {
	a.mu.Lock()
	defer a.mu.Unlock()
	return HistogramSnapshot{
		Buckets:           a.hist.export(),
		Count:             a.histCount,
		SumUs:             a.histSumNs / 1000,
		LostEvents:        a.lostCompletions,
		LostRequestEvents: a.lostRequests,
		OpaqueConnections: uint64(len(a.opaque)),
		TLSConnections:    uint64(len(a.tls)),
		Since:             a.since,
	}
}
