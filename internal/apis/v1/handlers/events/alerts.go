package events

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/bigstack-oss/cube-cos-api/internal/apis/v1/bodies"
	"github.com/bigstack-oss/cube-cos-api/internal/apis/v1/queries"
	"github.com/bigstack-oss/cube-cos-api/internal/operators/v1/ingest"
	"github.com/gin-gonic/gin"
	log "go-micro.dev/v5/logger"
)

// Alertmanager's webhooks (#767), which only its ingest caller may call. cubecos
// config_alertmanager points the receivers at them.

// receiveAlertRecords is the records webhook: each threshold alert becomes an event record, as
// a Kapacitor task's .post() wrote it, and the record then notifies. What cannot be stored yet
// is answered 503, which Alertmanager sends again.
func receiveAlertRecords(c *gin.Context) {
	reqId := queries.GetReqId(c)
	msg, ok := alertmanagerMessage(c)
	if !ok {
		return
	}

	stored, err := ingest.StoreThresholdAlerts(c.Request.Context(), msg.Alerts)
	if err != nil {
		log.Warnf("events(%s): the records of %d alerts wait for Alertmanager to send them again(%v)", reqId, len(msg.Alerts), err)
		bodies.SetServiceUnavailable(c, err)
		return
	}

	log.Debugf("events(%s): stored %d records of %d alerts", reqId, stored, len(msg.Alerts))
	c.Status(http.StatusNoContent)
}

// runAlertExec is the exec webhook: it starts the trigger's response, the uploaded script or
// binary named by the query, for each alert, and answers without waiting for it.
func runAlertExec(c *gin.Context) {
	reqId := queries.GetReqId(c)
	execType, name := c.Query("type"), c.Query("name")
	if !ingest.ValidExec(execType, name) {
		bodies.SetBadRequest(c, fmt.Errorf("%q is not an exec response of type %q", name, execType), nil)
		return
	}

	msg, ok := alertmanagerMessage(c)
	if !ok {
		return
	}

	started := ingest.RunExecs(execType, name, c.Query("prefix"), msg.Alerts)
	log.Infof("events(%s): started exec %s %s for %d of %d alerts", reqId, execType, name, started, len(msg.Alerts))
	c.Status(http.StatusNoContent)
}

func alertmanagerMessage(c *gin.Context) (ingest.WebhookMessage, bool) {
	msg := ingest.WebhookMessage{}
	if c.GetString("authUser") != ingest.AlertmanagerCaller {
		bodies.SetForbidden(c, errors.New("only Alertmanager calls its webhooks"))
		return msg, false
	}

	body, err := io.ReadAll(io.LimitReader(c.Request.Body, maxIngestBody+1))
	if err != nil {
		bodies.SetBadRequest(c, err, nil)
		return msg, false
	}
	if len(body) > maxIngestBody {
		bodies.SetBadRequest(c, fmt.Errorf("the body is larger than %d bytes", maxIngestBody), nil)
		return msg, false
	}

	err = json.Unmarshal(body, &msg)
	if err != nil {
		bodies.SetBadRequest(c, err, nil)
		return msg, false
	}

	return msg, true
}
