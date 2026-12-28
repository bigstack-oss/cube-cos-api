// Package ingest stores the events written through cube-cos-api's ingest (#674): the audit,
// health, system, host and instance records that went to InfluxDB's events database.
package ingest

import (
	"context"
	"errors"
	"time"

	bsmongo "github.com/bigstack-oss/bigstack-dependency-go/pkg/mongo"
	"github.com/bigstack-oss/cube-cos-api/internal/service"
	log "go-micro.dev/v5/logger"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const (
	module = "ingest"

	// About 11 hours of audit at the ~2.5 records a second a control sees: enough to outlast a
	// replica set that has lost its primary, small enough to keep in memory.
	queueLimit = 100000
	batchSize  = 1000

	insertTimeout = 10 * time.Second
	stopTimeout   = 5 * time.Second
	maxBackoff    = 30 * time.Second
)

var events = newQueue(queueLimit)

func init() {
	service.RegisterOperator(module, &Operator{insert: insertMany})
}

// Store queues the records for MongoDB. It returns ErrFull, and queues none of them, when they
// would not fit.
func Store(records []Record) error {
	return events.push(records)
}

type inserter func(ctx context.Context, collection string, docs []any) error

// Operator writes the queued records to MongoDB, in batches, in the order they came.
type Operator struct {
	insert inserter
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
}

func (o *Operator) Name() string {
	return module
}

func (o *Operator) Init() error {
	o.ctx, o.cancel = context.WithCancel(context.Background())
	o.done = make(chan struct{})
	return nil
}

func (o *Operator) Run() {
	defer close(o.done)
	startNotifiers(o.ctx)

	backoff := time.Second
	for {
		select {
		case <-o.ctx.Done():
			return
		case <-events.ready:
		}

		for events.len() > 0 {
			batch := events.peek(batchSize)
			err := o.flush(o.ctx, batch)
			if err == nil {
				events.drop(len(batch))
				backoff = time.Second
				continue
			}

			log.Warnf("ingest: %d events wait for MongoDB, retrying in %s(%v)", events.len(), backoff, err)
			if !sleep(o.ctx, backoff) {
				return
			}
			backoff = min(backoff*2, maxBackoff)
		}
	}
}

// Stop makes one last attempt at what is still queued. Whatever that cannot store is lost with
// the process.
func (o *Operator) Stop() {
	if o.cancel == nil {
		return
	}

	o.cancel()
	<-o.done

	ctx, cancel := context.WithTimeout(context.Background(), stopTimeout)
	defer cancel()
	for events.len() > 0 {
		batch := events.peek(batchSize)
		err := o.flush(ctx, batch)
		if err != nil {
			log.Errorf("ingest: lost %d events at shutdown(%v)", events.len(), err)
			return
		}
		events.drop(len(batch))
	}
}

// flush stores a batch, one insert per collection. An error means the whole batch stays queued
// and is tried again; what an earlier try did store then comes back as a duplicate _id, which
// settle counts as stored.
func (o *Operator) flush(ctx context.Context, batch []Record) error {
	byCollection := map[string][]any{}
	for _, r := range batch {
		byCollection[r.Collection] = append(byCollection[r.Collection], r.Doc)
	}

	for collection, docs := range byCollection {
		insertCtx, cancel := context.WithTimeout(ctx, insertTimeout)
		err := settle(o.insert(insertCtx, collection, docs))
		cancel()
		if err != nil {
			return err
		}
	}

	return nil
}

func insertMany(ctx context.Context, collection string, docs []any) error {
	cli, err := bsmongo.GetGlobalHelper().NewCollCli(Database, collection)
	if err != nil {
		return err
	}

	_, err = cli.InsertMany(ctx, docs, options.InsertMany().SetOrdered(false))
	return err
}

const duplicateKey = 11000

// settle sorts the error of an unordered insert. A duplicate key is a record an earlier try
// stored. Any other write error belongs to its record alone, which a retry would only see
// refused again, so it is logged and dropped. What is left -- no primary, the network, a write
// concern error -- is the batch's to retry.
func settle(err error) error {
	if err == nil {
		return nil
	}

	var bulk mongo.BulkWriteException
	if !errors.As(err, &bulk) || bulk.WriteConcernError != nil {
		return err
	}

	for _, e := range bulk.WriteErrors {
		if e.Code != duplicateKey {
			log.Errorf("ingest: MongoDB refused an event, dropped it(%d: %s)", e.Code, e.Message)
		}
	}

	return nil
}

// sleep waits for d, and reports false if the operator stopped meanwhile.
func sleep(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
