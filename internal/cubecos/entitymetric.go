package cubecos

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	ostime "time"

	"github.com/bigstack-oss/bigstack-dependency-go/pkg/math"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/metric"
	"github.com/bigstack-oss/cube-cos-api/internal/prometheus"
	log "go-micro.dev/v5/logger"
)

// The CPU, memory, disk and network charts and rankings of hosts and VMs read Prometheus. They
// used to read InfluxDB's "telegraf" database; which series each measurement became is in
// cubecos, core/prometheus/influxdb-map.yaml (#674).

const (
	hostMemoryUsed = `(node_memory_MemTotal_bytes{%[1]sjob="node"} - node_memory_MemAvailable_bytes{%[1]sjob="node"})`

	hostDiskUsed = `(node_filesystem_size_bytes{%[1]sjob="node",mountpoint="/"}` +
		` - node_filesystem_free_bytes{%[1]sjob="node",mountpoint="/"})`

	// Prometheus scrapes every 60s, so a finer step only repeats samples.
	minEntityStep = ostime.Minute
)

// entityMetric is a metric that hosts or VMs are ranked by.
type entityMetric struct {
	unit string

	// expr gives the metric's value for each entity. Its %[1]s takes label matchers, which
	// narrow it to some of them.
	expr string

	// id and name are the labels that hold the entity's id and name. Without a name label, the
	// id is the name.
	id   string
	name string

	// byDevice ranks an entity's disks or interfaces one by one.
	byDevice bool

	// peak ranks by the highest value within this window, not by the current one.
	peak string

	// past and step are the window and resolution of the chart behind each ranked entity, an
	// hour by the minute when not set.
	past func() ostime.Duration
	step ostime.Duration
}

var (
	hostCpuUsage = entityMetric{
		unit: "percentage", id: "host",
		expr: `100 - cpu_usage_idle{%[1]sjob="telegraf",cpu="cpu-total"}`,
	}
	hostMemoryUsage = entityMetric{
		unit: "percentage", id: "instance",
		expr: `100 * ` + hostMemoryUsed + ` / node_memory_MemTotal_bytes{%[1]sjob="node"}`,
	}
	hostDiskUsage = entityMetric{
		unit: "percentage", id: "instance",
		expr: `100 * ` + hostDiskUsed + ` / (` + hostDiskUsed +
			` + node_filesystem_avail_bytes{%[1]sjob="node",mountpoint="/"})`,
	}
	hostNetworkIngress = entityMetric{
		unit: "bps", id: "instance", peak: "6h",
		expr: `irate(node_network_receive_bytes_total{%[1]sjob="node",device=~"eth[0-9]+"}[5m]) * 8`,
	}
	hostNetworkEgress = entityMetric{
		unit: "bps", id: "instance", peak: "5m",
		expr: `irate(node_network_transmit_bytes_total{%[1]sjob="node",device=~"eth[0-9]+"}[5m]) * 8`,
	}

	vmCpuUsage = entityMetric{
		unit: "percentage", id: "resource", name: "name",
		expr: `clamp_max(rate(cube_instance_vcpu_time{%[1]s}[5m]) / 1e9 * 100 / ceilometer_vcpus{%[1]s}, 100)`,
	}
	vmMemoryUsage = entityMetric{
		unit: "percentage", id: "resource", name: "name",
		expr: `100 - 100 * cube_instance_memory_usable_mb{%[1]s} / cube_instance_memory_visible_mb{%[1]s}`,
	}
	vmDiskRead = entityMetric{
		unit: "ops", id: "resource", name: "name", byDevice: true,
		expr: `rate(ceilometer_disk_device_read_bytes{%[1]s}[5m])`,
	}
	vmDiskWrite = entityMetric{
		unit: "ops", id: "resource", name: "name", byDevice: true,
		expr: `rate(ceilometer_disk_device_write_bytes{%[1]s}[5m])`,
	}
	vmNetworkIngress = entityMetric{
		unit: "bps", id: "resource", name: "name", byDevice: true,
		expr: `rate(ceilometer_network_incoming_bytes{%[1]s}[5m]) * 8`,
	}
	vmNetworkEgress = entityMetric{
		unit: "bps", id: "resource", name: "name", byDevice: true,
		expr: `rate(ceilometer_network_outgoing_bytes{%[1]s}[5m]) * 8`,
	}

	// The filesystems of a VM are sampled every storage.usage.interval, so the chart covers
	// enough of those to show a trend.
	vmStorageUsage = entityMetric{
		unit: "percentage", id: "resource", name: "name",
		expr: `100 * cube_instance_guest_used_bytes{%[1]s} / (cube_instance_guest_total_bytes{%[1]s} > 0)`,
		past: func() ostime.Duration { return ostime.Duration(StorageUsageHistoryMinutes()) * ostime.Minute },
		step: 5 * ostime.Minute,
	}
)

