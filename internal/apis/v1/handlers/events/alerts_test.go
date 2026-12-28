package events

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bigstack-oss/cube-cos-api/internal/apis"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestAlertmanagerWebhooksAreIngestRoutes(t *testing.T) {
	found := map[string]bool{}
	for _, h := range Handlers {
		if h.Path == "/events/alerts" || h.Path == "/events/alerts/exec" {
			require.Equal(t, http.MethodPost, h.Method, h.Path)
			require.Equal(t, apis.AccessIngest, h.Access, h.Path)
			found[h.Path] = true
		}
	}

	require.Len(t, found, 2)
}

func call(handler gin.HandlerFunc, caller, target, body string) int {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, target, strings.NewReader(body))
	c.Set("authUser", caller)
	handler(c)
	c.Writer.WriteHeaderNow()
	return w.Code
}

func TestOnlyAlertmanagerCallsItsWebhooks(t *testing.T) {
	require.Equal(t, http.StatusForbidden, call(receiveAlertRecords, "logstash", "/events/alerts", `{"alerts":[]}`))
	require.Equal(t, http.StatusForbidden, call(runAlertExec, "hex_sdk", "/events/alerts/exec?type=shell&name=fix", `{"alerts":[]}`))
}

func TestTheWebhooksRefuseWhatTheyCannotRead(t *testing.T) {
	require.Equal(t, http.StatusBadRequest, call(receiveAlertRecords, "alertmanager", "/events/alerts", `{"alerts":`))
	require.Equal(t, http.StatusBadRequest, call(runAlertExec, "alertmanager", "/events/alerts/exec?type=shell&name=../x", `{"alerts":[]}`))
	require.Equal(t, http.StatusBadRequest, call(runAlertExec, "alertmanager", "/events/alerts/exec?type=python&name=x", `{"alerts":[]}`))
	require.Equal(t, http.StatusNoContent, call(runAlertExec, "alertmanager", "/events/alerts/exec?type=shell&name=fix&prefix=Cube", `{"alerts":[]}`))
	require.Equal(t, http.StatusNoContent, call(receiveAlertRecords, "alertmanager", "/events/alerts", `{"alerts":[]}`))
}
