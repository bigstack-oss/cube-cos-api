package events

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/bigstack-oss/cube-cos-api/internal/apis/v1/bodies"
	"github.com/bigstack-oss/cube-cos-api/internal/apis/v1/queries"
	"github.com/bigstack-oss/cube-cos-api/internal/operators/v1/ingest"
	"github.com/gin-gonic/gin"
	log "go-micro.dev/v5/logger"
)

const maxIngestBody = 8 << 20

// ingestEvents takes events as InfluxDB 1.x's /write takes points, so the writers that posted to
// Kapacitor's write endpoint changed only their URL and credentials (#674). The body is read as
// line protocol whatever its Content-Type: Logstash labels it JSON. A write with bad lines stores
// the good ones and answers 400, as a partial write does in InfluxDB. The stored records of a
// caller marked notify go on to Alertmanager as event alerts (#767).
func ingestEvents(c *gin.Context) {
	reqId := queries.GetReqId(c)
	caller := c.GetString("authUser")

	unit, err := ingest.ParsePrecision(c.Query("precision"))
	if err != nil {
		bodies.SetBadRequest(c, err, nil)
		return
	}

	body, err := io.ReadAll(io.LimitReader(c.Request.Body, maxIngestBody+1))
	if err != nil {
		bodies.SetBadRequest(c, err, nil)
		return
	}
	if len(body) > maxIngestBody {
		bodies.SetBadRequest(c, fmt.Errorf("the body is larger than %d bytes", maxIngestBody), nil)
		return
	}

	records, refused := ingest.Parse(body, unit, time.Now())
	err = ingest.Store(records)
	if errors.Is(err, ingest.ErrFull) {
		log.Warnf("events(%s): refused %d events from %s(%v)", reqId, len(records), caller, err)
		bodies.SetServiceUnavailable(c, err)
		return
	}

	ingest.Notify(caller, records)
	if len(refused) > 0 {
		log.Warnf("events(%s): %s sent %d lines the ingest refused, the first: %v", reqId, caller, len(refused), refused[0])
		bodies.SetBadRequest(c, fmt.Errorf("refused %d of %d lines, the first: %w", len(refused), len(refused)+len(records), refused[0]), nil)
		return
	}

	c.Status(http.StatusNoContent)
}
