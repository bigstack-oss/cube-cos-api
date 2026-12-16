package cubecos

import (
	"context"
	"sort"

	"github.com/bigstack-oss/bigstack-dependency-go/pkg/math"
	"github.com/bigstack-oss/bigstack-dependency-go/pkg/wait"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/events"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/time"
	json "github.com/json-iterator/go"
	log "go-micro.dev/v5/logger"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// ListEvents returns the events of a type that match the filter, newest first. A limit of 0
// returns all of them.
func ListEvents(eventType string, filter bson.M, limit int) ([]events.Event, error) {
	docs, err := findEvents(
		eventCollection(eventType),
		filter,
		options.Find().SetSort(bson.M{"time": -1}).SetLimit(int64(limit)),
	)
	if err != nil {
		log.Errorf("events: failed to list %s events(%v)", eventType, err)
		return nil, err
	}

	list := []events.Event{}
	for _, doc := range docs {
		list = append(list, genEvent(eventType, doc))
	}

	return list, nil
}

// ListEventRecords returns the newest records of a class that match the filter as they are stored,
// newest first, with the time in UTC.
func ListEventRecords(class string, filter bson.M, limit int) ([]bson.M, error) {
	docs, err := findEvents(
		eventCollection(class),
		filter,
		options.Find().SetSort(bson.M{"time": -1}).SetLimit(int64(limit)).SetProjection(bson.M{"_id": 0}),
	)
	if err != nil {
		return nil, err
	}

	for _, doc := range docs {
		doc["time"] = time.RFC3339ZNano(eventTime(doc).UTC())
	}

	return docs, nil
}

// GetEventRank counts the events that match the filter by the given columns, and returns the
// limit highest counts, highest first.
func GetEventRank(eventType string, filter bson.M, columns []string, limit int) ([]events.Stat, error) {
	stats, err := rankEvents(eventCollection(eventType), filter, columns, limit)
	if err != nil {
		log.Errorf("events: failed to rank %s events(%v)", eventType, err)
		return nil, err
	}

	setEventPercentage(&stats)
	return stats, nil
}

// GetEventFilterConditions returns the values the column has among the events that match the filter.
func GetEventFilterConditions(eventType, column string, filter bson.M) ([]string, error) {
	ctx, cancel := context.WithTimeout(wait.CtxSeconds(60))
	defer cancel()

	distinct, err := eventCollection(eventType).Distinct(ctx, column, filter)
	if err != nil {
		log.Errorf("events: failed to get the %s values of %s events(%v)", column, eventType, err)
		return nil, err
	}

	values := []string{}
	for _, value := range distinct {
		if text, ok := value.(string); ok {
			values = append(values, text)
		}
	}

	sort.Strings(values)
	return values, nil
}

func rankEvents(coll *mongo.Collection, filter bson.M, columns []string, limit int) ([]events.Stat, error) {
	ctx, cancel := context.WithTimeout(wait.CtxSeconds(60))
	defer cancel()

	c, err := coll.Aggregate(ctx, genRankPipeline(filter, columns, limit))
	if err != nil {
		return nil, err
	}

	ranked := []struct {
		Columns bson.M `bson:"_id"`
		Number  int64  `bson:"number"`
	}{}
	err = c.All(ctx, &ranked)
	if err != nil {
		return nil, err
	}

	stats := []events.Stat{}
	for _, r := range ranked {
		stats = append(stats, events.Stat{
			Id:           eventText(r.Columns, "key"),
			Number:       r.Number,
			Severity:     events.GetSeverityFullName(eventText(r.Columns, "severity")),
			Category:     eventText(r.Columns, "category"),
			Host:         eventText(r.Columns, "host"),
			InstanceId:   eventText(r.Columns, "instance"),
			InstanceName: eventText(r.Columns, "vm_name"),
		})
	}

	return stats, nil
}

// genRankPipeline breaks ties by the columns, so equal counts keep their order between polls.
func genRankPipeline(filter bson.M, columns []string, limit int) mongo.Pipeline {
	group := bson.D{}
	for _, column := range columns {
		group = append(group, bson.E{Key: column, Value: "$" + column})
	}

	return mongo.Pipeline{
		{{Key: "$match", Value: filter}},
		{{Key: "$group", Value: bson.D{{Key: "_id", Value: group}, {Key: "number", Value: bson.M{"$sum": 1}}}}},
		{{Key: "$sort", Value: bson.D{{Key: "number", Value: -1}, {Key: "_id", Value: 1}}}},
		{{Key: "$limit", Value: limit}},
	}
}

func setEventPercentage(events *[]events.Stat) {
	total := int64(0)
	for _, event := range *events {
		total = total + event.Number
	}

	for i := range *events {
		percent := float64((*events)[i].Number) / float64(total) * 100
		(*events)[i].Percent = math.RoundDown(percent, 4)
	}
}

func genEvent(eventType string, doc bson.M) events.Event {
	event := events.Event{
		Type:        eventType,
		Severity:    events.GetSeverityFullName(eventText(doc, "severity")),
		Id:          eventText(doc, "key"),
		Description: eventText(doc, "message"),
		Host:        eventText(doc, "host"),
		Time:        time.RFC3339Z(eventTime(doc)),
	}

	setMetadata(&event, eventText(doc, "metadata"))
	return event
}

func setMetadata(event *events.Event, metadata string) {
	metaObj := map[string]any{}
	err := json.Unmarshal([]byte(metadata), &metaObj)
	if err != nil {
		log.Debugf("events: no metadata from event %s at %s: %s", event.Id, event.Time, metadata)
		return
	}

	event.Metadata = metaObj
	event.SetCategory(metaObj)
	event.SetService(metaObj)
	event.SetHostname(metaObj)
}
