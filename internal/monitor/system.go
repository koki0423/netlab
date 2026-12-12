package monitor

import (
	"errors"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

type CPUSample struct {
	Name        string   `json:"name"`
	Utilization *float64 `json:"utilization_pct"`
	Softirq     *float64 `json:"softirq_pct"`
}
type SystemSnapshot struct {
	TimestampMS     int64       `json:"timestamp_ms"`
	Status          string      `json:"status"`
	Source          string      `json:"source"`
	CPUs            []CPUSample `json:"cpus"`
	MemoryTotal     *uint64     `json:"memory_total_bytes,string"`
	MemoryAvailable *uint64     `json:"memory_available_bytes,string"`
}
type cpuTimes struct{ total, idle, softirq uint64 }
type SystemObserver struct {
	mu       sync.Mutex
	previous map[string]cpuTimes
	sampled  time.Time
	snapshot SystemSnapshot
}

func parseCPUStat(data []byte) (map[string]cpuTimes, error) {
	out := map[string]cpuTimes{}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 9 || !strings.HasPrefix(fields[0], "cpu") {
			continue
		}
		if fields[0] != "cpu" {
			if _, err := strconv.ParseUint(strings.TrimPrefix(fields[0], "cpu"), 10, 32); err != nil {
				continue
			}
		}
		values := make([]uint64, len(fields)-1)
		for i, s := range fields[1:] {
			v, err := strconv.ParseUint(s, 10, 64)
			if err != nil {
				return nil, err
			}
			values[i] = v
		}
		var total uint64
		for _, v := range values[:min(8, len(values))] {
			if ^uint64(0)-total < v {
				return nil, errors.New("CPU counter overflow")
			}
			total += v
		}
		idle := values[3] + values[4]
		if idle < values[3] {
			return nil, errors.New("CPU idle overflow")
		}
		out[fields[0]] = cpuTimes{total: total, idle: idle, softirq: values[6]}
	}
	if _, ok := out["cpu"]; !ok {
		return nil, errors.New("CPU statistics missing")
	}
	return out, nil
}
func parseMemory(data []byte) (*uint64, *uint64, error) {
	var total, available *uint64
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) < 3 || f[2] != "kB" {
			continue
		}
		if f[0] != "MemTotal:" && f[0] != "MemAvailable:" {
			continue
		}
		v, err := strconv.ParseUint(f[1], 10, 64)
		if err != nil || v > ^uint64(0)/1024 {
			return nil, nil, errors.New("invalid memory counter")
		}
		v *= 1024
		if f[0] == "MemTotal:" {
			total = &v
		} else {
			available = &v
		}
	}
	if total == nil {
		return nil, nil, errors.New("memory statistics missing")
	}
	return total, available, nil
}
func (o *SystemObserver) Snapshot() SystemSnapshot {
	o.mu.Lock()
	defer o.mu.Unlock()
	now := time.Now()
	if !o.sampled.IsZero() && now.Sub(o.sampled) < time.Second {
		return o.snapshot
	}
	out := SystemSnapshot{TimestampMS: now.UnixMilli(), Status: "available", Source: "procfs", CPUs: []CPUSample{}}
	stat, statErr := os.ReadFile("/proc/stat")
	mem, memErr := os.ReadFile("/proc/meminfo")
	cpu, err := parseCPUStat(stat)
	if statErr != nil || err != nil {
		out.Status = "partial"
		o.previous = nil
	} else {
		for name, value := range cpu {
			row := CPUSample{Name: name}
			if prev, ok := o.previous[name]; ok && value.total > prev.total && value.idle >= prev.idle && value.softirq >= prev.softirq {
				delta := value.total - prev.total
				idle := value.idle - prev.idle
				soft := value.softirq - prev.softirq
				if idle <= delta && soft <= delta {
					u := float64(delta-idle) * 100 / float64(delta)
					s := float64(soft) * 100 / float64(delta)
					row.Utilization = &u
					row.Softirq = &s
				}
			}
			out.CPUs = append(out.CPUs, row)
		}
		o.previous = cpu
	}
	out.MemoryTotal, out.MemoryAvailable, err = parseMemory(mem)
	if memErr != nil || err != nil || out.MemoryAvailable == nil {
		out.Status = "partial"
	}
	if statErr != nil && memErr != nil {
		out.Status = "unavailable"
	}
	o.sampled = now
	o.snapshot = out
	return out
}
