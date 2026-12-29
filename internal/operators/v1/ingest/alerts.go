package ingest

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"sort"
	"strings"
	"sync"
	"time"

	bsmongo "github.com/bigstack-oss/bigstack-dependency-go/pkg/mongo"
	log "go-micro.dev/v5/logger"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// The threshold alerts' records (#767). Kapacitor's threshold tasks posted a record for each
// alert; the Prometheus rules in cubecos core/prometheus/rules/cube-alerts.yml alert instead,
// and Alertmanager sends their kind="threshold" alerts to the records webhook, which writes the
// records here. A record then notifies like any other (Notify), so every mail is still made
// from a record.

// AlertmanagerCaller is the ingest caller Alertmanager's webhooks sign in as.
const AlertmanagerCaller = "alertmanager"

const (
	// How far apart two copies of one alert's start can be. Each control's Prometheus sees an
	// alert start at its own evaluation, up to a minute apart, and an Alertmanager keeps the
	// earliest start it has been sent, so a notification can go out before the earliest copy
	// arrived and the next one carry an earlier start.
	startTolerance = 90 * time.Second

	// How long a stored record is remembered here, for a copy that comes before the record
	// has left the queue for MongoDB.
	rememberFor = 10 * time.Minute
)

// WebhookMessage is what Alertmanager's webhook receiver posts.
type WebhookMessage struct {
	Version  string         `json:"version"`
	Status   string         `json:"status"`
	Receiver string         `json:"receiver"`
	Alerts   []WebhookAlert `json:"alerts"`
}

type WebhookAlert struct {
	Status      string            `json:"status"`
	Labels      map[string]string `json:"labels"`
	Annotations map[string]string `json:"annotations"`
	StartsAt    time.Time         `json:"startsAt"`
	EndsAt      time.Time         `json:"endsAt"`
	Fingerprint string            `json:"fingerprint"`
}

// The labels that make the alert rather than describe the event, so not tags of the record.
// Labels starting with _ are the rules' own as well.
var ruleLabels = map[string]bool{"alertname": true, "kind": true, "alert_type": true}

type timesFinder func(ctx context.Context, collection string, ids []primitive.ObjectID) ([]time.Time, error)

var (
	findTimes timesFinder = findRecordTimes
	stored                = newMemory()
)

// StoreThresholdAlerts writes a record for each threshold alert of a webhook call, once per
// alert and start: Alertmanager sends a firing alert again every hour, sends it once more when
// it resolves, and a retry or a second Alertmanager can send it twice. A resolved alert whose
// firing notification never came still gets its record. The new records then notify. It
// returns how many records it stored.
func StoreThresholdAlerts(ctx context.Context, alerts []WebhookAlert) (int, error) {
	records := []Record{}
	starts := map[primitive.ObjectID]time.Time{}
	for _, a := range alerts {
		if a.Labels["kind"] != "threshold" {
			continue
		}

		collection := a.Labels["alert_type"]
		if !notifyClasses[collection] || a.Fingerprint == "" || a.StartsAt.IsZero() {
			log.Warnf("ingest: threshold alert %s has no record class, fingerprint or start, skipped", a.Labels["alertname"])
			continue
		}

		id, seen, err := thresholdId(ctx, collection, a)
		if err != nil {
			return 0, err
		}
		if seen {
			continue
		}

		records = append(records, thresholdRecord(collection, id, a))
		starts[id] = a.StartsAt
	}

	err := Store(records)
	if err != nil {
		return 0, err
	}

	stored.add(starts, time.Now())
	Notify(AlertmanagerCaller, records)
	return len(records), nil
}

