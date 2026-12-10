package clones

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/gophercloud/gophercloud/v2"
)

// openstackMessage is the message an OpenStack service put in its error
// body, so a refusal such as a quota reads as the service wrote it. Nova and
// Cinder wrap it as {"<kind>": {"message": ...}}; Neutron as
// {"NeutronError": {"message": ...}}.
func openstackMessage(err error) string {
	var unexpected gophercloud.ErrUnexpectedResponseCode
	if !errors.As(err, &unexpected) {
		return err.Error()
	}

	body := map[string]json.RawMessage{}
	if json.Unmarshal(unexpected.Body, &body) != nil {
		return err.Error()
	}

	for _, value := range body {
		fault := struct {
			Message string `json:"message"`
		}{}
		if json.Unmarshal(value, &fault) == nil && fault.Message != "" {
			return fault.Message
		}
	}

	return err.Error()
}

// The refusals Nova gives a snapshot of a running volume-backed server when
// the image asks for quiescing and the guest cannot quiesce: 409 when the
// guest agent does not answer, 400 when the image enables no agent or the
// hypervisor cannot quiesce.
var quiesceRefusals = []string{
	"failed to quiesce instance",
	"guest agent is not enabled",
	"quiescing is not supported",
}

func isQuiesceRefusal(err error) bool {
	if !gophercloud.ResponseCodeIs(err, 409) && !gophercloud.ResponseCodeIs(err, 400) {
		return false
	}

	message := strings.ToLower(openstackMessage(err))
	for _, refusal := range quiesceRefusals {
		if strings.Contains(message, refusal) {
			return true
		}
	}

	return false
}
