package cubecos

import (
	"context"
	ostime "time"

	bsmongo "github.com/bigstack-oss/bigstack-dependency-go/pkg/mongo"
	"github.com/bigstack-oss/bigstack-dependency-go/pkg/wait"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/events"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	"go.mongodb.org/mongo-driver/mongo/readpref"
)

// The events database has one collection per class: audit, health, system, host and instance. A
// document is one record: its time, and the tags and fields of the line the ingest took (#674).

// eventCollection reads from a secondary when the replica set has no primary, so events stay
// readable while controls are down.
func eventCollection(class string) *mongo.Collection {
	opts := options.Database().SetReadPreference(readpref.PrimaryPreferred())
	return bsmongo.GetGlobalHelper().Client.Database(events.Database, opts).Collection(class)
}

// EventsBetween matches the records from start up to, but not including, stop.
func EventsBetween(start, stop ostime.Time) bson.M {
	return bson.M{"time": bson.M{"$gte": start, "$lt": stop}}
}

func findEvents(coll *mongo.Collection, filter bson.M, opts ...*options.FindOptions) ([]bson.M, error) {
	ctx, cancel := context.WithTimeout(wait.CtxSeconds(60))
	defer cancel()

	c, err := coll.Find(ctx, filter, opts...)
	if err != nil {
		return nil, err
	}

	docs := []bson.M{}
	err = c.All(ctx, &docs)
	if err != nil {
		return nil, err
	}

	return docs, nil
}

// eventText is empty for a key the record does not have.
func eventText(doc bson.M, key string) string {
	text, _ := doc[key].(string)
	return text
}

func eventTime(doc bson.M) ostime.Time {
	at, _ := doc["time"].(primitive.DateTime)
	return at.Time().Local()
}
