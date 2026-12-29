package ingest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bigstack-oss/cube-cos-api/internal/config"
	log "go-micro.dev/v5/logger"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

// Event alerts (#767). Kapacitor's alert_events.tick alerted on every system, host and instance
// point written through it -- Logstash's event mappers and its own threshold tasks -- and its
// topic handlers sent them to the triggers' receivers. Here the records of the callers marked
// notify go to every control's Alertmanager as alerts of their own, labelled kind="event", and
// its routes send them to the receivers. Alertmanager's clustering sends each one once, so every
// Alertmanager gets every alert. hex_sdk's records are not notified: they never reached
// Kapacitor either.

const (
	notifyLimit   = 1000
	notifyTimeout = 5 * time.Second

	// An event has no end of its own, and Alertmanager notifies an alert only while it fires,
	// so each one ends this long after the ingest takes it, at the same time on every
	// Alertmanager. The cluster's notification log, not the alert, is what keeps it from going
	// out twice.
	notifyHold = 5 * time.Minute

	// An Alertmanager that could not take a batch gets it later only while no other has it, or
	// within this long of the first that did: its peers send what they took. Taken late, an
	// alert ticks there on a group timer of its own; firing at a tick, it waits for its turn in
	// the cluster, a peer logs it ended meanwhile, and it goes out a second time.
	takeWindow = 10 * time.Second

	alertsPath = "/api/v2/alerts"
)

var (
	// The record classes that notify, as Kapacitor's three streams did, and the severities
	// that raise a level: a record with another severity alerted nothing under Kapacitor.
	notifyClasses = map[string]bool{"system": true, "host": true, "instance": true}
	notifyLevels  = map[string]bool{"I": true, "W": true, "E": true, "C": true}

	notifiersMu  sync.RWMutex
	notifiers    []*notifier
	notifyClient = &http.Client{Timeout: notifyTimeout}
)

// Alert is an alert as Alertmanager's API v2 takes it.
type Alert struct {
	Labels      map[string]string `json:"labels"`
	Annotations map[string]string `json:"annotations,omitempty"`
	StartsAt    time.Time         `json:"startsAt"`
	EndsAt      time.Time         `json:"endsAt"`
}

// Notify queues the event alerts of a caller's records, if the caller is one whose records
// notify.
func Notify(caller string, records []Record) {
	c, found := callerNamed(caller)
	if !found || !c.Notify {
		return
	}

	alerts := EventAlerts(records)
	if len(alerts) == 0 {
		return
	}
	hold(alerts, time.Now())
	b := &batch{alerts: alerts}

	notifiersMu.RLock()
	defer notifiersMu.RUnlock()
	for _, n := range notifiers {
		n.queue(b)
	}
}

// batch is the event alerts of one Notify, queued for every Alertmanager.
type batch struct {
	alerts []Alert
	taken  atomic.Int64 // when the first Alertmanager took it, Unix nanoseconds; 0 until then
}

// take notes when the first Alertmanager took the batch.
func (b *batch) take(now time.Time) {
	b.taken.CompareAndSwap(0, now.UnixNano())
}

// due tells whether the batch is still to go to an Alertmanager that has not taken it: its
// alerts have not ended, and no other Alertmanager took it, or one did within takeWindow.
func (b *batch) due(now time.Time) bool {
	if !now.Before(b.alerts[0].EndsAt) {
		return false
	}

	taken := b.taken.Load()
	return taken == 0 || now.Sub(time.Unix(0, taken)) < takeWindow
}

// EventAlerts makes an event alert of each record that notifies: labels kind="event",
// alert_type (the record class), key, severity, category, and record, the record's id, so two
// identical events are two alerts; annotations message, metadata, reporter, the host that
// wrote it, and tag_* for the record's other tags. config_alertmanager's routes match the
// triggers on the labels, the templates in core/alertmanager/cube.tmpl read the first three
// annotations, and the exec responses all of them.
func EventAlerts(records []Record) []Alert {
	alerts := []Alert{}
	for _, r := range records {
		alert, ok := eventAlert(r)
		if ok {
			alerts = append(alerts, alert)
		}
	}

	return alerts
}

func eventAlert(r Record) (Alert, bool) {
	if !notifyClasses[r.Collection] {
		return Alert{}, false
	}

	severity := text(lookup(r.Doc, "severity"))
	if !notifyLevels[severity] {
		return Alert{}, false
	}

	key := text(lookup(r.Doc, "key"))
	name := key
	if name == "" {
		name = r.Collection
	}

	labels := map[string]string{
		"alertname":  name,
		"kind":       "event",
		"alert_type": r.Collection,
		"severity":   severity,
	}
	if id, ok := lookup(r.Doc, "_id").(primitive.ObjectID); ok {
		labels["record"] = id.Hex()
	}
	set(labels, "key", key)
	set(labels, "category", text(lookup(r.Doc, "category")))

	annotations := map[string]string{}
	set(annotations, "message", text(lookup(r.Doc, "message")))
	set(annotations, "metadata", text(lookup(r.Doc, "metadata")))
	set(annotations, "reporter", text(lookup(r.Doc, "host")))
	for name, value := range r.Tags {
		if labels[name] == "" && name != "host" {
			set(annotations, "tag_"+name, value)
		}
	}

	startsAt, _ := lookup(r.Doc, "time").(time.Time)
	return Alert{Labels: labels, Annotations: annotations, StartsAt: startsAt}, true
}

