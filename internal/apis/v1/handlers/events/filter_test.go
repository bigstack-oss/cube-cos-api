package events

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
)

func newTestHelper(t *testing.T, handler, query string) *helper {
	t.Helper()
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("GET", "/events?"+query, nil)

	h, err := initHelper(c, handler)
	require.NoError(t, err)
	return h
}

func TestListingFilterMatchesTheLists(t *testing.T) {
	h := newTestHelper(t, "listEvents", "type=instance&id=SRV00001W&categories=vm&categories=net"+
		"&severities=warning&hosts=cc1&instances=a-1&start=2026-12-01T00:00:00Z&stop=2026-12-02T00:00:00Z")

	filter, err := h.genListingFilter()

	require.NoError(t, err)
	require.Equal(t, bson.M{
		"time": bson.M{
			"$gte": time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
			"$lt":  time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC),
		},
		"key":      "SRV00001W",
		"category": bson.M{"$in": []string{"vm", "net"}},
		"severity": bson.M{"$in": []string{"W"}},
		"host":     bson.M{"$in": []string{"cc1"}},
		"instance": bson.M{"$in": []string{"a-1"}},
	}, filter)
}

func TestRankFilterAndColumnsFollowTheType(t *testing.T) {
	// every parameter is given; a type takes only those that are its columns
	const query = "&category=cpu&severity=critical&host=cc1&instance=a-1"
	cases := []struct {
		eventType string
		column    string
		value     string
		columns   []string
	}{
		{"system", "severity", "C", []string{"key", "category", "severity"}},
		{"host", "host", "cc1", []string{"key", "category", "host"}},
		{"instance", "instance", "a-1", []string{"key", "category", "instance", "vm_name"}},
	}
	for _, c := range cases {
		t.Run(c.eventType, func(t *testing.T) {
			h := newTestHelper(t, "getEventRank", "type="+c.eventType+query)

			filter, columns, err := h.genRankFilter()

			require.NoError(t, err)
			require.Equal(t, c.columns, columns)
			delete(filter, "time")
			require.Equal(t, bson.M{
				"category": bson.M{"$in": []string{"CPU"}},
				c.column:   bson.M{"$in": []string{c.value}},
			}, filter)
		})
	}
}

// A watched list runs the same helper every 2 seconds. Its window must move on, or the list
// never shows an event newer than the request.
func TestWatchedWindowMovesOn(t *testing.T) {
	for _, query := range []string{"type=system", "type=system&past=2h"} {
		h := newTestHelper(t, "listEvents", query)

		first, err := h.genListingFilter()
		require.NoError(t, err)
		time.Sleep(5 * time.Millisecond)
		second, err := h.genListingFilter()
		require.NoError(t, err)

		stop := func(filter bson.M) time.Time { return filter["time"].(bson.M)["$lt"].(time.Time) }
		require.True(t, stop(second).After(stop(first)), query)
	}
}
