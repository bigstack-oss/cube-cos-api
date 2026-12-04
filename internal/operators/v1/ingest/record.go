package ingest

import (
	"bytes"
	"fmt"
	"math"
	"strings"
	"time"

	protocol "github.com/influxdata/line-protocol"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

// Database holds one collection per event class. cubecos (config_mongodb) creates the database,
// its collections and their TTL indexes on the record time.
const Database = "events"

// classes are the measurements the ingest stores, each in the collection of the same name.
var classes = map[string]bool{
	"audit":    true,
	"health":   true,
	"system":   true,
	"host":     true,
	"instance": true,
}

// Record is one accepted line: the document to store, and the line itself, which is what a
// forward sends on.
type Record struct {
	Collection string
	Doc        bson.D
	Line       string
}

type precision struct {
	unit time.Duration
	name string
}

// The precisions InfluxDB 1.x's /write takes, each with the name a forward sends on.
var precisions = map[string]precision{
	"":   {time.Nanosecond, "ns"},
	"n":  {time.Nanosecond, "ns"},
	"ns": {time.Nanosecond, "ns"},
	"u":  {time.Microsecond, "u"},
	"us": {time.Microsecond, "u"},
	"ms": {time.Millisecond, "ms"},
	"s":  {time.Second, "s"},
	"m":  {time.Minute, "m"},
	"h":  {time.Hour, "h"},
}

// ParsePrecision reads the precision query parameter. An empty one means nanoseconds, as it does
// for InfluxDB.
func ParsePrecision(value string) (time.Duration, string, error) {
	p, found := precisions[value]
	if !found {
		return 0, "", fmt.Errorf("unknown precision %q", value)
	}

	return p.unit, p.name, nil
}

// Parse reads line protocol a line at a time, so a bad line costs only itself, as a partial write
// does in InfluxDB. A line without a timestamp takes now, truncated to the precision.
func Parse(body []byte, unit time.Duration, now time.Time) ([]Record, []error) {
	handler := protocol.NewMetricHandler()
	handler.SetTimePrecision(unit)
	handler.SetTimeFunc(func() time.Time { return now })
	parser := protocol.NewParser(handler)

	records := []Record{}
	refused := []error{}
	for i, line := range bytes.Split(body, []byte("\n")) {
		line = bytes.TrimRight(line, " \t\r")
		if len(bytes.TrimSpace(line)) == 0 || line[0] == '#' {
			continue
		}

		metrics, err := parser.Parse(line)
		if err != nil {
			refused = append(refused, fmt.Errorf("line %d: %w", i+1, err))
			continue
		}

		for _, m := range metrics {
			record, err := newRecord(m, string(line))
			if err != nil {
				refused = append(refused, fmt.Errorf("line %d: %w", i+1, err))
				continue
			}

			records = append(records, record)
		}
	}

	return records, refused
}

// newRecord turns a metric into a document: the time, then the tags and fields as top-level
// fields. The _id is set here, not by the server, so that retrying an insert that may have
// partly succeeded cannot store a record twice.
func newRecord(m protocol.Metric, line string) (Record, error) {
	if !classes[m.Name()] {
		return Record{}, fmt.Errorf("measurement %q is not an event class", m.Name())
	}

	doc := bson.D{
		{Key: "_id", Value: primitive.NewObjectID()},
		{Key: "time", Value: m.Time()},
	}
	taken := map[string]bool{"_id": true, "time": true}
	for _, tag := range m.TagList() {
		key := documentKey(tag.Key)
		if taken[key] {
			return Record{}, fmt.Errorf("tag %q is a reserved or repeated key", tag.Key)
		}

		doc = append(doc, bson.E{Key: key, Value: tag.Value})
		taken[key] = true
	}

	for _, field := range m.FieldList() {
		key := documentKey(field.Key)
		if key == "_id" || key == "time" {
			return Record{}, fmt.Errorf("field %q is a reserved key", field.Key)
		}

		// InfluxDB keeps a tag and a field of the same name apart; here they share one
		// namespace, so the field takes the suffix InfluxQL gives the second of the two.
		if taken[key] {
			key += "_1"
		}

		doc = append(doc, bson.E{Key: key, Value: documentValue(field.Value)})
		taken[key] = true
	}

	return Record{Collection: m.Name(), Doc: doc, Line: line}, nil
}

// documentKey keeps a key usable in queries: MongoDB reads a dot as a path into an embedded
// document and a leading $ as an operator, so both become an underscore.
func documentKey(key string) string {
	key = strings.ReplaceAll(key, ".", "_")
	if strings.HasPrefix(key, "$") {
		key = "_" + key[1:]
	}

	return key
}

// documentValue converts what BSON has no type for. An unsigned integer becomes a signed one
// where it fits, and a double where it does not.
func documentValue(value any) any {
	u, isUint := value.(uint64)
	if !isUint {
		return value
	}

	if u <= math.MaxInt64 {
		return int64(u)
	}

	return float64(u)
}