// thresholdId names an alert's record: the start of the 90-second window its start falls in,
// as an ObjectID's timestamp, then 8 bytes of its fingerprint's hash. A copy that started up to
// startTolerance apart has this window's id or a neighbour's, so looking up the three finds a
// record already written for it. Two starts of one alert in the same window cannot both be
// real: the rules evaluate every minute, so a resolved alert fires again two minutes on at
// the earliest.
func thresholdId(ctx context.Context, collection string, a WebhookAlert) (primitive.ObjectID, bool, error) {
	window := a.StartsAt.Unix() / int64(startTolerance/time.Second)
	ids := []primitive.ObjectID{
		windowId(a.Fingerprint, window-1),
		windowId(a.Fingerprint, window),
		windowId(a.Fingerprint, window+1),
	}

	if startedNear(stored.starts(ids, time.Now()), a.StartsAt) {
		return ids[1], true, nil
	}

	times, err := findTimes(ctx, collection, ids)
	if err != nil {
		return ids[1], false, err
	}

	return ids[1], startedNear(times, a.StartsAt), nil
}

func startedNear(times []time.Time, start time.Time) bool {
	for _, t := range times {
		if t.Sub(start).Abs() <= startTolerance {
			return true
		}
	}

	return false
}

func windowId(fingerprint string, window int64) primitive.ObjectID {
	var id primitive.ObjectID
	binary.BigEndian.PutUint32(id[:4], uint32(window*int64(startTolerance/time.Second)))
	sum := sha256.Sum256([]byte(fingerprint))
	copy(id[4:], sum[:8])
	return id
}

// thresholdRecord is the record a Kapacitor task's .post() wrote: the time the alert started,
// its labels as tags (not the rule's own), the tag_* annotations as tags a label could not
// carry (a label that changes while the alert holds would end it), and the message and
// metadata annotations as fields.
func thresholdRecord(collection string, id primitive.ObjectID, a WebhookAlert) Record {
	tags := map[string]string{}
	for name, value := range a.Labels {
		if !ruleLabels[name] && !strings.HasPrefix(name, "_") {
			tags[name] = value
		}
	}
	for name, value := range a.Annotations {
		tag, found := strings.CutPrefix(name, "tag_")
		if found && tag != "" {
			tags[tag] = value
		}
	}

	doc := bson.D{
		{Key: "_id", Value: id},
		{Key: "time", Value: a.StartsAt.UTC()},
	}
	names := make([]string, 0, len(tags))
	for name := range tags {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		doc = append(doc, bson.E{Key: documentKey(name), Value: tags[name]})
	}
	for _, name := range []string{"message", "metadata"} {
		value, found := a.Annotations[name]
		if found {
			doc = append(doc, bson.E{Key: name, Value: value})
		}
	}

	return Record{Collection: collection, Doc: doc, Tags: tags}
}

func findRecordTimes(ctx context.Context, collection string, ids []primitive.ObjectID) ([]time.Time, error) {
	cli, err := bsmongo.GetGlobalHelper().NewCollCli(Database, collection)
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, insertTimeout)
	defer cancel()
	cursor, err := cli.Find(ctx, bson.M{"_id": bson.M{"$in": ids}}, options.Find().SetProjection(bson.M{"time": 1}))
	if err != nil {
		return nil, err
	}

	docs := []struct {
		Time time.Time `bson:"time"`
	}{}
	err = cursor.All(ctx, &docs)
	if err != nil {
		return nil, err
	}

	times := make([]time.Time, 0, len(docs))
	for _, d := range docs {
		times = append(times, d.Time)
	}

	return times, nil
}

// memory holds the records stored lately: their ids, and when each alert started.
type memory struct {
	mu      sync.Mutex
	records map[primitive.ObjectID]remembered
}

type remembered struct {
	start  time.Time
	stored time.Time
}

func newMemory() *memory {
	return &memory{records: map[primitive.ObjectID]remembered{}}
}

func (m *memory) add(starts map[primitive.ObjectID]time.Time, now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()

	for id, r := range m.records {
		if now.Sub(r.stored) > rememberFor {
			delete(m.records, id)
		}
	}
	for id, start := range starts {
		m.records[id] = remembered{start: start, stored: now}
	}
}

// starts returns when the alerts of the remembered records among ids started.
func (m *memory) starts(ids []primitive.ObjectID, now time.Time) []time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()

	starts := []time.Time{}
	for _, id := range ids {
		r, found := m.records[id]
		if found && now.Sub(r.stored) <= rememberFor {
			starts = append(starts, r.start)
		}
	}

	return starts
}
