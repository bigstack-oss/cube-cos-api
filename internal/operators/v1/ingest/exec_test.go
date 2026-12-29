package ingest

import (
	"encoding/json"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestValidExec(t *testing.T) {
	// what the trigger API and the CLI upload: any file name
	for _, name := range []string{"fix-disk_1.sh", "restart", "fix it", ".hidden", "-x"} {
		require.True(t, ValidExec("shell", name), name)
	}
	require.True(t, ValidExec("bin", "restart"))
	for _, c := range [][2]string{{"shell", ""}, {"shell", "."}, {"shell", ".."}, {"shell", "../etc/passwd"}, {"shell", "a/b"}, {"python", "x"}, {"", "x"}} {
		require.False(t, ValidExec(c[0], c[1]), c)
	}
}

func eventAlertFor(alertType, severity, status string) WebhookAlert {
	return WebhookAlert{
		Status: status,
		Labels: map[string]string{
			"alertname": "NET00004W", "kind": "event", "alert_type": alertType,
			"key": "NET00004W", "severity": severity, "category": "NET", "record": "0123456789abcdef01234567",
		},
		Annotations: map[string]string{
			"message":  "project admin instance vm1 (10.0.0.5) is unreachable",
			"metadata": `{ "ip": "10.0.0.5" }`,
			"reporter": "cc1",
		},
		StartsAt: time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC),
	}
}

func TestExecEventIsWhatKapacitorsExecHandlerWrote(t *testing.T) {
	host := ExecEvent("Site - Lab", eventAlertFor("host", "W", "firing"))
	require.Equal(t, "host:nil", host.Id)
	require.Equal(t, "(Site - Lab) [WARNING] project admin instance vm1 (10.0.0.5) is unreachable", host.Message)
	require.Equal(t, "WARNING", host.Level)
	require.Equal(t, "OK", host.PreviousLevel)

	instance := ExecEvent("Site - Lab", eventAlertFor("instance", "E", "firing"))
	require.Equal(t, "instance:nil", instance.Id)
	require.Equal(t, "(Site - Lab) [CRITICAL] Site - Lab project admin instance vm1 (10.0.0.5) is unreachable", instance.Message,
		"an instance alert carries the prefix twice, as alert_events.tick's did")

	body, err := json.Marshal(host)
	require.NoError(t, err)
	var got map[string]any
	require.NoError(t, json.Unmarshal(body, &got))
	require.Equal(t, "2026-12-24T08:00:00Z", got["time"])
	series := got["data"].(map[string]any)["series"].([]any)[0].(map[string]any)
	require.Equal(t, "host", series["name"])
	require.Equal(t, map[string]any{"key": "NET00004W", "severity": "W", "category": "NET", "host": "cc1", "msgPrefix": "Site - Lab"}, series["tags"])
	require.Equal(t, []any{"time", "message", "metadata"}, series["columns"])
	require.Equal(t, []any{[]any{"2026-12-24T08:00:00Z", "project admin instance vm1 (10.0.0.5) is unreachable", `{ "ip": "10.0.0.5" }`}}, series["values"])
}

func TestExecEventHasTheTagsKapacitorGaveTheScripts(t *testing.T) {
	recs := parsed(t, `instance,category=CPU,instance=0c5e,key=CPU00006C,severity=C,tenant=9f1a,vm_name=web\ 1 message="m",metadata="{}" 1766534400`)
	a := EventAlerts(recs)[0]

	event := ExecEvent("Cube", WebhookAlert{Status: "firing", Labels: a.Labels, Annotations: a.Annotations, StartsAt: a.StartsAt})
	require.Equal(t, map[string]string{
		"category": "CPU", "instance": "0c5e", "key": "CPU00006C", "msgPrefix": "Cube",
		"severity": "C", "tenant": "9f1a", "vm_name": "web 1",
	}, event.Data.Series[0].Tags)
}

func TestRunExecsRunsTheResponseForEachFiringEvent(t *testing.T) {
	calls := make(chan []string, 10)
	original := runExec
	runExec = func(execType, name string, event []byte) {
		var e KapacitorEvent
		_ = json.Unmarshal(event, &e)
		calls <- []string{execType, name, e.Level}
	}
	t.Cleanup(func() { runExec = original })

	threshold := eventAlertFor("host", "C", "firing")
	threshold.Labels["kind"] = "threshold"
	started := RunExecs("shell", "fix", "Cube", []WebhookAlert{
		eventAlertFor("host", "W", "firing"),
		eventAlertFor("host", "C", "resolved"),
		threshold,
		eventAlertFor("system", "I", "firing"),
	})
	require.Equal(t, 2, started)

	got := [][]string{}
	for range 2 {
		select {
		case c := <-calls:
			got = append(got, c)
		case <-time.After(5 * time.Second):
			t.Fatal("the responses did not run")
		}
	}
	sort.Slice(got, func(i, j int) bool { return got[i][2] < got[j][2] })
	require.Equal(t, [][]string{{"shell", "fix", "INFO"}, {"shell", "fix", "WARNING"}}, got)
}
