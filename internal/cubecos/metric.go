package cubecos

import (
	"fmt"
	osmath "math"
	"runtime"
	"sync/atomic"
	ostime "time"

	"github.com/bigstack-oss/bigstack-dependency-go/pkg/http"
	"github.com/bigstack-oss/bigstack-dependency-go/pkg/math"
	"github.com/bigstack-oss/cube-cos-api/internal/apis/v1/bodies"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/metric"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/nodes"
	"github.com/shirou/gopsutil/v4/cpu"
	"github.com/shirou/gopsutil/v4/disk"
	"github.com/shirou/gopsutil/v4/mem"
	log "go-micro.dev/v5/logger"
)

var (
	metricsSummary = atomic.Pointer[*Summary]{}

	isMetricTypeValid = map[string]bool{
		"cpuUsage":          true,
		"memoryUsage":       true,
		"diskUsage":         true,
		"storageUsage":      true,
		"diskBandwidth":     true,
		"diskIops":          true,
		"diskReadIops":      true,
		"diskWriteIops":     true,
		"diskLatency":       true,
		"networkTrafficIn":  true,
		"networkTrafficOut": true,
	}

	isEntityTypeValid = map[string]bool{
		"vms":   true,
		"vm":    true,
		"hosts": true,
		"host":  true,
	}

	isMetricReportTypeValid = map[string]bool{
		"summary": true,
		"history": true,
		"rank":    true,
	}
)

func IsValidMetricType(t string) bool {
	return isMetricTypeValid[t]
}

func IsEntityTypeValid(t string) bool {
	return isEntityTypeValid[t]
}

func IsMetricReportTypeValid(t string) bool {
	return isMetricReportTypeValid[t]
}

func SyncMetricsSummary() {
	summary, err := syncDataCenterSummary()
	if err != nil {
		log.Errorf("metrics: failed to sync data center summary(%v)", err)
		return
	}

	metricsSummary.Swap(&summary)
}

func GetMetricsSummary() *Summary {
	summary := metricsSummary.Load()
	if summary == nil {
		return &Summary{}
	}

	return *metricsSummary.Load()
}

func GetDataCenterUsage(hostSummary *HostSummary) (*DataCenterSummary, error) {
	return &DataCenterSummary{
		Usage: metric.DataCenterUsage{
			Cpu:    GetHostsCpuAverage(hostSummary.ListCpuUsages()),
			Memory: GetHostsMemoryAverage(hostSummary.ListMemoryUsages()),
		},
	}, nil
}

// divide guards every metric ratio against a missing sample set. A zero divisor
// gives NaN or Inf, json.Marshal rejects both, and gin then answers 200 with an
// empty body — which breaks every peer that reads the response.
func divide(dividend, divisor float64) float64 {
	if divisor == 0 {
		return 0
	}

	quotient := dividend / divisor
	if osmath.IsNaN(quotient) || osmath.IsInf(quotient, 0) {
		return 0
	}

	return quotient
}

func GetHostsCpuAverage(cpuStats []metric.Compute) metric.Compute {
	totalCores := float64(0)
	usedCores := float64(0)
	usedPercent := float64(0)
	freeCores := float64(0)
	freePercent := float64(0)

	for _, stat := range cpuStats {
		totalCores += stat.TotalCores
		usedCores += stat.UsedCores
		usedPercent += stat.UsedPercent
		freeCores += stat.FreeCores
		freePercent += stat.FreePercent
	}

	return metric.Compute{
		TotalCores:  totalCores,
		UsedCores:   math.RoundDown(usedCores, 4),
		UsedPercent: math.RoundDown(divide(usedPercent, float64(len(cpuStats))), 4),
		FreeCores:   math.RoundDown(freeCores, 4),
		FreePercent: math.RoundDown(divide(freePercent, float64(len(cpuStats))), 4),
	}
}

func GetHostsMemoryAverage(spaceStats []metric.Space) metric.Space {
	totalMiB := float64(0)
	usedMiB := float64(0)
	usedPercent := float64(0)
	freeMiB := float64(0)
	freePercent := float64(0)

	for _, stat := range spaceStats {
		totalMiB += stat.TotalMiB
		usedMiB += stat.UsedMiB
		usedPercent += stat.UsedPercent
		freeMiB += stat.FreeMiB
		freePercent += stat.FreePercent
	}

	return metric.Space{
		TotalMiB:    math.RoundDown(totalMiB, 4),
		UsedMiB:     math.RoundDown(usedMiB, 4),
		UsedPercent: math.RoundDown(divide(usedPercent, float64(len(spaceStats))), 4),
		FreeMiB:     math.RoundDown(freeMiB, 4),
		FreePercent: math.RoundDown(divide(freePercent, float64(len(spaceStats))), 4),
	}
}

func GetHostSummary() (*HostSummary, error) {
	s := &HostSummary{}
	nodes := nodes.List()
	s.SetHostUsages(nodes)
	s.SetRoleUsages()
	return s, nil
}

func GetHostUsage(node nodes.Node) (*metric.HostUsage, error) {
	if node.IsDown() {
		return &metric.HostUsage{}, nil
	}

	cpuStat, err := GetHostCpuSummary(node.Hostname)
	if err != nil {
		log.Warnf("metrics: failed to get cpu summary of host %s: %v", node.Hostname, err)
		cpuStat = &metric.Compute{}
	}

	memoryStat, err := GetHostMemoryUsageSummary(node.Hostname)
	if err != nil {
		log.Warnf("metrics: failed to get memory summary of host %s: %v", node.Hostname, err)
		memoryStat = &metric.Space{}
	}

	return &metric.HostUsage{
		Cpu:    *cpuStat,
		Memory: *memoryStat,
	}, nil
}

