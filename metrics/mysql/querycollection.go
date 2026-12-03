package mysql

import (
	"context"
	"database/sql"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Releem/mysqlconfigurer/config"
	"github.com/Releem/mysqlconfigurer/metrics/mysql/ebpf"
	"github.com/Releem/mysqlconfigurer/metrics/mysql/querycollect"
	"github.com/Releem/mysqlconfigurer/models"
	"github.com/Releem/mysqlconfigurer/utils"
	logging "github.com/google/logger"
	"github.com/hashicorp/go-version"
)

// StartQueryCollection starts eBPF query collection when it is enabled in
// the configuration and supported on this host. Otherwise it logs why and
// the agent keeps collecting from performance_schema. The returned function
// stops the tracer.
func StartQueryCollection(logger logging.Logger, cfg *config.Config) func() {
	noop := func() {}
	if !cfg.EbpfQueryCollection {
		logger.Info("Query collection: performance_schema (ebpf_query_collection is off)")
		return noop
	}
	if reason := ebpfUnsupportedReason(cfg, models.DB); reason != "" {
		logger.Warningf("Query collection: eBPF is not available (%s); using performance_schema", reason)
		return noop
	}
	port, _ := strconv.Atoi(cfg.MysqlPort)
	socket := ""
	if utils.IsPath(cfg.MysqlHost, logger) {
		socket = cfg.MysqlHost
		port = 0
	}
	findCtx, findCancel := context.WithTimeout(context.Background(), 10*time.Second)
	pid, err := ebpf.FindMysqldPIDForConn(findCtx, models.DB, port, socket)
	findCancel()
	if err != nil {
		logger.Warningf("Query collection: eBPF is not available (%v); using performance_schema", err)
		return noop
	}
	agg := querycollect.NewAggregator()
	ctx, cancel := context.WithCancel(context.Background())
	tr, err := ebpf.Start(ctx, agg, ebpf.Options{PID: pid, ExcludePorts: excludedPorts(models.DB), TLS: cfg.EbpfTls, Logf: logger.Infof})
	if err != nil {
		cancel()
		logger.Warningf("Query collection: starting eBPF failed (%v); using performance_schema", err)
		return noop
	}
	querycollect.SetActive(agg)
	logger.Infof("Query collection: eBPF tracer attached to mysqld pid %d", pid)

	resolverDone := make(chan struct{})
	go func() {
		defer close(resolverDone)
		querycollect.RunResolver(ctx, agg, func() *sql.DB { return models.DB }, 10*time.Second, logger.Warningf)
	}()
	return watchQueryTracer(ctx, tr.Err, func() {
		querycollect.ClearActive(agg)
		cancel()
		tr.Close()
		<-resolverDone
	}, logger.Errorf)
}

func watchQueryTracer(ctx context.Context, errs <-chan error, release func(), logf func(string, ...interface{})) func() {
	stop := sync.OnceFunc(release)
	go func() {
		select {
		case <-ctx.Done():
		case err := <-errs:
			stop()
			logf("Query collection: eBPF tracer stopped (%v); switching to performance_schema", err)
		}
	}()
	return stop
}

// ebpfUnsupportedReason returns why eBPF collection cannot run here, or "".
func ebpfUnsupportedReason(cfg *config.Config, db *sql.DB) string {
	if !ebpf.Supported {
		return ebpf.Check().Error()
	}
	if cfg.InstanceType != "" && cfg.InstanceType != "local" {
		return "instance_type is " + cfg.InstanceType + ", eBPF needs the database on the agent host"
	}
	if !isLocalHost(cfg.MysqlHost) {
		return "mysql_host " + cfg.MysqlHost + " is not local"
	}
	if db == nil {
		return "no database connection"
	}
	var v string
	if err := db.QueryRow("SELECT VERSION()").Scan(&v); err != nil {
		return "reading the server version failed: " + err.Error()
	}
	if reason := unsupportedVersion(v); reason != "" {
		return reason
	}
	if err := ebpf.Check(); err != nil {
		return err.Error()
	}
	return ""
}

func isLocalHost(h string) bool {
	if h == "" || strings.HasPrefix(h, "/") {
		return true
	}
	switch strings.ToLower(h) {
	case "localhost", "127.0.0.1", "::1":
		return true
	}
	if ip := net.ParseIP(h); ip != nil {
		addrs, err := net.InterfaceAddrs()
		if err == nil {
			for _, a := range addrs {
				if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip) {
					return true
				}
			}
		}
	}
	return false
}

// unsupportedVersion accepts MySQL/Percona 5.7+ and MariaDB 10.4+.
func unsupportedVersion(full string) string {
	num := full
	if i := strings.IndexAny(num, "-+ "); i >= 0 {
		num = num[:i]
	}
	v, err := version.NewVersion(num)
	if err != nil {
		return fmt.Sprintf("cannot parse server version %q", full)
	}
	min := "5.7"
	if strings.Contains(strings.ToLower(full), "mariadb") {
		min = "10.4"
	}
	if v.LessThan(version.Must(version.NewVersion(min))) {
		return fmt.Sprintf("server version %s is older than %s", full, min)
	}
	return ""
}

// excludedPorts are local ports of mysqld that do not speak the classic
// protocol: X Protocol and Group Replication.
func excludedPorts(db *sql.DB) []uint16 {
	ports := []uint16{33060, 33061}
	if db == nil {
		return ports
	}
	var p sql.NullInt64
	if err := db.QueryRow("SELECT @@mysqlx_port").Scan(&p); err == nil && p.Valid && p.Int64 > 0 && p.Int64 < 65536 {
		ports = append(ports, uint16(p.Int64))
	}
	var addr sql.NullString
	if err := db.QueryRow("SELECT @@group_replication_local_address").Scan(&addr); err == nil && addr.Valid {
		if _, portStr, err := net.SplitHostPort(addr.String); err == nil {
			if n, err := strconv.Atoi(portStr); err == nil && n > 0 && n < 65536 {
				ports = append(ports, uint16(n))
			}
		}
	}
	return ports
}

// serverVersionAtLeast reports whether the version in DB.Info is >= min.
func serverVersionAtLeast(metrics *models.Metrics, min string) bool {
	raw, _ := metrics.DB.Info["Version"].(string)
	if raw == "" {
		return false
	}
	if vars, ok := metrics.DB.Conf.Variables["version"].(string); ok && strings.Contains(strings.ToLower(vars), "mariadb") {
		return false
	}
	v, err := version.NewVersion(raw)
	if err != nil {
		return false
	}
	return !v.LessThan(version.Must(version.NewVersion(min)))
}

// preparedDigestFilter returns a WHERE clause for events_statements_summary_by_digest.
// MySQL 9.6+ also records binary prepared statements there, as
// "PREPARE/EXECUTE/DEALLOCATE <query>" digests; while eBPF reports them, they
// are dropped from the digest rows to avoid counting them twice.
func preparedDigestFilter(metrics *models.Metrics) string {
	if querycollect.Active() == nil || !serverVersionAtLeast(metrics, "9.6") {
		return ""
	}
	return " WHERE IFNULL(digest_text, '') NOT LIKE 'EXECUTE %' AND IFNULL(digest_text, '') NOT LIKE 'PREPARE %' AND IFNULL(digest_text, '') NOT LIKE 'DEALLOCATE %'"
}
