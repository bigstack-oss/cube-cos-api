package cubecos

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	ostime "time"

	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/metric"
	"github.com/bigstack-oss/cube-cos-api/internal/prometheus"
	"github.com/stretchr/testify/require"
)

// rankServer answers the instant query with vector and the range query with matrix, and records
// both queries.
func rankServer(t *testing.T, vector, matrix string) (instant, ranged *string) {
	t.Helper()
	instant, ranged = new(string), new(string)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		result := vector
		if strings.HasSuffix(r.URL.Path, "/query_range") {
			*ranged = r.URL.Query().Get("query")
			result = matrix
		} else {
			*instant = r.URL.Query().Get("query")
		}
		_, _ = w.Write([]byte(`{"status":"success","data":{"result":[` + result + `]}}`))
	}))
	t.Cleanup(srv.Close)
	prometheus.NewGlobalClient(srv.URL)
	return instant, ranged
}

// The expressions are the ones cubecos' core/prometheus/influxdb-map.yaml gives for what these
// rankings used to read from InfluxDB.
func TestRankQueries(t *testing.T) {
	const (
		host = `{"metric":{"host":"cc1"},"value":[60,"1"]}`
		node = `{"metric":{"instance":"cc1"},"value":[60,"1"]}`
		vm   = `{"metric":{"resource":"a-1","name":"web","device":"sda"},"value":[60,"1"]}`
	)

	cases := []struct {
		name            string
		rank            func(int) (*metric.Rank, error)
		answer          string
		unit            string
		instant, ranged string
	}{
		{"hosts cpu", GetHostsCpuUsageRank, host, "percentage",
			`topk(3, max by (host) (100 - cpu_usage_idle{job="telegraf",cpu="cpu-total"}))`,
			`max by (host) (100 - cpu_usage_idle{host=~"cc1",job="telegraf",cpu="cpu-total"})`},
		{"hosts memory", GetHostsMemoryUsageRank, node, "percentage",
			`topk(3, max by (instance) (100 * (node_memory_MemTotal_bytes{job="node"} - node_memory_MemAvailable_bytes{job="node"}) / node_memory_MemTotal_bytes{job="node"}))`,
			`max by (instance) (100 * (node_memory_MemTotal_bytes{instance=~"cc1",job="node"} - node_memory_MemAvailable_bytes{instance=~"cc1",job="node"}) / node_memory_MemTotal_bytes{instance=~"cc1",job="node"})`},
		{"hosts disk", GetHostsDiskUsageRank, node, "percentage",
			`topk(3, max by (instance) (100 * (node_filesystem_size_bytes{job="node",mountpoint="/"} - node_filesystem_free_bytes{job="node",mountpoint="/"}) / ((node_filesystem_size_bytes{job="node",mountpoint="/"} - node_filesystem_free_bytes{job="node",mountpoint="/"}) + node_filesystem_avail_bytes{job="node",mountpoint="/"})))`,
			`max by (instance) (100 * (node_filesystem_size_bytes{instance=~"cc1",job="node",mountpoint="/"} - node_filesystem_free_bytes{instance=~"cc1",job="node",mountpoint="/"}) / ((node_filesystem_size_bytes{instance=~"cc1",job="node",mountpoint="/"} - node_filesystem_free_bytes{instance=~"cc1",job="node",mountpoint="/"}) + node_filesystem_avail_bytes{instance=~"cc1",job="node",mountpoint="/"}))`},
		{"hosts ingress", GetHostsNetworkIngressRank, node, "bps",
			`topk(3, max by (instance) (max_over_time((irate(node_network_receive_bytes_total{job="node",device=~"eth[0-9]+"}[5m]) * 8)[6h:1m])))`,
			`max by (instance) (irate(node_network_receive_bytes_total{instance=~"cc1",job="node",device=~"eth[0-9]+"}[5m]) * 8)`},
		{"hosts egress", GetHostsNetworkEgressRank, node, "bps",
			`topk(3, max by (instance) (max_over_time((irate(node_network_transmit_bytes_total{job="node",device=~"eth[0-9]+"}[5m]) * 8)[5m:1m])))`,
			`max by (instance) (irate(node_network_transmit_bytes_total{instance=~"cc1",job="node",device=~"eth[0-9]+"}[5m]) * 8)`},
		{"vms cpu", GetVmsCpuUsageRank, vm, "percentage",
			`topk(3, max by (resource, name) (clamp_max(rate(cube_instance_vcpu_time{}[5m]) / 1e9 * 100 / ceilometer_vcpus{}, 100)))`,
			`max by (resource) (clamp_max(rate(cube_instance_vcpu_time{resource=~"a-1",}[5m]) / 1e9 * 100 / ceilometer_vcpus{resource=~"a-1",}, 100))`},
		{"vms memory", GetVmsMemoryUsageRank, vm, "percentage",
			`topk(3, max by (resource, name) (100 - 100 * cube_instance_memory_usable_mb{} / cube_instance_memory_visible_mb{}))`,
			`max by (resource) (100 - 100 * cube_instance_memory_usable_mb{resource=~"a-1",} / cube_instance_memory_visible_mb{resource=~"a-1",})`},
		{"vms storage", GetVmsStorageUsageRank, vm, "percentage",
			`topk(3, max by (resource, name) (100 * cube_instance_guest_used_bytes{} / (cube_instance_guest_total_bytes{} > 0)))`,
			`max by (resource) (100 * cube_instance_guest_used_bytes{resource=~"a-1",} / (cube_instance_guest_total_bytes{resource=~"a-1",} > 0))`},
		{"vms disk read", GetVmsDiskReadIopsRank, vm, "ops",
			`topk(3, max by (resource, name, device) (rate(ceilometer_disk_device_read_bytes{}[5m])))`,
			`max by (resource, device) (rate(ceilometer_disk_device_read_bytes{resource=~"a-1",}[5m]))`},
		{"vms disk write", GetVmsDiskWriteIopsRank, vm, "ops",
			`topk(3, max by (resource, name, device) (rate(ceilometer_disk_device_write_bytes{}[5m])))`,
			`max by (resource, device) (rate(ceilometer_disk_device_write_bytes{resource=~"a-1",}[5m]))`},
		{"vms ingress", GetVmsNetworkIngressRank, vm, "bps",
			`topk(3, max by (resource, name, device) (rate(ceilometer_network_incoming_bytes{}[5m]) * 8))`,
			`max by (resource, device) (rate(ceilometer_network_incoming_bytes{resource=~"a-1",}[5m]) * 8)`},
		{"vms egress", GetVmsNetworkEgressRank, vm, "bps",
			`topk(3, max by (resource, name, device) (rate(ceilometer_network_outgoing_bytes{}[5m]) * 8))`,
			`max by (resource, device) (rate(ceilometer_network_outgoing_bytes{resource=~"a-1",}[5m]) * 8)`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			instant, ranged := rankServer(t, c.answer, "")

			rank, err := c.rank(3)

			require.NoError(t, err)
			require.Equal(t, c.unit, rank.Unit)
			require.Len(t, rank.Rank, 1)
			require.Equal(t, c.instant, *instant)
			require.Equal(t, c.ranged, *ranged)
		})
	}
}

