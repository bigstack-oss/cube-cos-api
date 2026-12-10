package clones

import (
	"errors"
	"testing"

	"github.com/gophercloud/gophercloud/v2"
	"github.com/stretchr/testify/require"
)

func TestOpenstackMessageReadsTheFaultMessage(t *testing.T) {
	require.Equal(t, "Quota exceeded for resources: snapshots", openstackMessage(snapshotQuotaNova))
	require.Equal(t, "No more IP addresses", openstackMessage(openstackError(409, "NeutronError", "No more IP addresses")))
}

func TestOpenstackMessageFallsBackToTheError(t *testing.T) {
	require.Equal(t, "plain", openstackMessage(errors.New("plain")))

	raw := gophercloud.ErrUnexpectedResponseCode{Actual: 502, Body: []byte("<html>bad gateway</html>")}
	require.Equal(t, raw.Error(), openstackMessage(raw))
}

func TestQuiesceRefusalNeedsTheStatusAndTheMessage(t *testing.T) {
	require.True(t, isQuiesceRefusal(quiesceRefused))
	require.False(t, isQuiesceRefusal(nil))
	require.False(t, isQuiesceRefusal(snapshotQuotaNova))
	require.False(t, isQuiesceRefusal(openstackError(500, "computeFault", "Failed to quiesce instance: x")))
	require.False(t, isQuiesceRefusal(errors.New("Failed to quiesce instance")))
}
