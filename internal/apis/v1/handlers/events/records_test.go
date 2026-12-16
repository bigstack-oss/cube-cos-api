package events

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/bigstack-oss/cube-cos-api/internal/apis"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// The records hold what every command on a node was run with, so they are for nodes alone.
func TestEventRecordsAreForNodesOnly(t *testing.T) {
	for _, h := range Handlers {
		if h.Path == "/events/records" {
			require.Equal(t, http.MethodGet, h.Method)
			require.Equal(t, apis.AccessNode, h.Access)
			return
		}
	}

	t.Fatal("no route for /events/records")
}

func TestEventRecordsRefusesWhatItDoesNotServe(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, query := range []string{"", "class=instance", "class=system.profile", "class=health&limit=0", "class=health&limit=x"} {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/events/records?"+query, nil)

		listEventRecords(c)

		require.Equal(t, http.StatusBadRequest, w.Code, query)
	}
}
