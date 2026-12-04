// Command ebpf-load generates MySQL load with real binary-protocol prepared
// statements (go-sql-driver with interpolateParams=false) over TCP, TLS or a
// unix socket, to test the eBPF query collector.
//
//	ebpf-load -dsn 'user:pass@tcp(127.0.0.1:3306)/test' -duration 60s -conns 4
//	ebpf-load -dsn 'user:pass@unix(/var/run/mysqld/mysqld.sock)/test' -hold 5m
//	EBPF_LOAD_PASSWORD=... ebpf-load -user releem -net tcp -addr 127.0.0.1:3306 \
//	    -tls skip-verify -mode select -tag tls1 -qps 50 -duration 5m
//
// -mode table (default) creates and fills the ebpf_load table in the DSN
// database and runs reads and updates on it. -mode select runs statements
// that use no table, so it needs no privileges beyond connecting and writes
// nothing (no binlog), which makes it safe on production servers.
//
// With -hold the statements are prepared first and executed only after the
// hold time, so the collector can be started in between (statements prepared
// before the agent started).
//
// At the end it prints, per statement, the query_id the agent reports for it
// in DB.Queries and the number of executions, plus the server-wide
// Com_stmt_execute delta, so the counts can be compared with what the agent
// sent.
package main

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"log"
	"math"
	"math/rand"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Releem/mysqlconfigurer/metrics/mysql/querycollect"
	"github.com/go-sql-driver/mysql"
)

var tableStatements = []string{
	"SELECT id, name, total FROM ebpf_load WHERE id = ?",
	"SELECT COUNT(*) FROM ebpf_load WHERE total > ? AND name LIKE ?",
	"UPDATE ebpf_load SET total = total + ? WHERE id = ?",
	"SELECT id FROM ebpf_load WHERE id IN (?, ?, ?) ORDER BY id",
	"SELECT SLEEP(?)",
}

// selectStatements use no table; %s is the tag, so that each run and
// transport gets its own digests.
var selectStatements = []string{
	"SELECT ? + 0 AS releem_ebpf_%s_a",
	"SELECT CONCAT(?, '-', ?) AS releem_ebpf_%s_b",
	"SELECT ? * ? AS releem_ebpf_%s_c",
	"SELECT ? IN (?, ?, ?) AS releem_ebpf_%s_d",
	"SELECT SLEEP(?) AS releem_ebpf_%s_e",
}

type counters struct{ execs, errs atomic.Int64 }

func main() {
	dsn := flag.String("dsn", "", "go-sql-driver DSN; instead of -user/-net/-addr/-db")
	user := flag.String("user", "", "MySQL user (password from EBPF_LOAD_PASSWORD)")
	network := flag.String("net", "tcp", "tcp or unix")
	addr := flag.String("addr", "127.0.0.1:3306", "host:port, or the socket path with -net unix")
	dbName := flag.String("db", "", "default database (required for -mode table)")
	tlsMode := flag.String("tls", "false", "false, true, skip-verify or preferred")
	mode := flag.String("mode", "table", "table or select (no table, read-only)")
	tag := flag.String("tag", "load", "marker in -mode select statements: letters, digits, _")
	duration := flag.Duration("duration", 30*time.Second, "how long to run")
	conns := flag.Int("conns", 4, "parallel connections")
	qps := flag.String("qps", "0", "total executions per second over all connections (0: as fast as possible)")
	hold := flag.Duration("hold", 0, "prepare, wait this long, then execute")
	startFile := flag.String("start-file", "", "after preparing all connections, wait up to -hold for this file before executing")
	setup := flag.Bool("setup", true, "-mode table: create and fill the ebpf_load table")
	printSQL := flag.String("print", "", "run this query, print the first column of the first row and exit")
	flag.Parse()
	interval, err := executionInterval(*qps, *conns)
	if err != nil {
		log.Fatal(err)
	}
	if *duration <= 0 || *hold < 0 || (*startFile != "" && *hold <= 0) {
		log.Fatal("invalid duration or hold")
	}

	cfg, err := config(*dsn, *user, *network, *addr, *dbName, *tlsMode)
	if err != nil {
		log.Fatal(err)
	}
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		log.Fatal(err)
	}
	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(*conns)
	db.SetMaxIdleConns(*conns)
	ctx := context.Background()

	if *printSQL != "" {
		fmt.Println(queryString(ctx, db, *printSQL))
		return
	}

	var statements []string
	switch *mode {
	case "table":
		statements = tableStatements
		if *setup {
			setupTable(db)
		}
	case "select":
		for _, c := range *tag {
			if !(c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z') {
				log.Fatalf("-tag %q: only letters, digits and _", *tag)
			}
		}
		for _, s := range selectStatements {
			statements = append(statements, fmt.Sprintf(s, *tag))
		}
	default:
		log.Fatalf("-mode %q: table or select", *mode)
	}

	version := queryString(ctx, db, "SELECT VERSION()")
	cipher := sessionStatus(ctx, db, "Ssl_cipher")
	before := globalStatus(ctx, db)

	stats := make([]counters, len(statements))
	var prepared sync.WaitGroup
	prepared.Add(*conns)
	var started time.Time
	var startOnce sync.Once
	var wg sync.WaitGroup
	for w := 0; w < *conns; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			c, err := db.Conn(ctx)
			if err != nil {
				log.Fatal(err)
			}
			defer c.Close()
			stmts := make([]*sql.Stmt, len(statements))
			for i, q := range statements {
				if stmts[i], err = c.PrepareContext(ctx, q); err != nil {
					log.Fatalf("prepare %q: %v", q, err)
				}
			}
			prepared.Done()
			prepared.Wait()
			startOnce.Do(func() {
				if *startFile != "" {
					log.Print("all connections prepared; waiting for release")
					if err := awaitRelease(*startFile, *hold); err != nil {
						log.Fatal(err)
					}
				} else if *hold > 0 {
					log.Printf("all connections prepared, holding %s", *hold)
					time.Sleep(*hold)
				}
				started = time.Now()
			})
			r := rand.New(rand.NewSource(time.Now().UnixNano() + int64(w)))
			deadline := time.Now().Add(*duration)
			next := time.Now()
			for time.Now().Before(deadline) {
				if interval > 0 {
					next = next.Add(interval)
					if !next.Before(deadline) {
						time.Sleep(time.Until(deadline))
						break
					}
					if d := time.Until(next); d > 0 {
						time.Sleep(d)
					}
				}
				i, err := execOne(ctx, *mode, stmts, r)
				stats[i].execs.Add(1)
				if err != nil && err != sql.ErrNoRows {
					stats[i].errs.Add(1)
					log.Printf("conn %d: %v", w, err)
				}
			}
		}(w)
	}
	wg.Wait()
	finished := time.Now()
	after := globalStatus(ctx, db)
	report(cfg, *mode, version, cipher, statements, stats, started, finished, before, after)
}

