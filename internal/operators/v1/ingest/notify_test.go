package ingest

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/bigstack-oss/cube-cos-api/internal/config"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

// withNotifiers stands queue-only notifiers in for the configured Alertmanagers.
func withNotifiers(t *testing.T, count int) []*notifier {
	t.Helper()
	ns := []*notifier{}
	for i := range count {
		ns = append(ns, newNotifier(fmt.Sprintf("http://am%d:9093/", i)))
	}
	notifiersMu.Lock()
	original := notifiers
	notifiers = ns
	notifiersMu.Unlock()
	t.Cleanup(func() {
		notifiersMu.Lock()
		notifiers = original
		notifiersMu.Unlock()
	})

	return ns
}

func parsed(t *testing.T, body string) []Record {
	t.Helper()
	recs, refused := Parse([]byte(body), time.Second, time.Now())
	require.Empty(t, refused)
	return recs
}

func TestEventAlertCarriesWhatTheTemplatesRead(t *testing.T) {
	recs := parsed(t, `host,category=CPU,host=cc1,key=CPU00003C,severity=C message="host \"cc1\" cpu usage 99% exceeds threshold 95%",metadata="{ \"host\": \"cc1\" }" 1766534400`)

	alerts := EventAlerts(recs)
	require.Len(t, alerts, 1)
	a := alerts[0]
	id := recs[0].Doc[0].Value.(primitive.ObjectID)
	require.Equal(t, map[string]string{
		"alertname": "CPU00003C", "kind": "event", "alert_type": "host", "key": "CPU00003C",
		"severity": "C", "category": "CPU", "record": id.Hex(),
	}, a.Labels)
	require.Equal(t, map[string]string{
		"message":  `host "cc1" cpu usage 99% exceeds threshold 95%`,
		"metadata": `{ "host": "cc1" }`,
		"reporter": "cc1",
	}, a.Annotations)
	require.True(t, a.StartsAt.Equal(time.Unix(1766534400, 0)))
}

func TestOnlyEventsThatRaiseALevelNotify(t *testing.T) {
	recs := parsed(t, "system,key=A,severity=I x=1i\n"+
		"instance,key=B,severity=W x=1i\n"+
		"host,key=C,severity=E x=1i\n"+
		"audit,key=D,severity=C x=1i\n"+
		"health,key=E,severity=C x=1i\n"+
		"host,key=F,severity=X x=1i\n"+
		"host,key=G x=1i\n")

	keys := []string{}
	for _, a := range EventAlerts(recs) {
		keys = append(keys, a.Labels["key"])
	}
	require.Equal(t, []string{"A", "B", "C"}, keys)

	// two identical events are two alerts
	twice := EventAlerts(parsed(t, "host,key=A,severity=W x=1i 1\nhost,key=A,severity=W x=1i 1\n"))
	require.Len(t, twice, 2)
	require.NotEqual(t, twice[0].Labels["record"], twice[1].Labels["record"])
}

func TestOnlyNotifyingCallersNotify(t *testing.T) {
	withCallers(t, config.Ingest{Callers: []config.IngestCaller{
		{Name: "hex_sdk", Password: "p1"},
		{Name: "logstash", Password: "p2", Notify: true},
	}})
	ns := withNotifiers(t, 2)
	recs := parsed(t, "host,key=A,severity=W x=1i\naudit,key=B,severity=W x=1i\n")

	Notify("hex_sdk", recs)
	Notify("nobody", recs)
	Notify("logstash", parsed(t, "audit,key=B,severity=W x=1i\n"))
	require.Empty(t, ns[0].batches)

	before := time.Now()
	Notify("logstash", recs)
	require.Len(t, ns[0].batches, 1)
	require.Len(t, ns[1].batches, 1)
	b := <-ns[0].batches
	require.Same(t, b, <-ns[1].batches, "every Alertmanager gets the same batch")
	require.Len(t, b.alerts, 1)
	require.Equal(t, "A", b.alerts[0].Labels["key"])
	require.False(t, b.alerts[0].EndsAt.Before(before.Add(notifyHold)), "it ends notifyHold after the ingest took it")
	require.False(t, b.alerts[0].EndsAt.After(time.Now().Add(notifyHold)))
	require.Zero(t, b.taken.Load())
}

func TestAFullQueueDropsTheBatch(t *testing.T) {
	n := newNotifier("http://am:9093")
	for range notifyLimit {
		n.queue(&batch{alerts: []Alert{{}}})
	}
	n.queue(&batch{alerts: []Alert{{}}})
	n.queue(&batch{alerts: []Alert{{}}})
	require.Len(t, n.batches, notifyLimit)
	require.Equal(t, 2, n.dropped)

	n.drained()
	require.Zero(t, n.dropped)
}

