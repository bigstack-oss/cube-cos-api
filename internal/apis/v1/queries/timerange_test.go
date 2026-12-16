package queries

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func newTestContext(query string) *gin.Context {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("GET", "/?"+query, nil)
	return c
}

func TestGetTimeRangeEndsNowUnlessAskedOtherwise(t *testing.T) {
	for query, window := range map[string]time.Duration{
		"":         24 * time.Hour,
		"past=":    24 * time.Hour,
		"past=90m": 90 * time.Minute,
		"past=7d":  7 * 24 * time.Hour,
	} {
		start, stop, err := GetTimeRange(newTestContext(query))

		require.NoError(t, err, query)
		require.WithinDuration(t, time.Now(), stop, time.Minute, query)
		require.Equal(t, window, stop.Sub(start), query)
	}
}

func TestGetTimeRangeFollowsStartAndStop(t *testing.T) {
	start, stop, err := GetTimeRange(newTestContext("start=2026-12-01T08:00:00%2B08:00&stop=2026-12-02T00:00:00Z"))

	require.NoError(t, err)
	require.True(t, start.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)))
	require.True(t, stop.Equal(time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)))
}

func TestGetTimeRangeRefusesWhatItCannotRead(t *testing.T) {
	for _, query := range []string{
		"past=soon", "start=yesterday", "start=2026-12-01T00:00:00Z&stop=tomorrow",
		"past=1h&start=2026-12-01T00:00:00Z",
	} {
		_, _, err := GetTimeRange(newTestContext(query))
		require.Error(t, err, query)
	}
}
