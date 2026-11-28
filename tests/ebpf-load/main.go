// Command ebpf-load generates MySQL load with real binary-protocol prepared
// statements (go-sql-driver with interpolateParams=false) over TCP and/or a
// unix socket, to test the eBPF query collector.
//
//	ebpf-load -dsn 'user:pass@tcp(127.0.0.1:3306)/test' -duration 60s -conns 4
//	ebpf-load -dsn 'user:pass@unix(/var/run/mysqld/mysqld.sock)/test' -hold 5m
//
// With -hold the statements are prepared first and executed only after the
// hold time, so the collector can be started in between (statements prepared
// before the agent started).
package main

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"log"
	"math/rand"
	"sync"
	"sync/atomic"
	"time"

	_ "github.com/go-sql-driver/mysql"
)

var statements = []string{
	"SELECT id, name, total FROM ebpf_load WHERE id = ?",
	"SELECT COUNT(*) FROM ebpf_load WHERE total > ? AND name LIKE ?",
	"UPDATE ebpf_load SET total = total + ? WHERE id = ?",
	"SELECT id FROM ebpf_load WHERE id IN (?, ?, ?) ORDER BY id",
	"SELECT SLEEP(?)",
}

func main() {
	dsn := flag.String("dsn", "", "go-sql-driver DSN (interpolateParams is forced off)")
	duration := flag.Duration("duration", 30*time.Second, "how long to run")
	conns := flag.Int("conns", 4, "parallel connections")
	hold := flag.Duration("hold", 0, "prepare, wait this long, then execute")
	setup := flag.Bool("setup", true, "create and fill the ebpf_load table")
	flag.Parse()
	if *dsn == "" {
		log.Fatal("-dsn is required")
	}
	db, err := sql.Open("mysql", *dsn+sep(*dsn)+"interpolateParams=false&parseTime=true")
	if err != nil {
		log.Fatal(err)
	}
	db.SetMaxOpenConns(*conns)
	ctx := context.Background()
	if *setup {
		mustExec(db, "CREATE TABLE IF NOT EXISTS ebpf_load (id INT PRIMARY KEY, name VARCHAR(64), total DECIMAL(12,2), created DATETIME)")
		mustExec(db, "INSERT IGNORE INTO ebpf_load SELECT seq, CONCAT('name', seq), seq * 1.5, NOW() FROM (SELECT a.n + b.n * 10 + c.n * 100 + 1 AS seq FROM "+
			"(SELECT 0 n UNION SELECT 1 UNION SELECT 2 UNION SELECT 3 UNION SELECT 4 UNION SELECT 5 UNION SELECT 6 UNION SELECT 7 UNION SELECT 8 UNION SELECT 9) a, "+
			"(SELECT 0 n UNION SELECT 1 UNION SELECT 2 UNION SELECT 3 UNION SELECT 4 UNION SELECT 5 UNION SELECT 6 UNION SELECT 7 UNION SELECT 8 UNION SELECT 9) b, "+
			"(SELECT 0 n UNION SELECT 1 UNION SELECT 2 UNION SELECT 3 UNION SELECT 4 UNION SELECT 5 UNION SELECT 6 UNION SELECT 7 UNION SELECT 8 UNION SELECT 9) c) s")
	}

	var execs atomic.Int64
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
			if *hold > 0 {
				log.Printf("conn %d: statements prepared, holding %s", w, *hold)
				time.Sleep(*hold)
			}
			r := rand.New(rand.NewSource(int64(w)))
			deadline := time.Now().Add(*duration)
			for time.Now().Before(deadline) {
				var err error
				switch n := r.Intn(100); {
				case n < 50:
					var id int
					var name string
					var total float64
					err = stmts[0].QueryRowContext(ctx, r.Intn(1000)+1).Scan(&id, &name, &total)
				case n < 70:
					var cnt int
					err = stmts[1].QueryRowContext(ctx, r.Float64()*1000, "name1%").Scan(&cnt)
				case n < 85:
					_, err = stmts[2].ExecContext(ctx, 1, r.Intn(1000)+1)
				case n < 99:
					var rows *sql.Rows
					rows, err = stmts[3].QueryContext(ctx, r.Intn(1000)+1, r.Intn(1000)+1, r.Intn(1000)+1)
					if err == nil {
						for rows.Next() {
						}
						rows.Close()
					}
				default:
					var v int
					err = stmts[4].QueryRowContext(ctx, 0.02).Scan(&v)
				}
				if err != nil && err != sql.ErrNoRows {
					log.Printf("conn %d: %v", w, err)
				}
				execs.Add(1)
			}
		}(w)
	}
	wg.Wait()
	fmt.Printf("executions: %d\n", execs.Load())
}

func sep(dsn string) string {
	for i := 0; i < len(dsn); i++ {
		if dsn[i] == '?' {
			return "&"
		}
	}
	return "?"
}

func mustExec(db *sql.DB, q string) {
	if _, err := db.Exec(q); err != nil {
		log.Fatalf("%s: %v", q, err)
	}
}
