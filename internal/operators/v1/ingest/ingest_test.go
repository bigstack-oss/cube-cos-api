package ingest

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bigstack-oss/cube-cos-api/internal/config"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/mongo"
)

func records(collections ...string) []Record {
	out := []Record{}
	for _, c := range collections {
		out = append(out, Record{Collection: c})
	}

	return out
}

func TestQueueTakesARequestWholeOrNotAtAll(t *testing.T) {
	q := newQueue(3)
	require.NoError(t, q.push(records("audit", "audit")))
	require.ErrorIs(t, q.push(records("health", "health")), ErrFull)
	require.Equal(t, 2, q.len())

	require.NoError(t, q.push(records("health")))
	require.Equal(t, 3, q.len())
}

func TestQueueKeepsRecordsUntilDropped(t *testing.T) {
	q := newQueue(10)
	require.NoError(t, q.push(records("audit", "health", "system")))

	batch := q.peek(2)
	require.Equal(t, "audit", batch[0].Collection)
	require.Equal(t, 3, q.len())

	q.drop(len(batch))
	require.Equal(t, 1, q.len())
	require.Equal(t, "system", q.peek(5)[0].Collection)
}

func TestFlushInsertsOncePerCollection(t *testing.T) {
	got := map[string]int{}
	o := &Operator{insert: func(_ context.Context, collection string, docs []any) error {
		got[collection] += len(docs)
		return nil
	}}

	require.NoError(t, o.flush(context.Background(), records("audit", "health", "audit")))
	require.Equal(t, map[string]int{"audit": 2, "health": 1}, got)
}

func TestSettle(t *testing.T) {
	duplicate := mongo.WriteError{Code: duplicateKey, Message: "E11000"}
	refused := mongo.WriteError{Code: 121, Message: "validation"}

	require.NoError(t, settle(nil))
	require.NoError(t, settle(mongo.BulkWriteException{WriteErrors: []mongo.BulkWriteError{{WriteError: duplicate}}}),
		"a record an earlier try stored counts as stored")
	require.NoError(t, settle(mongo.BulkWriteException{WriteErrors: []mongo.BulkWriteError{{WriteError: refused}}}),
		"a record the database refuses is dropped, not retried")
	require.Error(t, settle(mongo.BulkWriteException{WriteConcernError: &mongo.WriteConcernError{Code: 64}}),
		"a write concern error is retried")
	require.Error(t, settle(errors.New("server selection error: no primary")), "no primary is retried")
}

func TestRunRetriesUntilAPrimaryIsBack(t *testing.T) {
	events = newQueue(queueLimit)
	t.Cleanup(func() { events = newQueue(queueLimit) })

	attempts := 0
	stored := make(chan int, 1)
	o := &Operator{insert: func(_ context.Context, _ string, docs []any) error {
		attempts++
		if attempts == 1 {
			return errors.New("no primary")
		}
		stored <- len(docs)
		return nil
	}}
	require.NoError(t, o.Init())
	go o.Run()
	t.Cleanup(o.Stop)

	require.NoError(t, Store(records("audit", "audit")))
	select {
	case n := <-stored:
		require.Equal(t, 2, n)
	case <-time.After(5 * time.Second):
		t.Fatal("the queued records were not stored after the retry")
	}

	require.Eventually(t, func() bool { return events.len() == 0 }, 2*time.Second, 10*time.Millisecond)
}

func withCallers(t *testing.T, ingest config.Ingest) {
	t.Helper()
	original := config.Opts.Spec.Ingest
	config.Opts.Spec.Ingest = ingest
	t.Cleanup(func() { config.Opts.Spec.Ingest = original })
}

func TestAuthenticate(t *testing.T) {
	withCallers(t, config.Ingest{Callers: []config.IngestCaller{
		{Name: "hex_sdk", Password: "p1"},
		{Name: "logstash", Password: "p2", Forward: true},
		{Name: "nopass"},
	}})

	name, ok := Authenticate("logstash", "p2")
	require.True(t, ok)
	require.Equal(t, "logstash", name)

	for _, c := range [][2]string{{"logstash", "p1"}, {"hex_sdk", ""}, {"nopass", ""}, {"", ""}, {"admin", "p1"}} {
		_, ok := Authenticate(c[0], c[1])
		require.False(t, ok, c)
	}
}

func TestOnlyForwardingCallersAreForwarded(t *testing.T) {
	withCallers(t, config.Ingest{
		Callers: []config.IngestCaller{{Name: "hex_sdk", Password: "p1"}, {Name: "logstash", Password: "p2", Forward: true}},
		Forward: config.IngestForward{Url: "http://kapacitor:9092/write?db=events&rp=def"},
	})
	for len(forwards) > 0 {
		<-forwards
	}

	Forward("hex_sdk", []byte("audit x=1i"), "ns")
	require.Empty(t, forwards)

	Forward("logstash", []byte(" \r\n"), "ms")
	require.Empty(t, forwards)

	// The ingest refuses the cpu line, and it goes on all the same: InfluxDB took it before.
	body := "system x=1i\ncpu,host=cc1 usage=1\n"
	Forward("logstash", []byte(body), "ms")
	require.Len(t, forwards, 1)
	batch := <-forwards
	require.Equal(t, body, batch.body)
	require.Equal(t, "ms", batch.precision)
}

func TestPostRetriesOnlyWhatTheReceiverCouldNotTakeYet(t *testing.T) {
	status := http.StatusNoContent
	var query string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.RawQuery
		w.WriteHeader(status)
	}))
	defer server.Close()
	withCallers(t, config.Ingest{Forward: config.IngestForward{Url: server.URL + "/write?db=events&rp=def"}})

	retry, err := post(context.Background(), forwardBatch{body: "system x=1i", precision: "ms"})
	require.NoError(t, err)
	require.False(t, retry)
	require.ElementsMatch(t, []string{"db=events", "rp=def", "precision=ms"}, strings.Split(query, "&"))

	status = http.StatusBadRequest
	retry, err = post(context.Background(), forwardBatch{body: "x", precision: "ns"})
	require.Error(t, err)
	require.False(t, retry)

	status = http.StatusServiceUnavailable
	retry, err = post(context.Background(), forwardBatch{body: "x", precision: "ns"})
	require.Error(t, err)
	require.True(t, retry)
}
