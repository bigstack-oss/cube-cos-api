package ingest

import (
	"bytes"
	"fmt"
	"math"
	"strings"
	"time"

	definition "github.com/bigstack-oss/cube-cos-api/internal/definition/v1/events"
	protocol "github.com/influxdata/line-protocol"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

// Database holds one collection per event class. cubecos (config_mongodb) creates the database,
// its collections and their TTL indexes on the record time.
const Database = definition.Database

// classes are the measurements the ingest stores, each in the collection of the same name.
var classes = map[string]bool{
	"audit":    true,
	"health":   true,
	"system":   true,
	"host":     true,
	"instance": true,
}

// Record is one accepted line: the collection it goes to and the document to store.
type Record struct {
	Collection string
	Doc        bson.D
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
// does in InfluxDB. A line without a timestamp takes now, truncated to the precision. Quotes
// inside a string field are read as InfluxDB 1.x reads them (escapeInnerQuotes).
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

		metrics, err := parser.Parse(escapeInnerQuotes(line))
		if err != nil {
			refused = append(refused, fmt.Errorf("line %d: %w", i+1, err))
			continue
		}

		for _, m := range metrics {
			record, err := newRecord(m)
			if err != nil {
				refused = append(refused, fmt.Errorf("line %d: %w", i+1, err))
				continue
			}

			records = append(records, record)
		}
	}

	return records, refused
}

// escapeInnerQuotes escapes the double quotes inside a line's string fields, so that the parser
// reads the line as InfluxDB 1.x does. InfluxDB 1.x ends a field value at the first comma or
// space outside quotes, each unescaped quote turning quoting on or off, and keeps what lies
// between the value's first and last quote: message="node "cc1" is down" is node "cc1" is down.
// Kapacitor's alert templates, three of Logstash's event mappers and hex_sdk's JSON details
// write their quotes that way, while the parser ends a string at its second quote. A backslash
// that escapes nothing, such as JSON's \n, is kept by InfluxDB 1.x and refused by the parser, so
// it is escaped too. A line whose quotes do not pair up comes back as it was, for the parser to
// refuse, as InfluxDB 1.x does.
func escapeInnerQuotes(line []byte) []byte {
	if bytes.IndexByte(line, '"') < 0 {
		return line
	}

	// The measurement and tags end at the first unescaped space.
	i := 0
	for i < len(line) && line[i] != ' ' {
		if line[i] == '\\' {
			i++
		}
		i++
	}
	for i < len(line) && line[i] == ' ' {
		i++
	}

	out := make([]byte, 0, len(line)+16)
	out = append(out, line[:i]...)
	for i < len(line) {
		k := i
		for k < len(line) && line[k] != '=' {
			if line[k] == '\\' {
				k++
			}
			k++
		}
		if k >= len(line) {
			return line
		}
		out = append(out, line[i:k+1]...)

		v, quoted := k+1, false
		for v < len(line) && (quoted || (line[v] != ',' && line[v] != ' ')) {
			if isEscape(line, v) {
				v += 2
				continue
			}
			if line[v] == '"' {
				quoted = !quoted
			}
			v++
		}
		if quoted {
			return line
		}

		value := line[k+1 : v]
		if len(value) >= 2 && value[0] == '"' && value[len(value)-1] == '"' {
			inner := value[1 : len(value)-1]
			out = append(out, '"')
			for j := 0; j < len(inner); j++ {
				switch {
				case isEscape(inner, j):
					out = append(out, inner[j], inner[j+1])
					j++
				case inner[j] == '"' || inner[j] == '\\':
					out = append(out, '\\', inner[j])
				default:
					out = append(out, inner[j])
				}
			}
			out = append(out, '"')
		} else {
			out = append(out, value...)
		}

		if v >= len(line) || line[v] == ' ' {
			return append(out, line[v:]...)
		}
		out = append(out, ',')
		i = v + 1
	}

	return out
}

// isEscape tells whether b[i] starts one of the two escapes a string field has: \" and \\.
func isEscape(b []byte, i int) bool {
	return b[i] == '\\' && i+1 < len(b) && (b[i+1] == '"' || b[i+1] == '\\')
}

// newRecord turns a metric into a document: the time, then the tags and fields as top-level
// fields. The _id is set here, not by the server, so that retrying an insert that may have
// partly succeeded cannot store a record twice.
func newRecord(m protocol.Metric) (Record, error) {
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

	return Record{Collection: m.Name(), Doc: doc}, nil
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
