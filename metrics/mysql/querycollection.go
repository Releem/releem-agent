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

type queryTarget struct {
	pid       uint32
	startTime uint64
}

type queryCollection struct {
	mu        sync.Mutex
	find      func(context.Context) (queryTarget, error)
	attach    func(context.Context, queryTarget) (*querycollect.Aggregator, func(), error)
	warnf     func(string, ...interface{})
	target    queryTarget
	active    *querycollect.Aggregator
	stop      func()
	lastError string
}

type queryCollectionGatherer func()

func (g queryCollectionGatherer) GetMetrics(*models.Metrics) error {
	g()
	return nil
}

// StartQueryCollection starts the eBPF tracer and returns a gatherer that
// checks its target before each metrics collection, plus a shutdown function.
func StartQueryCollection(logger logging.Logger, cfg *config.Config) (models.MetricsGatherer, func()) {
	noop := func() {}
	if !cfg.EbpfQueryCollection {
		logger.Info("Query collection: performance_schema (ebpf_query_collection is off)")
		return nil, noop
	}
	if reason := ebpfHostUnsupportedReason(cfg); reason != "" {
		logger.Warningf("Query collection: eBPF is not available (%s); using performance_schema", reason)
		return nil, noop
	}
	port, _ := strconv.Atoi(cfg.MysqlPort)
	socket := ""
	if utils.IsPath(cfg.MysqlHost, logger) {
		socket = cfg.MysqlHost
		port = 0
	}
	collection := &queryCollection{
		find: func(ctx context.Context) (queryTarget, error) {
			if models.DB == nil {
				return queryTarget{}, fmt.Errorf("no database connection")
			}
			pid, err := ebpf.FindMysqldPIDForConn(ctx, models.DB, port, socket)
			if err != nil {
				return queryTarget{}, err
			}
			startTime, err := ebpf.ProcessStartTime(pid)
			return queryTarget{pid: pid, startTime: startTime}, err
		},
		attach: func(ctx context.Context, target queryTarget) (*querycollect.Aggregator, func(), error) {
			return attachQueryTracer(ctx, target, logger, cfg)
		},
		warnf: logger.Warningf,
	}
	ctx, cancel := context.WithCancel(context.Background())
	gatherer := queryCollectionGatherer(func() { collection.refresh(ctx) })
	gatherer()
	return gatherer, func() {
		cancel()
		collection.close()
	}
}

func (c *queryCollection) refresh(ctx context.Context) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ctx.Err() != nil {
		return
	}
	findCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	target, err := c.find(findCtx)
	cancel()
	if err == nil && target == c.target && c.active != nil && querycollect.Active() == c.active {
		return
	}
	c.stopActive()
	if err == nil && ctx.Err() == nil {
		c.active, c.stop, err = c.attach(ctx, target)
		if err == nil {
			c.target = target
		}
	}
	if err != nil && ctx.Err() == nil {
		if message := err.Error(); message != c.lastError {
			c.warnf("Query collection: eBPF is not available (%s); using performance_schema", message)
			c.lastError = message
		}
	} else {
		c.lastError = ""
	}
}

func (c *queryCollection) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stopActive()
}

func (c *queryCollection) stopActive() {
	if c.stop != nil {
		c.stop()
		c.stop = nil
		c.active = nil
	}
}

func attachQueryTracer(ctx context.Context, target queryTarget, logger logging.Logger, cfg *config.Config) (*querycollect.Aggregator, func(), error) {
	db := models.DB
	probeCtx, cancelProbe := context.WithTimeout(ctx, 10*time.Second)
	defer cancelProbe()
	var v string
	if err := db.QueryRowContext(probeCtx, "SELECT VERSION()").Scan(&v); err != nil {
		return nil, nil, fmt.Errorf("reading the server version: %w", err)
	}
	if reason := unsupportedVersion(v); reason != "" {
		return nil, nil, fmt.Errorf("%s", reason)
	}
	ports := excludedPorts(probeCtx, db)
	if err := probeCtx.Err(); err != nil {
		return nil, nil, err
	}

	agg := querycollect.NewAggregator()
	ctx, cancel := context.WithCancel(ctx)
	tr, err := ebpf.Start(ctx, agg, ebpf.Options{PID: target.pid, ExcludePorts: ports, TLS: cfg.EbpfTls, Logf: logger.Infof})
	if err != nil {
		cancel()
		return nil, nil, fmt.Errorf("starting eBPF: %w", err)
	}
	if startTime, err := ebpf.ProcessStartTime(target.pid); err != nil || startTime != target.startTime || ctx.Err() != nil {
		cancel()
		tr.Close()
		return nil, nil, fmt.Errorf("mysqld pid %d is no longer available for eBPF collection", target.pid)
	}
	querycollect.SetActive(agg)
	logger.Infof("Query collection: eBPF tracer attached to mysqld pid %d", target.pid)

	resolverDone := make(chan struct{})
	go func() {
		defer close(resolverDone)
		querycollect.RunResolver(ctx, agg, func() *sql.DB { return db }, 10*time.Second, logger.Warningf)
	}()
	stop := watchQueryTracer(ctx, tr.Err, func() {
		querycollect.ClearActive(agg)
		cancel()
		tr.Close()
		<-resolverDone
	}, logger.Errorf)
	return agg, stop, nil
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

// ebpfHostUnsupportedReason checks prerequisites that do not depend on the current mysqld.
func ebpfHostUnsupportedReason(cfg *config.Config) string {
	if !ebpf.Supported {
		return ebpf.Check().Error()
	}
	if cfg.InstanceType != "" && cfg.InstanceType != "local" {
		return "instance_type is " + cfg.InstanceType + ", eBPF needs the database on the agent host"
	}
	if !isLocalHost(cfg.MysqlHost) {
		return "mysql_host " + cfg.MysqlHost + " is not local"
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
func excludedPorts(ctx context.Context, db *sql.DB) []uint16 {
	ports := []uint16{33060, 33061}
	if db == nil {
		return ports
	}
	var p sql.NullInt64
	if err := db.QueryRowContext(ctx, "SELECT @@mysqlx_port").Scan(&p); err == nil && p.Valid && p.Int64 > 0 && p.Int64 < 65536 {
		ports = append(ports, uint16(p.Int64))
	}
	var addr sql.NullString
	if err := db.QueryRowContext(ctx, "SELECT @@group_replication_local_address").Scan(&addr); err == nil && addr.Valid {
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
