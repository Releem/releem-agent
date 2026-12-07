package mysql

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Releem/mysqlconfigurer/metrics/mysql/querycollect"
	"github.com/Releem/mysqlconfigurer/models"
)

func metricsWithVersion(v, full string) *models.Metrics {
	m := &models.Metrics{}
	m.DB.Info = models.MetricGroupValue{"Version": v}
	m.DB.Conf.Variables = models.MetricGroupValue{"version": full}
	return m
}

func TestUnsupportedVersion(t *testing.T) {
	ok := []string{"8.4.13", "5.7.44-log", "8.0.36-28", "10.11.6-MariaDB-0+deb12u1", "11.4.2-MariaDB", "9.6.0"}
	bad := []string{"5.6.51", "10.3.39-MariaDB", "garbage"}
	for _, v := range ok {
		if r := unsupportedVersion(v); r != "" {
			t.Errorf("%s: unexpected %q", v, r)
		}
	}
	for _, v := range bad {
		if unsupportedVersion(v) == "" {
			t.Errorf("%s: expected unsupported", v)
		}
	}
}

func TestIsLocalHost(t *testing.T) {
	for _, h := range []string{"", "127.0.0.1", "localhost", "::1", "/var/run/mysqld/mysqld.sock"} {
		if !isLocalHost(h) {
			t.Errorf("%q should be local", h)
		}
	}
	if isLocalHost("db.example.com") || isLocalHost("203.0.113.7") {
		t.Error("remote host reported as local")
	}
}

func TestPreparedDigestFilterAndRows(t *testing.T) {
	m84 := metricsWithVersion("8.4.13", "8.4.13")
	m96 := metricsWithVersion("9.6.0", "9.6.0")
	maria := metricsWithVersion("11.8.1", "11.8.1-MariaDB")

	querycollect.SetActive(nil)
	if preparedDigestFilter(m96) != "" {
		t.Error("no filter without eBPF")
	}
	// Without eBPF no prepared rows are produced and the database is not queried.
	if rows := querycollect.PreparedRowsHourly(); rows != nil {
		t.Errorf("performance_schema mode: got %d prepared rows, want none", len(rows))
	}

	querycollect.SetActive(querycollect.NewAggregator())
	defer querycollect.SetActive(nil)
	if preparedDigestFilter(m84) != "" || preparedDigestFilter(maria) != "" {
		t.Error("filter only on MySQL 9.6+")
	}
	if f := preparedDigestFilter(m96); !strings.Contains(f, "NOT LIKE 'EXECUTE %'") {
		t.Errorf("filter %q", f)
	}
}

func TestReaderFailureAndShutdownShareCleanup(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errs := make(chan error, 1)
	releasing := make(chan struct{})
	finished := make(chan struct{})
	logged := make(chan struct{})
	var releases atomic.Int32
	stop := watchQueryTracer(ctx, errs, func() {
		releases.Add(1)
		close(releasing)
		cancel()
		<-finished
	}, func(string, ...interface{}) { close(logged) })
	errs <- errors.New("reader failed")
	select {
	case <-releasing:
	case <-time.After(time.Second):
		t.Fatal("reader did not stop collection")
	}
	stopped := make(chan struct{})
	go func() { stop(); close(stopped) }()
	close(finished)
	<-stopped
	<-logged
	if releases.Load() != 1 {
		t.Fatal(releases.Load())
	}
}

func TestQueryCollectionRefreshReattachesAfterDatabaseRestart(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	first := queryTarget{pid: 42, startTime: 100}
	restarted := queryTarget{pid: 42, startTime: 200}
	target := first
	var lookupErr error
	finds, starts, stops := 0, 0, 0
	collection := queryCollection{
		find: func(context.Context) (queryTarget, error) {
			finds++
			return target, lookupErr
		},
		attach: func(_ context.Context, _ queryTarget) (*querycollect.Aggregator, func(), error) {
			starts++
			agg := querycollect.NewAggregator()
			querycollect.SetActive(agg)
			return agg, func() { querycollect.ClearActive(agg); stops++ }, nil
		},
		warnf: t.Logf,
	}
	t.Cleanup(collection.close)
	check := func(wantFinds, wantStarts, wantStops int) {
		t.Helper()
		collection.refresh(ctx)
		if finds != wantFinds || starts != wantStarts || stops != wantStops {
			t.Fatalf("finds/starts/stops = %d/%d/%d, want %d/%d/%d", finds, starts, stops, wantFinds, wantStarts, wantStops)
		}
	}
	check(1, 1, 0)
	original := querycollect.Active()
	check(2, 1, 0)
	if querycollect.Active() != original {
		t.Fatal("unchanged database lost its aggregator")
	}
	target = restarted
	check(3, 2, 1)
	if querycollect.Active() == nil || querycollect.Active() == original {
		t.Fatal("restarted database did not get a fresh aggregator")
	}
	lookupErr = errors.New("database unavailable")
	check(4, 2, 2)
	if querycollect.Active() != nil {
		t.Fatal("stale tracer still active")
	}
	lookupErr = nil
	check(5, 3, 2)
	// A fatal ring reader error clears the active aggregator.
	querycollect.ClearActive(querycollect.Active())
	check(6, 4, 3)
	cancel()
	collection.close()
	check(6, 4, 4)
}