func GetHostsCpuUsageRank(head int) (*metric.Rank, error) {
	return hostCpuUsage.rank(head)
}

func GetHostsMemoryUsageRank(head int) (*metric.Rank, error) {
	return hostMemoryUsage.rank(head)
}

func GetHostsDiskUsageRank(head int) (*metric.Rank, error) {
	return hostDiskUsage.rank(head)
}

func GetHostsNetworkIngressRank(head int) (*metric.Rank, error) {
	return hostNetworkIngress.rank(head)
}

func GetHostsNetworkEgressRank(head int) (*metric.Rank, error) {
	return hostNetworkEgress.rank(head)
}

func GetVmsCpuUsageRank(head int) (*metric.Rank, error) {
	return vmCpuUsage.rank(head)
}

func GetVmsMemoryUsageRank(head int) (*metric.Rank, error) {
	return vmMemoryUsage.rank(head)
}

func GetVmsStorageUsageRank(head int) (*metric.Rank, error) {
	return vmStorageUsage.rank(head)
}

func GetVmsDiskReadIopsRank(head int) (*metric.Rank, error) {
	return vmDiskRead.rank(head)
}

func GetVmsDiskWriteIopsRank(head int) (*metric.Rank, error) {
	return vmDiskWrite.rank(head)
}

func GetVmsNetworkIngressRank(head int) (*metric.Rank, error) {
	return vmNetworkIngress.rank(head)
}

func GetVmsNetworkEgressRank(head int) (*metric.Rank, error) {
	return vmNetworkEgress.rank(head)
}

// GetHostsCpuSummary is the average over the cluster's hosts.
func GetHostsCpuSummary() (*metric.Compute, error) {
	series, err := prometheus.Query("avg(" + hostCpuUsage.query("") + ")")
	if err != nil {
		return nil, err
	}
	if len(series) == 0 {
		return &metric.Compute{}, nil
	}

	usedPercent := lastValue(series[0])
	return &metric.Compute{
		UsedPercent: usedPercent,
		FreePercent: math.RoundDown(100-usedPercent, 4),
	}, nil
}

// GetHostsMemoryUsageSummary sums the memory of the cluster's hosts and averages their usage. It
// reads Prometheus, as GetHostsCpuSummary does, instead of asking each node's API in turn: a node
// whose API was down cost every call the client's retries and dropped out of the sum.
func GetHostsMemoryUsageSummary() (*metric.Space, error) {
	total, err := queryValue(`sum(node_memory_MemTotal_bytes{job="node"})`)
	if err != nil {
		return nil, err
	}
	if total == 0 {
		return &metric.Space{}, nil
	}

	used, err := queryValue("sum(" + fmt.Sprintf(hostMemoryUsed, "") + ")")
	if err != nil {
		return nil, err
	}

	usedPercent, err := queryValue("avg(" + hostMemoryUsage.query("") + ")")
	if err != nil {
		return nil, err
	}

	const mib = 1024 * 1024
	return &metric.Space{
		TotalMiB:    math.RoundDown(total/mib, 4),
		UsedMiB:     math.RoundDown(used/mib, 4),
		FreeMiB:     math.RoundDown((total-used)/mib, 4),
		UsedPercent: math.RoundDown(usedPercent, 4),
		FreePercent: math.RoundDown(100-usedPercent, 4),
	}, nil
}

// queryValue is the value of an instant query that aggregates to one series, 0 without one.
func queryValue(query string) (float64, error) {
	series, err := prometheus.Query(query)
	if err != nil || len(series) == 0 {
		return 0, err
	}

	return lastValue(series[0]), nil
}

func GetHostCpuHistory(hostname string, r metric.Range) (*metric.History, error) {
	return getHostHistory(r, "percentage", hostCpuUsage.query(matchLabel("host", hostname)))
}

func GetHostMemorySizeHistory(hostname string, r metric.Range) (*metric.History, error) {
	used := fmt.Sprintf(hostMemoryUsed, matchLabel("instance", hostname))
	return getHostHistory(r, "sizeMiB", used+" / 1024 / 1024")
}

