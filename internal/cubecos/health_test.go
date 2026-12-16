package cubecos

import (
	"testing"
	ostime "time"

	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/health"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
)

func TestGenHealthChecksDescribesOnlyFailures(t *testing.T) {
	at := ostime.Unix(1759900000, 0).Local().Format(ostime.RFC3339Nano)

	checks := genHealthChecks([]bson.M{
		eventAt(1759900000, "component", "vip", "node", "cc1", "code", "0", "description", "ok"),
		eventAt(1759900000, "component", "vip", "node", "cc1", "code", "0", "description", "checking"),
		eventAt(1759900000, "component", "vip", "node", "cc1", "code", "0", "description", "fixing"),
		eventAt(1759900000, "component", "vip", "node", "cc2", "code", "3", "description", "no vip",
			"detail", "line 1;line 2", "log", "s3://log/vip.log"),
		eventAt(1759900000, "component", "vip", "code", "3"),
	})

	require.Equal(t, []health.Check{
		{Time: at, Hostname: "cc1", Status: "ok"},
		{Time: at, Hostname: "cc1", Status: "fixing"},
		{Time: at, Hostname: "cc2", Status: "no vip", Error: &health.Error{
			Type:        "vip failure",
			Reason:      "no vip",
			Description: "there's a failure was detected from node cc2, please see the detail or log to know more",
			Details:     "line 1\nline 2",
			Nodes:       []string{"cc2"},
			Log:         "s3://log/vip.log",
		}},
		{Time: at, Hostname: "unknown", Status: "ng", Error: &health.Error{
			Type:        "vip failure",
			Description: "there's a failure was detected from node , please see the detail or log to know more",
			Nodes:       []string{},
		}},
	}, checks)
}
