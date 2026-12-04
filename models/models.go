package models

import (
	"database/sql"
	"sync"

	"github.com/Releem/mysqlconfigurer/config"
)

type MetricType byte
type MetricIntervalType byte

type MetricValue struct {
	Name  string
	Value string
}
type MetricGroupValue map[string]interface{}

type ModeType struct {
	Name                  string
	Type                  string
	ApplyMode             string
	ConfigurationStatusID int
}
type Metrics struct {
	System struct {
		Info    MetricGroupValue
		Conf    MetricGroupValue
		Metrics MetricGroupValue
	}
	DB struct {
		Metrics struct {
			Status                                MetricGroupValue
			TotalTables                           uint64
			TotalMyisamIndexes                    uint64
			Engine                                map[string]MetricGroupValue
			CountQueriesLatency                   uint64
			Databases                             []string
			InnoDBEngineStatus                    string
			CountEnabledEventsStatementsConsumers uint64
			ProcessList                           []MetricGroupValue
			QueriesHistogram                      *QueriesHistogram `json:",omitempty"`
		}
		Conf struct {
			Variables MetricGroupValue
		}
		Info                 MetricGroupValue
		Queries              []MetricGroupValue
		DatabaseSchema       map[string][]MetricGroupValue
		FailedDatabaseSchema []string `json:"FailedDatabaseSchema,omitempty"`
	}
	ReleemAgent struct {
		Info  MetricGroupValue
		Tasks Task
		Conf  config.Config
	}
}

// QueriesHistogram is a cumulative latency histogram of all statement
// executions in the performance_schema bucket grid ("pfs450"). Buckets maps
// a bucket index to its cumulative count; empty buckets are omitted.
type QueriesHistogram struct {
	Source            string            `json:"source"`
	Grid              string            `json:"grid"`
	Buckets           map[string]uint64 `json:"buckets"`
	Count             uint64            `json:"count"`
	SumUs             uint64            `json:"sum_us"`
	LostEvents        uint64            `json:"lost_events"`
	LostRequestEvents uint64            `json:"lost_request_events,omitempty"`
	OpaqueConnections uint64            `json:"opaque_connections"`
	// TLSConnections are open TLS connections parsed through libssl uprobes.
	TLSConnections uint64 `json:"tls_connections,omitempty"`
	// Since is the unix time the cumulative counters start from.
	Since int64 `json:"since"`
}

type Metric map[string]MetricGroupValue

// type Metric interface {
// 	// GetProvider() string
// 	// GetType() MetricType
// 	// GetValue() string
// 	// GetName() string
// }

type Task struct {
	ID       int    `json:"task_id"`
	TypeID   int    `json:"task_type_id"`
	Details  string `json:"task_details"`
	Status   int    `json:"task_status"`
	Output   string `json:"task_output"`
	Error    string `json:"task_error"`
	ExitCode int    `json:"task_exit_code"`
}

type MetricContext interface {
	GetApiKey() string
	GetEnv() string
	GetMemoryLimit() int
	GetReleemConfDir() string
}

type MetricsGatherer interface {
	GetMetrics(metrics *Metrics) error
}

type MetricsRepeater interface {
	ProcessMetrics(context MetricContext, metrics Metrics, Mode ModeType) (string, error)
}

var (
	DB                    *sql.DB
	SampleQueries         map[string]string
	SampleQueriesMutex    sync.RWMutex
	CountEnabledConsumers uint64
)
