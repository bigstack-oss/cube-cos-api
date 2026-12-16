package cubecos

import (
	"testing"
	ostime "time"

	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/events"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

func eventAt(sec int64, pairs ...any) bson.M {
	doc := bson.M{"_id": primitive.NewObjectID(), "time": primitive.NewDateTimeFromTime(ostime.Unix(sec, 0))}
	for i := 0; i < len(pairs); i += 2 {
		doc[pairs[i].(string)] = pairs[i+1]
	}

	return doc
}

func TestGenEventTakesHostCategoryAndServiceFromTheMetadata(t *testing.T) {
	event := genEvent("system", eventAt(1759900000,
		"key", "CLU00001I", "severity", "I", "category", "CLU", "node", "cc1",
		"message", "cluster is started",
		"metadata", `{"host":"cc2","category":"cluster","service":"api","count":3}`,
	))

	require.Equal(t, events.Event{
		Type:        "system",
		Severity:    "INFO",
		Id:          "CLU00001I",
		Description: "cluster is started",
		Host:        "cc2",
		Category:    "cluster",
		Service:     "api",
		Metadata:    map[string]any{"host": "cc2", "category": "cluster", "service": "api", "count": float64(3)},
		Time:        ostime.Unix(1759900000, 0).Local().Format(ostime.RFC3339),
	}, event)
}

// A record that lacks a key, or holds another type in it, must not cost the whole list.
func TestGenEventWithoutItsKeysStaysEmpty(t *testing.T) {
	event := genEvent("host", eventAt(1759900000, "host", "cc1", "message", int64(5), "metadata", "not json"))

	require.Equal(t, events.Event{
		Type: "host",
		Host: "cc1",
		Time: ostime.Unix(1759900000, 0).Local().Format(ostime.RFC3339),
	}, event)
}
