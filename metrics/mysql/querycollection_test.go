package mysql

import (
	"context"
	"strings"
	"testing"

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
	if rows := querycollect.PreparedRowsHourly(context.Background(), nil, t.Logf); rows != nil {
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
