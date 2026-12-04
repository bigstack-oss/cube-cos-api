package config

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLoggedConfigLeavesIngestPasswordsOut(t *testing.T) {
	o := Options{}
	o.Spec.Ingest.Callers = []IngestCaller{{Name: "logstash", Password: "s3cr3t-ingest", Forward: true}}

	body, err := o.String()
	require.NoError(t, err)
	require.NotContains(t, body, "s3cr3t-ingest")
	require.Contains(t, body, `"name":"logstash"`)
	require.Contains(t, body, `"forward":true`)
}