func executionInterval(input string, conns int) (time.Duration, error) {
	qps, err := strconv.ParseFloat(input, 64)
	if err != nil || conns < 1 || math.IsNaN(qps) || math.IsInf(qps, 0) || qps < 0 {
		return 0, fmt.Errorf("invalid -qps or -conns")
	}
	if qps == 0 {
		significand, _, _ := strings.Cut(strings.ToLower(input), "e")
		if strings.Trim(significand, "+-.0") != "" {
			return 0, fmt.Errorf("QPS underflows timer range")
		}
		return 0, nil
	} // Explicit unlimited mode in the standalone generator.
	ns := float64(conns) * float64(time.Second) / qps
	if ns < 1 || ns >= float64(math.MaxInt64) {
		return 0, fmt.Errorf("QPS outside representable timer range")
	}
	return time.Duration(ns), nil
}

func awaitRelease(path string, hold time.Duration) error {
	deadline := time.Now().Add(hold)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return nil
		} else if !os.IsNotExist(err) {
			return err
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("restart hold expired before release")
}

func config(dsn, user, network, addr, dbName, tlsMode string) (*mysql.Config, error) {
	if dsn == "" {
		if user == "" {
			return nil, fmt.Errorf("-dsn or -user is required")
		}
		c := mysql.NewConfig()
		c.User = user
		c.Passwd = os.Getenv("EBPF_LOAD_PASSWORD")
		c.Net = network
		c.Addr = addr
		c.DBName = dbName
		c.TLSConfig = tlsMode
		// Parsing the formatted DSN applies TLSConfig.
		dsn = c.FormatDSN()
	}
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		return nil, err
	}
	// Real COM_STMT_PREPARE/COM_STMT_EXECUTE, not client-side interpolation.
	cfg.InterpolateParams = false
	cfg.ParseTime = true
	return cfg, nil
}

// execOne runs one random statement (the same mix in both modes) and
// returns its index.
func execOne(ctx context.Context, mode string, stmts []*sql.Stmt, r *rand.Rand) (int, error) {
	table := mode == "table"
	switch n := r.Intn(100); {
	case n < 50:
		if table {
			var id int
			var name string
			var total float64
			return 0, stmts[0].QueryRowContext(ctx, r.Intn(1000)+1).Scan(&id, &name, &total)
		}
		var v int64
		return 0, stmts[0].QueryRowContext(ctx, r.Intn(1000)).Scan(&v)
	case n < 70:
		if table {
			var cnt int
			return 1, stmts[1].QueryRowContext(ctx, r.Float64()*1000, "name1%").Scan(&cnt)
		}
		var v string
		return 1, stmts[1].QueryRowContext(ctx, "releem", r.Intn(1000)).Scan(&v)
	case n < 85:
		if table {
			_, err := stmts[2].ExecContext(ctx, 1, r.Intn(1000)+1)
			return 2, err
		}
		var v float64
		return 2, stmts[2].QueryRowContext(ctx, r.Float64(), r.Intn(100)).Scan(&v)
	case n < 99:
		args := []interface{}{r.Intn(1000) + 1, r.Intn(1000) + 1, r.Intn(1000) + 1}
		if !table {
			args = append(args, r.Intn(1000)+1)
		}
		rows, err := stmts[3].QueryContext(ctx, args...)
		if err == nil {
			for rows.Next() {
			}
			err = rows.Close()
		}
		return 3, err
	default:
		var v int
		return 4, stmts[4].QueryRowContext(ctx, 0.02).Scan(&v)
	}
}

