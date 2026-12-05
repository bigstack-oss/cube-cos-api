package ingest

import (
	"errors"
	"sync"
)

// ErrFull is answered with 503. The caller keeps its records and sends them again, as hex_sdk's
// spool and Logstash's http output both do.
var ErrFull = errors.New("the event queue is full, try again later")

// queue holds the accepted records until MongoDB has stored them. It is how the ingest rides out
// a replica set without a primary: records wait here and are written once a primary is back.
type queue struct {
	mu      sync.Mutex
	records []Record
	limit   int
	ready   chan struct{}
}

func newQueue(limit int) *queue {
	return &queue{
		limit: limit,
		ready: make(chan struct{}, 1),
	}
}

// push takes all of a request's records or none of them, so a refused caller can send the
// whole request again without any record being stored twice.
func (q *queue) push(records []Record) error {
	if len(records) == 0 {
		return nil
	}

	q.mu.Lock()
	if len(q.records)+len(records) > q.limit {
		q.mu.Unlock()
		return ErrFull
	}
	q.records = append(q.records, records...)
	q.mu.Unlock()

	select {
	case q.ready <- struct{}{}:
	default:
	}

	return nil
}

// peek returns up to n records from the front and leaves them queued: they keep counting against
// the limit until drop confirms they are stored.
func (q *queue) peek(n int) []Record {
	q.mu.Lock()
	defer q.mu.Unlock()

	n = min(n, len(q.records))
	return append([]Record(nil), q.records[:n]...)
}

func (q *queue) drop(n int) {
	q.mu.Lock()
	defer q.mu.Unlock()

	n = min(n, len(q.records))
	q.records = q.records[n:]
	if len(q.records) == 0 {
		q.records = nil
	}
}

func (q *queue) len() int {
	q.mu.Lock()
	defer q.mu.Unlock()

	return len(q.records)
}
