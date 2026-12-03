//go:build linux

// Command ebpf-trace runs the eBPF query collector without the agent and
// prints what it aggregates. It is a debugging tool for the test bench:
//
//	sudo ebpf-trace -interval 10s -dsn 'user:pass@tcp(127.0.0.1:3306)/'
package main

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"time"

	"github.com/Releem/mysqlconfigurer/metrics/mysql/ebpf"
	"github.com/Releem/mysqlconfigurer/metrics/mysql/querycollect"
	driver "github.com/go-sql-driver/mysql"
)

func main() {
	interval := flag.Duration("interval", 10*time.Second, "print interval")
	port := flag.Int("port", 3306, "mysqld port used to pick the process")
	dsn := flag.String("dsn", "", "DSN for resolving pre-existing statements (optional)")
	tls := flag.Bool("tls", false, "parse TLS connections through libssl uprobes")
	pidFlag := flag.Uint("pid", 0, "trace this mysqld pid instead of looking it up")
	flag.Parse()

	var db *sql.DB
	var socket string
	if *dsn != "" {
		cfg, err := driver.ParseDSN(*dsn)
		if err != nil {
			log.Fatal(err)
		}
		if cfg.Net == "unix" {
			socket = cfg.Addr
		}
		if db, err = sql.Open("mysql", *dsn); err != nil {
			log.Fatal(err)
		}
	}
	pid := uint32(*pidFlag)
	if pid == 0 {
		// With -dsn the process is found the way the agent finds it: by the
		// server side of the DSN's connection.
		var err error
		if pid, err = ebpf.FindMysqldPIDForConn(context.Background(), db, *port, socket); err != nil {
			log.Fatal(err)
		}
	}
	agg := querycollect.NewAggregator()
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	tr, err := ebpf.Start(ctx, agg, ebpf.Options{PID: pid, ExcludePorts: []uint16{33060, 33061}, TLS: *tls, Logf: log.Printf})
	if err != nil {
		log.Fatal(err)
	}
	defer tr.Close()
	log.Printf("tracing mysqld pid %d", pid)
	if db != nil {
		go querycollect.RunResolver(ctx, agg, func() *sql.DB { return db }, 5*time.Second, log.Printf)
	}
	t := time.NewTicker(*interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case err := <-tr.Err:
			log.Fatal(err)
		case <-t.C:
		}
		h := agg.Histogram()
		fmt.Printf("\n%s histogram: count=%d sum_us=%d lost=%d opaque=%d tls=%d buckets=%d\n",
			time.Now().Format(time.TimeOnly), h.Count, h.SumUs, h.LostEvents, h.OpaqueConnections, h.TLSConnections, len(h.Buckets))
		fmt.Printf("unresolved connections: %d\n", len(agg.Unresolved()))
		for _, r := range agg.Rows(true) {
			fmt.Printf("  %s %-8s calls=%-8d avg_us=%-6d max_us=%-7d err=%d\n    digest: %s\n    example: %s\n",
				r.QueryID, r.Schema, r.Calls, r.AvgUs, r.MaxUs, r.Errors, r.Digest, r.Example)
		}
	}
}