func setupTable(db *sql.DB) {
	mustExec(db, "CREATE TABLE IF NOT EXISTS ebpf_load (id INT PRIMARY KEY, name VARCHAR(64), total DECIMAL(12,2), created DATETIME)")
	mustExec(db, "INSERT IGNORE INTO ebpf_load SELECT seq, CONCAT('name', seq), seq * 1.5, NOW() FROM (SELECT a.n + b.n * 10 + c.n * 100 + 1 AS seq FROM "+
		"(SELECT 0 n UNION SELECT 1 UNION SELECT 2 UNION SELECT 3 UNION SELECT 4 UNION SELECT 5 UNION SELECT 6 UNION SELECT 7 UNION SELECT 8 UNION SELECT 9) a, "+
		"(SELECT 0 n UNION SELECT 1 UNION SELECT 2 UNION SELECT 3 UNION SELECT 4 UNION SELECT 5 UNION SELECT 6 UNION SELECT 7 UNION SELECT 8 UNION SELECT 9) b, "+
		"(SELECT 0 n UNION SELECT 1 UNION SELECT 2 UNION SELECT 3 UNION SELECT 4 UNION SELECT 5 UNION SELECT 6 UNION SELECT 7 UNION SELECT 8 UNION SELECT 9) c) s")
}

var statusNames = []string{"Com_stmt_execute", "Com_stmt_prepare", "Com_stmt_close", "Ssl_accepts"}

func globalStatus(ctx context.Context, db *sql.DB) map[string]int64 {
	out := map[string]int64{}
	rows, err := db.QueryContext(ctx, "SHOW GLOBAL STATUS WHERE Variable_name IN ('"+strings.Join(statusNames, "','")+"')")
	if err != nil {
		log.Printf("SHOW GLOBAL STATUS: %v", err)
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var v int64
		if rows.Scan(&name, &v) == nil {
			out[name] = v
		}
	}
	return out
}

func sessionStatus(ctx context.Context, db *sql.DB, name string) string {
	var n, v sql.NullString
	if err := db.QueryRowContext(ctx, "SHOW SESSION STATUS LIKE '"+name+"'").Scan(&n, &v); err != nil {
		return ""
	}
	return v.String
}

func queryString(ctx context.Context, db *sql.DB, q string) string {
	var v sql.NullString
	if err := db.QueryRowContext(ctx, q).Scan(&v); err != nil {
		log.Fatalf("%s: %v", q, err)
	}
	return v.String
}

func report(cfg *mysql.Config, mode, version, cipher string, statements []string, stats []counters,
	started, finished time.Time, before, after map[string]int64) {
	transport := cfg.Net
	if cipher != "" {
		transport += " TLS (" + cipher + ")"
	}
	schema := cfg.DBName
	if schema == "" {
		schema = "NULL"
	}
	fmt.Printf("server:    %s\n", version)
	fmt.Printf("transport: %s %s, schema %s, mode %s\n", transport, cfg.Addr, schema, mode)
	fmt.Printf("window:    %s .. %s UTC\n", started.UTC().Format("2006-01-02 15:04:05"), finished.UTC().Format("2006-01-02 15:04:05"))
	fmt.Printf("%-26s %10s %7s  %s\n", "query_id", "executions", "errors", "statement")
	var total int64
	ids := make([]string, len(statements))
	for i, s := range statements {
		ids[i] = querycollect.PreparedQueryID(cfg.DBName, s)
		e, er := stats[i].execs.Load(), stats[i].errs.Load()
		total += e
		fmt.Printf("%-26s %10d %7d  %s\n", ids[i], e, er, s)
	}
	fmt.Printf("total executions: %d\n", total)
	for _, n := range statusNames {
		if b, ok := before[n]; ok {
			fmt.Printf("server %s delta (all clients): %d\n", n, after[n]-b)
		}
	}
	fmt.Printf("query_ids: '%s'\n", strings.Join(ids, "','"))
}

func mustExec(db *sql.DB, q string) {
	if _, err := db.Exec(q); err != nil {
		log.Fatalf("%s: %v", q, err)
	}
}
