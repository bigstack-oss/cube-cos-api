package events

import (
	"fmt"

	"github.com/bigstack-oss/cube-cos-api/internal/apis/v1/bodies"
	"github.com/bigstack-oss/cube-cos-api/internal/apis/v1/queries"
	"github.com/bigstack-oss/cube-cos-api/internal/cubecos"
	"github.com/gin-gonic/gin"
	log "go-micro.dev/v5/logger"
	"go.mongodb.org/mongo-driver/bson"
)

// recordFilters are the classes hex_sdk reads, each with the column it narrows them by.
var recordFilters = map[string]string{
	"audit":  "pcmd",
	"health": "component",
	"system": "category",
}

// listEventRecords gives the cluster's nodes the records as the ingest stored them. It is how
// hex_sdk reads back what it wrote: the last health checks, the VIP's last holder, the audit
// trail.
func listEventRecords(c *gin.Context) {
	class := c.Query("class")
	column, found := recordFilters[class]
	if !found {
		bodies.SetBadRequest(c, fmt.Errorf("'class' should be one of audit, health or system: %q", class), nil)
		return
	}

	limit, err := queries.GetLimit(c, 10)
	if err != nil {
		bodies.SetBadRequest(c, err, nil)
		return
	}

	filter := bson.M{}
	if value := c.Query(column); value != "" {
		filter[column] = value
	}

	records, err := cubecos.ListEventRecords(class, filter, limit)
	if err != nil {
		log.Errorf("events(%s): failed to list %s records: %v", queries.GetReqId(c), class, err)
		bodies.SetInternalServerError(c, err)
		return
	}

	bodies.SetOk(
		c,
		"fetch event records successfully",
		records,
	)
}