// hold makes the alerts end notifyHold after now. An event time after that, a writer's clock
// ahead of this one, becomes now: Alertmanager refuses an alert that ends before it starts.
func hold(alerts []Alert, now time.Time) {
	endsAt := now.Add(notifyHold)
	for i := range alerts {
		if !alerts[i].StartsAt.Before(endsAt) {
			alerts[i].StartsAt = now
		}
		alerts[i].EndsAt = endsAt
	}
}

func lookup(doc bson.D, key string) any {
	for _, e := range doc {
		if e.Key == key {
			return e.Value
		}
	}

	return nil
}

func text(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case string:
		return v
	default:
		return fmt.Sprint(v)
	}
}

// set leaves out an empty value, which Alertmanager reads as no label at all.
func set(m map[string]string, key, value string) {
	if value != "" {
		m[key] = value
	}
}

// notifier sends the event alerts to one Alertmanager, in order, from a queue of its own, so
// one that is down holds back none of the others.
type notifier struct {
	url     string
	batches chan *batch

	mu      sync.Mutex
	dropped int
	skipped int
}

func newNotifier(url string) *notifier {
	return &notifier{
		url:     strings.TrimRight(url, "/"),
		batches: make(chan *batch, notifyLimit),
	}
}

// startNotifiers makes a notifier for each Alertmanager in the config, sending until ctx ends.
func startNotifiers(ctx context.Context) {
	notifiersMu.Lock()
	defer notifiersMu.Unlock()

	notifiers = nil
	for _, url := range config.Opts.Spec.Ingest.Alertmanager.Urls {
		if url == "" {
			continue
		}

		n := newNotifier(url)
		notifiers = append(notifiers, n)
		go n.run(ctx)
	}
}

// queue drops the batch when the queue is full, as the Alertmanager has been unreachable that
// long: its peers still have the alerts. The first drop is logged, the count when it drains.
func (n *notifier) queue(b *batch) {
	select {
	case n.batches <- b:
		return
	default:
	}

	n.mu.Lock()
	n.dropped++
	first := n.dropped == 1
	n.mu.Unlock()
	if first {
		log.Warnf("ingest: the event alert queue for %s is full, dropping alerts until it drains", n.url)
	}
}

func (n *notifier) drained() {
	n.mu.Lock()
	dropped, skipped := n.dropped, n.skipped
	n.dropped, n.skipped = 0, 0
	n.mu.Unlock()
	if dropped > 0 || skipped > 0 {
		log.Warnf("ingest: %s is taking event alerts again, %d batches were dropped and %d left to its peers or ended meanwhile", n.url, dropped, skipped)
	}
}

func (n *notifier) skip() {
	n.mu.Lock()
	n.skipped++
	n.mu.Unlock()
}

// run sends the queued batches in order. A batch the Alertmanager could not take for now is
// sent again while it is due (see takeWindow), then left out; one it refused is dropped, since
// sending it again would only be refused again. Alertmanager stores the valid alerts of a batch
// it refuses.
func (n *notifier) run(ctx context.Context) {
	for {
		var b *batch
		select {
		case <-ctx.Done():
			return
		case b = <-n.batches:
		}

		backoff := time.Second
		for {
			if !b.due(time.Now()) {
				n.skip()
				break
			}

			retry, err := n.post(ctx, b.alerts)
			if err == nil {
				b.take(time.Now())
				n.drained()
				break
			}

			if !retry {
				log.Errorf("ingest: %s refused event alerts(%v)", n.url, err)
				break
			}

			log.Warnf("ingest: sending event alerts to %s failed, retrying in %s(%v)", n.url, backoff, err)
			if !sleep(ctx, backoff) {
				return
			}
			backoff = min(backoff*2, maxBackoff)
		}
	}
}

// post sends a batch as Notify queued it.
func (n *notifier) post(ctx context.Context, batch []Alert) (bool, error) {
	body, err := json.Marshal(batch)
	if err != nil {
		return false, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.url+alertsPath, bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := notifyClient.Do(req)
	if err != nil {
		return true, err
	}
	resp.Body.Close()

	switch {
	case resp.StatusCode < 300:
		return false, nil
	case resp.StatusCode < 500:
		return false, fmt.Errorf("%s answered %s", n.url, resp.Status)
	default:
		return true, fmt.Errorf("%s answered %s", n.url, resp.Status)
	}
}