// getHostHistory averages expr over each step of the range.
func getHostHistory(r metric.Range, unit, expr string) (*metric.History, error) {
	r.Step = max(r.Step, minEntityStep)
	r.Start = r.Start.Truncate(r.Step)
	r.End = r.End.Truncate(r.Step)

	query := fmt.Sprintf("avg_over_time((%s)[%s:1m])", expr, promDuration(r.Step))
	samples, err := prometheus.QueryRange(query, r.Start, r.End, r.Step)
	if err != nil {
		log.Errorf("metrics: failed to get host %s history(%v)", unit, err)
		return nil, err
	}

	return &metric.History{
		Unit:    unit,
		History: timeValues(samples),
	}, nil
}

// rank returns the head entities with the highest values, highest first, each with its chart.
func (m entityMetric) rank(head int) (*metric.Rank, error) {
	expr := m.query("")
	if m.peak != "" {
		expr = fmt.Sprintf("max_over_time((%s)[%s:1m])", expr, m.peak)
	}

	series, err := prometheus.Query(fmt.Sprintf("topk(%d, max by (%s) (%s))", head, m.labels(m.id, m.name), expr))
	if err != nil {
		return nil, err
	}

	sort.SliceStable(series, func(i, j int) bool {
		return lastValue(series[i]) > lastValue(series[j])
	})

	points := make([]metric.RankPoint, 0, len(series))
	for _, s := range series {
		points = append(points, m.point(s))
	}

	m.setHistories(points)
	return &metric.Rank{
		Unit: m.unit,
		Rank: points,
	}, nil
}

func (m entityMetric) point(s prometheus.Series) metric.RankPoint {
	point := metric.RankPoint{
		Id:    s.Labels[m.id],
		Name:  s.Labels[m.id],
		Value: lastValue(s),
	}
	if m.name != "" {
		point.Name = s.Labels[m.name]
	}
	if m.byDevice {
		point.Device = s.Labels["device"]
	}

	return point
}

// setHistories reads the charts of the ranked entities with one query. The series are grouped
// without the name: a VM renamed within the window is still one chart. A chart is never nil,
// even when its data is missing: the dashboard maps over it directly.
func (m entityMetric) setHistories(points []metric.RankPoint) {
	if len(points) == 0 {
		return
	}

	for i := range points {
		points[i].History = []metric.TimeValue{}
	}

	past, step := ostime.Hour, minEntityStep
	if m.past != nil {
		past = m.past()
	}
	if m.step != 0 {
		step = m.step
	}

	end := ostime.Now().Truncate(step)
	query := fmt.Sprintf("max by (%s) (%s)", m.labels(m.id), m.query(matchIds(m.id, points)))
	series, err := prometheus.QueryRangeSeries(query, end.Add(-past), end, step)
	if err != nil {
		log.Errorf("metrics: failed to get the histories of %d ranked entities(%v)", len(points), err)
		return
	}

	for _, s := range series {
		for i := range points {
			if points[i].Id == s.Labels[m.id] && points[i].Device == s.Labels["device"] {
				points[i].History = timeValues(s.Samples)
			}
		}
	}
}

func (m entityMetric) query(matchers string) string {
	return fmt.Sprintf(m.expr, matchers)
}

// labels joins the labels to group by, leaving out the empty ones and adding the device where
// the metric is per device.
func (m entityMetric) labels(names ...string) string {
	if m.byDevice {
		names = append(names, "device")
	}

	set := []string{}
	for _, name := range names {
		if name != "" {
			set = append(set, name)
		}
	}

	return strings.Join(set, ", ")
}

// matchLabel and matchIds end in a comma, so they go in front of an expression's own matchers.
// PromQL allows the comma when nothing follows.
func matchLabel(label, value string) string {
	return fmt.Sprintf("%s=%s,", label, strconv.Quote(value))
}

func matchIds(label string, points []metric.RankPoint) string {
	ids := []string{}
	for _, point := range points {
		ids = append(ids, regexp.QuoteMeta(point.Id))
	}

	return fmt.Sprintf("%s=~%s,", label, strconv.Quote(strings.Join(ids, "|")))
}

func lastValue(s prometheus.Series) float64 {
	if len(s.Samples) == 0 {
		return 0
	}

	return sampleValue(s.Samples[len(s.Samples)-1])
}
