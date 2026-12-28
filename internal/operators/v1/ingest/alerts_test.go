package ingest

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/bigstack-oss/cube-cos-api/internal/config"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

// withStore gives a test an empty queue and memory, and MongoDB holding the given starts.
func withStore(t *testing.T, find timesFinder) {
	t.Helper()
	events = newQueue(queueLimit)
	stored = newMemory()
	original := findTimes
	findTimes = find
	t.Cleanup(func() {
		events = newQueue(queueLimit)
		stored = newMemory()
		findTimes = original
	})
}

func noRecords(context.Context, string, []primitive.ObjectID) ([]time.Time, error) {
	return nil, nil
}

var start = time.Date(2026, 12, 24, 8, 0, 30, 0, time.UTC)

func memAlert(fingerprint string, startsAt time.Time) WebhookAlert {
	return WebhookAlert{
		Status: "firing",
		Labels: map[string]string{
			"alertname": "MEM00003C", "kind": "threshold", "alert_type": "host",
			"category": "MEM", "severity": "C", "key": "MEM00003C", "host": "cc1", "_band": "x",
		},
		Annotations: map[string]string{
			"message":  `host "cc1" mem usage 97% exceeds threshold 95%`,
			"metadata": `{ "category": "mem", "host": "cc1" }`,
			"tag_node": "cc2",
			"summary":  "not a field",
		},
		StartsAt:    startsAt,
		Fingerprint: fingerprint,
	}
}

func TestAThresholdAlertIsTheRecordKapacitorPosted(t *testing.T) {
	withStore(t, noRecords)

	n, err := StoreThresholdAlerts(context.Background(), []WebhookAlert{memAlert("f1", start)})
	require.NoError(t, err)
	require.Equal(t, 1, n)

	recs := events.peek(10)
	require.Len(t, recs, 1)
	require.Equal(t, "host", recs[0].Collection)
	doc := recs[0].Doc
	require.Equal(t, "_id", doc[0].Key)
	require.Equal(t, windowId("f1", start.Unix()/90), doc[0].Value)
	require.Equal(t, bson.E{Key: "time", Value: start}, doc[1])
	require.Equal(t, bson.D{
		{Key: "category", Value: "MEM"},
		{Key: "host", Value: "cc1"},
		{Key: "key", Value: "MEM00003C"},
		{Key: "node", Value: "cc2"},
		{Key: "severity", Value: "C"},
		{Key: "message", Value: `host "cc1" mem usage 97% exceeds threshold 95%`},
		{Key: "metadata", Value: `{ "category": "mem", "host": "cc1" }`},
	}, doc[2:])
}

func TestAThresholdAlertIsRecordedOncePerStart(t *testing.T) {
	inMongo := []time.Time{}
	withStore(t, func(context.Context, string, []primitive.ObjectID) ([]time.Time, error) {
		return inMongo, nil
	})
	store := func(a WebhookAlert) int {
		n, err := StoreThresholdAlerts(context.Background(), []WebhookAlert{a})
		require.NoError(t, err)
		return n
	}

	require.Equal(t, 1, store(memAlert("f1", start)))
	require.Equal(t, 0, store(memAlert("f1", start)), "sent again an hour on")
	resolved := memAlert("f1", start)
	resolved.Status = "resolved"
	require.Equal(t, 0, store(resolved), "sent once more as it resolves")
	require.Equal(t, 0, store(memAlert("f1", start.Add(-80*time.Second))), "a copy that started earlier, in the window before")
	require.Equal(t, 1, store(memAlert("f2", start)), "another alert")

	// once the memory has forgotten it, MongoDB still has it
	stored = newMemory()
	inMongo = []time.Time{start}
	require.Equal(t, 0, store(memAlert("f1", start.Add(85*time.Second))))
	require.Equal(t, 1, store(memAlert("f1", start.Add(150*time.Second))), "a new start, two minutes on")
	require.Equal(t, 3, events.len())
}

func TestANewStartInTheNextWindowIsANewRecord(t *testing.T) {
	withStore(t, noRecords)
	first := time.Unix(1766563200, 0).UTC() // a window's first second
	n, err := StoreThresholdAlerts(context.Background(), []WebhookAlert{memAlert("f1", first)})
	require.NoError(t, err)
	require.Equal(t, 1, n)

	// 120 s on: the next window but one start apart by more than the tolerance
	n, err = StoreThresholdAlerts(context.Background(), []WebhookAlert{memAlert("f1", first.Add(120*time.Second))})
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.NotEqual(t, events.peek(2)[0].Doc[0].Value, events.peek(2)[1].Doc[0].Value)
}

func TestWhatIsNotAThresholdAlertIsSkipped(t *testing.T) {
	withStore(t, noRecords)
	event := memAlert("f1", start)
	event.Labels["kind"] = "event"
	audit := memAlert("f2", start)
	audit.Labels["alert_type"] = "audit"
	noPrint := memAlert("", start)
	noStart := memAlert("f3", time.Time{})

	n, err := StoreThresholdAlerts(context.Background(), []WebhookAlert{event, audit, noPrint, noStart})
	require.NoError(t, err)
	require.Zero(t, n)
	require.Zero(t, events.len())
}

func TestNoLookupNoRecord(t *testing.T) {
	withStore(t, func(context.Context, string, []primitive.ObjectID) ([]time.Time, error) {
		return nil, errors.New("no primary")
	})

	_, err := StoreThresholdAlerts(context.Background(), []WebhookAlert{memAlert("f1", start)})
	require.Error(t, err)
	require.Zero(t, events.len())
}

func TestAFullQueueRecordsNothing(t *testing.T) {
	withStore(t, noRecords)
	events = newQueue(0)

	_, err := StoreThresholdAlerts(context.Background(), []WebhookAlert{memAlert("f1", start)})
	require.ErrorIs(t, err, ErrFull)
	require.Empty(t, stored.starts([]primitive.ObjectID{windowId("f1", start.Unix()/90)}, time.Now()),
		"what was not queued is not remembered, so the retry stores it")
}

func TestAThresholdRecordNotifies(t *testing.T) {
	withStore(t, noRecords)
	withCallers(t, config.Ingest{Callers: []config.IngestCaller{{Name: AlertmanagerCaller, Password: "p", Notify: true}}})
	n := withNotifiers(t, 1)[0]

	_, err := StoreThresholdAlerts(context.Background(), []WebhookAlert{memAlert("f1", start)})
	require.NoError(t, err)
	require.Len(t, n.batches, 1)
	alert := (<-n.batches).alerts[0]
	require.Equal(t, "event", alert.Labels["kind"])
	require.Equal(t, "MEM00003C", alert.Labels["key"])
	require.Equal(t, windowId("f1", start.Unix()/90).Hex(), alert.Labels["record"])
	require.Equal(t, "cc1", alert.Annotations["reporter"])
}

func TestMemoryForgets(t *testing.T) {
	m := newMemory()
	id := windowId("f1", 1)
	now := time.Now()
	m.add(map[primitive.ObjectID]time.Time{id: start}, now)
	require.Equal(t, []time.Time{start}, m.starts([]primitive.ObjectID{id}, now.Add(rememberFor)))
	require.Empty(t, m.starts([]primitive.ObjectID{id}, now.Add(rememberFor+time.Second)))

	m.add(nil, now.Add(rememberFor+time.Second))
	require.Empty(t, m.records)
}