// Two disks of one VM are two entries, each with its own chart. A chart without data is an empty
// list: the dashboard maps over it directly.
func TestVmDiskRankGivesEachDeviceItsOwnHistory(t *testing.T) {
	rankServer(t,
		`{"metric":{"resource":"a-1","name":"web","device":"sdb"},"value":[60,"5"]},
		 {"metric":{"resource":"a-1","name":"web","device":"sda"},"value":[60,"20.123456"]},
		 {"metric":{"resource":"b-2","name":"db","device":"sda"},"value":[60,"9"]}`,
		`{"metric":{"resource":"a-1","device":"sda"},"values":[[60,"1"],[120,"NaN"]]},
		 {"metric":{"resource":"a-1","device":"sdb"},"values":[[60,"2"]]}`)

	rank, err := GetVmsDiskReadIopsRank(10)

	require.NoError(t, err)
	at := func(sec int64, v float64) metric.TimeValue {
		return metric.TimeValue{Time: timeValues([]prometheus.Sample{{Time: ostime.Unix(sec, 0)}})[0].Time, Value: v}
	}
	require.Equal(t, []metric.RankPoint{
		{Id: "a-1", Name: "web", Device: "sda", Value: 20.1234, History: []metric.TimeValue{at(60, 1), at(120, 0)}},
		{Id: "b-2", Name: "db", Device: "sda", Value: 9.0, History: []metric.TimeValue{}},
		{Id: "a-1", Name: "web", Device: "sdb", Value: 5.0, History: []metric.TimeValue{at(60, 2)}},
	}, rank.Rank)
}

func TestHostRankNamesTheHostByItsId(t *testing.T) {
	rankServer(t, `{"metric":{"host":"cc1"},"value":[60,"42"]}`, "")

	rank, err := GetHostsCpuUsageRank(10)

	require.NoError(t, err)
	require.Equal(t, []metric.RankPoint{{Id: "cc1", Name: "cc1", Value: 42.0, History: []metric.TimeValue{}}}, rank.Rank)
}

