package system

import (
	"math"
	"runtime"
	"sync"

	"github.com/Releem/mysqlconfigurer/models"
	"github.com/shirou/gopsutil/v4/cpu"
)

// Keep missing provider observations distinct from measured zero.
func optionalCPUValue(value float64) *float64 {
	if value < 0 || math.IsNaN(value) || math.IsInf(value, 0) {
		return nil
	}
	return &value
}

type hostCPUSampler struct {
	mu       sync.Mutex
	previous *cpu.TimesStat
}

func (s *hostCPUSampler) collect(fields models.MetricGroupValue) {
	s.mu.Lock()
	defer s.mu.Unlock()
	times, err := cpu.Times(false)
	if err != nil || len(times) != 1 {
		return
	}
	if s.previous != nil {
		addCPUTimeRatios(fields, *s.previous, times[0], runtime.GOOS)
	}
	s.previous = &times[0]
}

func addCPUTimeRatios(fields models.MetricGroupValue, before, after cpu.TimesStat, osName string) {
	user := after.User - before.User
	system := after.System - before.System
	idle := after.Idle - before.Idle
	nice := after.Nice - before.Nice
	irq := after.Irq - before.Irq
	softirq := after.Softirq - before.Softirq
	wait := after.Iowait - before.Iowait
	steal := after.Steal - before.Steal
	if user < 0 || system < 0 || idle < 0 || nice < 0 || irq < 0 || softirq < 0 || wait < 0 || steal < 0 {
		return
	}
	// Linux guest time is already included in user/nice. Windows interrupt
	// time is included in kernel time.
	busy := user + nice + system
	if osName != "windows" {
		busy += irq + softirq
	}
	total := busy + idle + wait + steal
	if total <= 0 {
		return
	}
	fields["cpu_utilization"] = busy / total
	fields["user_ratio"] = user / total
	fields["system_ratio"] = system / total
	if osName == "linux" {
		fields["iowait_ratio"] = wait / total
		fields["steal_ratio"] = steal / total
	}
}
