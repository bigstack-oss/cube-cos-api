package cubecos

import (
	"context"
	"fmt"
	"os"
	"testing"
	ostime "time"

	bsmongo "github.com/bigstack-oss/bigstack-dependency-go/pkg/mongo"
	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/events"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
)

// newTestClass fills a collection of its own in the events database and returns its name, which
// the readers take as the class. Skipped unless a URI is given, see notifications_mongo_test.go.
func newTestClass(t *testing.T, docs ...bson.M) string {
	t.Helper()

	uri := os.Getenv(testMongoURIEnv)
	if uri == "" {
		t.Skipf("%s is not set", testMongoURIEnv)
	}
	require.NoError(t, bsmongo.NewGlobalHelper(bsmongo.Uri(uri), bsmongo.AuthEnable(false)))

	class := fmt.Sprintf("test_%d", ostime.Now().UnixNano())
	coll := eventCollection(class)
	t.Cleanup(func() { _ = coll.Drop(context.Background()) })

	list := []any{}
	for _, doc := range docs {
		list = append(list, doc)
	}
	_, err := coll.InsertMany(context.Background(), list)
	require.NoError(t, err)
	return class
}

func TestListEventsNewestFirstOnMongo(t *testing.T) {
	class := newTestClass(t,
		eventAt(100, "key", "A", "category", "x"),
		eventAt(200, "key", "B", "category", "y"),
		eventAt(300, "key", "C", "category", "x"),
		eventAt(400, "key", "D", "category", "x"),
	)
	ids := func(filter bson.M, limit int) []string {
		list, err := ListEvents(class, filter, limit)
		require.NoError(t, err)
		ids := []string{}
		for _, event := range list {
			ids = append(ids, event.Id)
		}
		return ids
	}

	require.Equal(t, []string{"D", "C", "B", "A"}, ids(bson.M{}, 0))
	require.Equal(t, []string{"D", "C"}, ids(bson.M{}, 2))

	filter := EventsBetween(ostime.Unix(100, 0), ostime.Unix(400, 0))
	require.Equal(t, []string{"C", "B", "A"}, ids(filter, 0), "the stop is not included")
	filter["category"] = bson.M{"$in": []string{"x"}}
	require.Equal(t, []string{"C", "A"}, ids(filter, 0))
	require.Empty(t, ids(bson.M{"key": "none"}, 0))
}

func TestGetEventRankCountsByColumnsOnMongo(t *testing.T) {
	class := newTestClass(t,
		eventAt(100, "key", "A", "category", "x", "severity", "W"),
		eventAt(200, "key", "A", "category", "x", "severity", "W"),
		eventAt(300, "key", "A", "category", "x", "severity", "W"),
		eventAt(400, "key", "C", "category", "x", "severity", "I"),
		eventAt(500, "key", "B", "severity", "C"),
	)

	rank, err := GetEventRank(class, bson.M{}, []string{"key", "category", "severity"}, 10)
	require.NoError(t, err)
	require.Equal(t, []events.Stat{
		{Id: "A", Category: "x", Severity: "WARNING", Number: 3, Percent: 60},
		{Id: "B", Severity: "CRITICAL", Number: 1, Percent: 20},
		{Id: "C", Category: "x", Severity: "INFO", Number: 1, Percent: 20},
	}, rank)

	rank, err = GetEventRank(class, bson.M{}, []string{"key", "category", "severity"}, 1)
	require.NoError(t, err)
	require.Equal(t, []events.Stat{{Id: "A", Category: "x", Severity: "WARNING", Number: 3, Percent: 100}}, rank)

	rank, err = GetEventRank(class, bson.M{"key": "none"}, []string{"key"}, 10)
	require.NoError(t, err)
	require.Empty(t, rank)
}

func TestGetEventFilterConditionsListsEachValueOnceOnMongo(t *testing.T) {
	class := newTestClass(t,
		eventAt(100, "category", "y"), eventAt(200, "category", "x"),
		eventAt(300, "category", "y"), eventAt(400, "key", "A"),
	)

	values, err := GetEventFilterConditions(class, "category", bson.M{})

	require.NoError(t, err)
	require.Equal(t, []string{"x", "y"}, values)
}

func TestListEventRecordsReturnsWhatIsStoredOnMongo(t *testing.T) {
	class := newTestClass(t,
		eventAt(100, "component", "vip", "node", "cc1", "description", "ok"),
		eventAt(200, "component", "vip", "node", "cc2", "description", "fixing", "detail", "10.0.0.1/24@cc2"),
		eventAt(300, "component", "ceph", "node", "cc1", "description", "ok"),
	)

	records, err := ListEventRecords(class, bson.M{"component": "vip"}, 1)

	require.NoError(t, err)
	require.Equal(t, []bson.M{{
		"time": "1970-01-01T00:03:20Z", "component": "vip", "node": "cc2",
		"description": "fixing", "detail": "10.0.0.1/24@cc2",
	}}, records)
}