func TestRankWithoutEntitiesIsAnEmptyList(t *testing.T) {
	_, ranged := rankServer(t, "", "")

	rank, err := GetVmsCpuUsageRank(10)

	require.NoError(t, err)
	require.Empty(t, *ranged, "no entity, so no history to read")
	b, err := json.Marshal(rank)
	require.NoError(t, err)
	require.JSONEq(t, `{"unit":"percentage","rank":[]}`, string(b))
}

// The host comes from the URL, so it may hold anything.
func TestHostHistoryQuotesTheHostname(t *testing.T) {
	_, ranged := rankServer(t, "", `{"metric":{},"values":[[60,"12.5"]]}`)

	history, err := GetHostCpuHistory(`cc1"} or up{a="`, metric.Range{
		Start: ostime.Unix(65, 0), End: ostime.Unix(3700, 0), Step: ostime.Minute,
	})

	require.NoError(t, err)
	require.Equal(t, `avg_over_time((100 - cpu_usage_idle{host="cc1\"} or up{a=\"",job="telegraf",cpu="cpu-total"})[1m:1m])`, *ranged)
	require.Equal(t, "percentage", history.Unit)
	require.Len(t, history.History, 1)
	require.Equal(t, 12.5, history.History[0].Value)
}

// The points fall on whole steps, so the charts of one page line up.
func TestHostHistoryAveragesOverWholeSteps(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		got = []string{q.Get("query"), q.Get("start"), q.Get("end"), q.Get("step")}
		_, _ = w.Write([]byte(`{"status":"success","data":{"result":[]}}`))
	}))
	t.Cleanup(srv.Close)
	prometheus.NewGlobalClient(srv.URL)

	history, err := GetHostMemorySizeHistory("cc1", metric.Range{
		Start: ostime.Unix(3600*10+7, 0), End: ostime.Unix(3600*58+7, 0), Step: ostime.Hour,
	})

	require.NoError(t, err)
	require.Equal(t, &metric.History{Unit: "sizeMiB", History: []metric.TimeValue{}}, history)
	require.Equal(t, []string{
		`avg_over_time(((node_memory_MemTotal_bytes{instance="cc1",job="node"} - node_memory_MemAvailable_bytes{instance="cc1",job="node"}) / 1024 / 1024)[1h:1m])`,
		"36000", "208800", "3600",
	}, got)
}

func TestHostsCpuSummaryAveragesTheHosts(t *testing.T) {
	instant, _ := rankServer(t, `{"metric":{},"value":[60,"25.5"]}`, "")

	summary, err := GetHostsCpuSummary()

	require.NoError(t, err)
	require.Equal(t, `avg(100 - cpu_usage_idle{job="telegraf",cpu="cpu-total"})`, *instant)
	require.Equal(t, &metric.Compute{UsedPercent: 25.5, FreePercent: 74.5}, summary)
}

func TestHostsMemorySummarySumsTheHostsFromPrometheus(t *testing.T) {
	const (
		total = `sum(node_memory_MemTotal_bytes{job="node"})`
		used  = `sum((node_memory_MemTotal_bytes{job="node"} - node_memory_MemAvailable_bytes{job="node"}))`
		usage = `avg(100 * (node_memory_MemTotal_bytes{job="node"} - node_memory_MemAvailable_bytes{job="node"})` +
			` / node_memory_MemTotal_bytes{job="node"})`
	)
	values := map[string]string{total: "100663296", used: "73400320", usage: "72.5"} // 96 MiB, 70 MiB
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("query")
		asked = append(asked, q)
		_, _ = w.Write([]byte(`{"status":"success","data":{"result":[{"metric":{},"value":[60,"` + values[q] + `"]}]}}`))
	}))
	t.Cleanup(srv.Close)
	prometheus.NewGlobalClient(srv.URL)

	summary, err := GetHostsMemoryUsageSummary()

	require.NoError(t, err)
	require.Equal(t, []string{total, used, usage}, asked)
	require.Equal(t, &metric.Space{TotalMiB: 96, UsedMiB: 70, FreeMiB: 26, UsedPercent: 72.5, FreePercent: 27.5}, summary)
}

func TestHostsMemorySummaryWithoutHostsIsEmpty(t *testing.T) {
	rankServer(t, "", "")

	summary, err := GetHostsMemoryUsageSummary()

	require.NoError(t, err)
	require.Equal(t, &metric.Space{}, summary)
}