func TestHoldEndsTheAlertsTogether(t *testing.T) {
	now := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
	past := now.Add(-time.Hour)
	alerts := []Alert{
		{Labels: map[string]string{"key": "A"}, StartsAt: past},
		{Labels: map[string]string{"key": "B"}, StartsAt: now.Add(time.Hour)},
	}

	hold(alerts, now)
	require.True(t, alerts[0].StartsAt.Equal(past))
	require.True(t, alerts[1].StartsAt.Equal(now), "a start after the end becomes now")
	for _, a := range alerts {
		require.True(t, a.EndsAt.Equal(now.Add(notifyHold)))
	}
}

// alertmanager stands in for one, answering status and handing over what it was posted.
func alertmanager(t *testing.T, status *int) (*httptest.Server, chan []Alert) {
	t.Helper()
	posted := make(chan []Alert, 10)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/api/v2/alerts", r.URL.Path)
		body, _ := io.ReadAll(r.Body)
		var got []Alert
		_ = json.Unmarshal(body, &got)
		posted <- got
		w.WriteHeader(*status)
	}))
	t.Cleanup(server.Close)

	return server, posted
}

func TestPostSendsTheBatchAsQueued(t *testing.T) {
	status := http.StatusOK
	server, posted := alertmanager(t, &status)
	now := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
	batch := []Alert{{Labels: map[string]string{"key": "A"}, StartsAt: now}}
	hold(batch, now)
	n := newNotifier(server.URL + "/")

	retry, err := n.post(context.Background(), batch)
	require.NoError(t, err)
	require.False(t, retry)
	got := <-posted
	require.Len(t, got, 1)
	require.True(t, got[0].StartsAt.Equal(now))
	require.True(t, got[0].EndsAt.Equal(now.Add(notifyHold)), "a retry sends the same end")

	status = http.StatusBadRequest
	retry, err = n.post(context.Background(), batch)
	require.Error(t, err)
	require.False(t, retry)

	status = http.StatusServiceUnavailable
	retry, err = n.post(context.Background(), batch)
	require.Error(t, err)
	require.True(t, retry)
}

func heldBatch(key string, now time.Time) *batch {
	alerts := []Alert{{Labels: map[string]string{"key": key}}}
	hold(alerts, now)
	return &batch{alerts: alerts}
}

func TestABatchIsDueUntilItEndsOrAnotherAlertmanagerHasHadItAWhile(t *testing.T) {
	now := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
	b := heldBatch("A", now)
	require.True(t, b.due(now))
	require.True(t, b.due(now.Add(notifyHold-time.Second)), "no Alertmanager took it: due until it ends")
	require.False(t, b.due(now.Add(notifyHold)))

	b.take(now.Add(time.Second))
	b.take(now.Add(time.Minute))
	require.Equal(t, now.Add(time.Second).UnixNano(), b.taken.Load(), "the first take counts")
	require.True(t, b.due(now.Add(time.Second+takeWindow-time.Millisecond)))
	require.False(t, b.due(now.Add(time.Second+takeWindow)))
}

// An Alertmanager that comes back does not get what its peers took a while ago, nor what ended
// (#767 HA test): taken late, those alerts fire on a group timer of their own and go out twice.
func TestLateBatchesAreLeftToThePeers(t *testing.T) {
	status := http.StatusOK
	server, posted := alertmanager(t, &status)
	n := newNotifier(server.URL)
	now := time.Now()
	ended := heldBatch("ended", now.Add(-notifyHold))
	takenLongAgo := heldBatch("taken-long-ago", now)
	takenLongAgo.take(now.Add(-2 * takeWindow))
	takenJustNow := heldBatch("taken-just-now", now)
	takenJustNow.take(now)
	untaken := heldBatch("untaken", now)
	for _, b := range []*batch{ended, takenLongAgo, takenJustNow, untaken} {
		n.queue(b)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go n.run(ctx)

	keys := []string{}
	for range 2 {
		got := <-posted
		require.Len(t, got, 1)
		keys = append(keys, got[0].Labels["key"])
	}
	require.Equal(t, []string{"taken-just-now", "untaken"}, keys, "the batches go in order")
	require.Eventually(t, func() bool { return untaken.taken.Load() != 0 }, time.Second, 10*time.Millisecond)
}

func TestNotifiersFollowTheConfig(t *testing.T) {
	withCallers(t, config.Ingest{Alertmanager: config.IngestAlertmanager{Urls: []string{"http://a:9093", "", "http://b:9093"}}})
	notifiersMu.Lock()
	original := notifiers
	notifiersMu.Unlock()
	t.Cleanup(func() {
		notifiersMu.Lock()
		notifiers = original
		notifiersMu.Unlock()
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startNotifiers(ctx)

	urls := []string{}
	for _, n := range notifiers {
		urls = append(urls, n.url)
	}
	require.Equal(t, []string{"http://a:9093", "http://b:9093"}, urls)
}