func GetVmSummary() (*VmSummary, error) {
	status, err := GetVmStatus()
	if err != nil {
		return nil, err
	}

	usage, err := GetVmUsage()
	if err != nil {
		return nil, err
	}

	return &VmSummary{
		Status:  *status,
		VmUsage: *usage,
	}, nil
}

func GetHostCpuSummary(hostname string) (*metric.Compute, error) {
	if !nodes.IsLocal(hostname) {
		return askPeerNodeCpuSummary(hostname)
	}

	usagePerCore, err := cpu.Percent(ostime.Second, true)
	if err != nil {
		return nil, err
	}

	totalCores := float64(len(usagePerCore))
	usedCores := float64(0)
	for _, usage := range usagePerCore {
		usedCores += (usage / 100.0)
	}

	freeCores := totalCores - usedCores
	return &metric.Compute{
		TotalCores:  float64(runtime.NumCPU()),
		UsedCores:   math.RoundDown(usedCores, 4),
		UsedPercent: math.RoundDown(divide(usedCores, totalCores)*100, 4),
		FreeCores:   math.RoundDown(freeCores, 4),
		FreePercent: math.RoundDown(divide(freeCores, totalCores)*100, 4),
	}, nil
}

func GetHostsMemoryUsageSummary() (*metric.Space, error) {
	usages := []metric.Space{}
	for _, node := range nodes.List() {
		usage, err := GetHostMemoryUsageSummary(node.Hostname)
		if err != nil {
			continue
		}

		usages = append(usages, *usage)
	}

	stat := GetHostsMemoryAverage(usages)
	return &stat, nil
}

func GetHostMemoryUsageSummary(hostname string) (*metric.Space, error) {
	if !nodes.IsLocal(hostname) {
		return askPeerNodeForMemorySummary(hostname)
	}

	stat, err := mem.VirtualMemory()
	if err != nil {
		return nil, err
	}

	usedPercent := stat.UsedPercent
	freePercent := 100.0 - usedPercent
	return &metric.Space{
		TotalMiB:    math.RoundDown(float64(stat.Total)/1024/1024, 4),
		UsedMiB:     math.RoundDown(float64(stat.Used)/1024/1024, 4),
		FreeMiB:     math.RoundDown(float64(stat.Total-stat.Used)/1024/1024, 4),
		UsedPercent: math.RoundDown(usedPercent, 4),
		FreePercent: math.RoundDown(freePercent, 4),
	}, nil
}

func GetHostDiskStorageSummary() (*metric.Space, error) {
	stat, err := disk.Usage("/")
	if err != nil {
		return nil, err
	}

	space := &metric.Space{
		TotalMiB: math.RoundDown(float64(stat.Total)/1024/1024, 4),
		UsedMiB:  math.RoundDown(float64(stat.Used)/1024/1024, 4),
		FreeMiB:  math.RoundDown(float64(stat.Free)/1024/1024, 4),
	}

	setSpaceUsagePercent(space)
	return space, nil
}

func setSpaceUsagePercent(space *metric.Space) {
	space.UsedPercent = math.RoundDown(divide(space.UsedMiB, space.TotalMiB)*100, 4)
	space.FreePercent = math.RoundDown(divide(space.FreeMiB, space.TotalMiB)*100, 4)
}

func syncDataCenterSummary() (*Summary, error) {
	host, err := GetHostSummary()
	if err != nil {
		log.Errorf("metrics: failed to get host summary(%v)", err)
		return nil, err
	}

	dataCenter, err := GetDataCenterUsage(host)
	if err != nil {
		log.Errorf("metrics: failed to get data center usage(%v)", err)
		return nil, err
	}

	vm, err := GetVmSummary()
	if err != nil {
		log.Errorf("metrics: failed to get vm summary(%v)", err)
		return nil, err
	}

	return &Summary{
		DataCenter: *dataCenter,
		Host:       *host,
		Vm:         *vm,
	}, nil
}

func askPeerNodeCpuSummary(hostname string) (*metric.Compute, error) {
	node, err := nodes.Get(hostname)
	if err != nil {
		return nil, err
	}

	h := http.GetGlobalHelper()
	resp, err := h.R().
		SetResult(&bodies.ComputeStatistic{}).
		SetHeaders(nodes.GetSecretHeaders()).
		Get(node.GetMetricUrl("cpuUsage", "summary"))
	if err != nil {
		return nil, err
	}

	if !resp.IsError() {
		return &resp.Result().(*bodies.ComputeStatistic).Data, nil
	}

	return nil, fmt.Errorf(
		"failed to get cpu usage of host %s: %s",
		hostname,
		string(resp.Body()),
	)
}

func askPeerNodeForMemorySummary(hostname string) (*metric.Space, error) {
	node, err := nodes.Get(hostname)
	if err != nil {
		return nil, err
	}

	h := http.GetGlobalHelper()
	resp, err := h.R().
		SetResult(&bodies.SpaceStatistic{}).
		SetHeaders(nodes.GetSecretHeaders()).
		Get(node.GetMetricUrl("memoryUsage", "summary"))
	if err != nil {
		return nil, err
	}

	if !resp.IsError() {
		return &resp.Result().(*bodies.SpaceStatistic).Data, nil
	}

	return nil, fmt.Errorf(
		"failed to get memory usage of host %s: %s",
		hostname,
		string(resp.Body()),
	)
}
