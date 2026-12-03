package system

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/Releem/mysqlconfigurer/models"
	"github.com/shirou/gopsutil/v4/cpu"
	"google.golang.org/api/sqladmin/v1"
)

func TestHostCPUInterval(t *testing.T) {
	fields := models.MetricGroupValue{}
	addCPUTimeRatios(fields, cpu.TimesStat{}, cpu.TimesStat{User: 30, System: 10, Idle: 40, Iowait: 15, Steal: 5, Guest: 20}, "linux")
	for key, want := range map[string]float64{"cpu_utilization": .4, "system_ratio": .1, "user_ratio": .3, "iowait_ratio": .15, "steal_ratio": .05} {
		if fields[key] != want {
			t.Errorf("%s = %v, want %v", key, fields[key], want)
		}
	}
	fields = models.MetricGroupValue{}
	addCPUTimeRatios(fields, cpu.TimesStat{User: 20}, cpu.TimesStat{User: 2}, "linux")
	if len(fields) != 0 {
		t.Fatal(fields)
	}
	addCPUTimeRatios(fields, cpu.TimesStat{}, cpu.TimesStat{User: 30, System: 20, Idle: 50, Irq: 5}, "windows")
	if fields["cpu_utilization"] != .5 || fields["steal_ratio"] != nil {
		t.Fatal(fields)
	}
}

func TestProviderCPUUnitsAndMissingSamples(t *testing.T) {
	var rds osMetrics
	if err := json.Unmarshal([]byte(`{"cpuUtilization":{"total":25,"user":0},"loadAverageMinute":{"one":3}}`), &rds); err != nil {
		t.Fatal(err)
	}
	if rds.CPUUtilization.Total == nil || *rds.CPUUtilization.Total != 25 || rds.CPUUtilization.User == nil || *rds.CPUUtilization.User != 0 || rds.CPUUtilization.Steal != nil || rds.LoadAverageMinute.One != 3 {
		t.Fatal(rds)
	}
	azure := new(AzureMySQLEnhancedMetricsGatherer)
	gcp := new(GCPCloudSQLEnhancedMetricsGatherer)
	if azure.buildOSMetrics(nil, nil).CPU.Utilization != nil || gcp.buildOSMetrics(&sqladmin.DatabaseInstance{}, nil).CPU.Utilization != nil {
		t.Fatal("missing utilization was reported")
	}
	if got := azure.buildOSMetrics(nil, map[string]float64{"cpu.utilization": 25}).CPU.Utilization; got == nil || *got != 25 {
		t.Fatal(got)
	}
	credits := azure.buildOSMetrics(nil, map[string]float64{"cpu.credits_remaining": 0, "cpu.credits_consumed": 5}).CPU
	if credits.CreditsRemaining == nil || *credits.CreditsRemaining != 0 || credits.CreditsConsumed == nil || *credits.CreditsConsumed != 5 {
		t.Fatal(credits)
	}
	usage := gcp.buildOSMetrics(&sqladmin.DatabaseInstance{}, map[string]float64{"cpu.interval_seconds": 82}).CPU
	if usage.UsageSeconds == nil || *usage.UsageSeconds != 82 || usage.Utilization != nil {
		t.Fatal(usage)
	}
	for _, v := range []float64{0, 1.2} {
		if got := gcp.buildOSMetrics(&sqladmin.DatabaseInstance{}, map[string]float64{"cpu.utilization": v}).CPU.Utilization; got == nil || *got != v {
			t.Fatal(got)
		}
	}
}

func TestAzureCreditPollingFollowsProviderInterval(t *testing.T) {
	collector := new(AzureMySQLEnhancedMetricsGatherer)
	end := time.Unix(9000, 0)
	if !collector.pollCredits(end) || collector.pollCredits(end.Add(time.Minute)) || !collector.pollCredits(end.Add(15*time.Minute)) {
		t.Fatal("expected one credit request per fifteen-minute window")
	}
}
