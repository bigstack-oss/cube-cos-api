package ingest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/bigstack-oss/cube-cos-api/internal/upload"
	log "go-micro.dev/v5/logger"
)

// The exec responses (#767). A trigger can run an uploaded script or binary on an alert, which
// Kapacitor's exec handler did with `hex_sdk alert_resp_runner <name> <type>`, its alert on
// stdin; alert_jail_run passes it to the script as $EVENT. Alertmanager's exec receivers post
// the alert to the exec webhook instead, and the same command runs here, with the same JSON.

const (
	execTimeout = 15 * time.Minute
	execSlots   = 4
)

var (
	execTypes = map[string]bool{"shell": true, "bin": true}
	execSlot  = make(chan struct{}, execSlots)

	// runExec runs one response; a variable so tests see the calls.
	runExec = runAlertRespRunner
)

// ValidExec tells whether a response name and type can name a file under /var/alert_resp,
// where alert_jail_run looks for exec_<name>.<type>. The name is the file name the script was
// uploaded under in /var/response, by the trigger API or the CLI, so it takes what an upload
// takes: any file name, but not a path.
func ValidExec(execType, name string) bool {
	_, err := upload.PathIn("/var/alert_resp", name)
	return execTypes[execType] && err == nil
}

// RunExecs starts the response for each firing event alert of a webhook call, in the
// background and a few at a time: alert_jail_run waits for its Kubernetes job, and the
// webhook must answer before Alertmanager gives up on it. prefix is the message prefix of the
// alert settings, which config_alertmanager adds to the webhook's URL. It returns how many it
// started.
func RunExecs(execType, name, prefix string, alerts []WebhookAlert) int {
	started := 0
	for _, a := range alerts {
		if a.Status != "firing" || a.Labels["kind"] != "event" {
			continue
		}

		event, err := json.Marshal(ExecEvent(prefix, a))
		if err != nil {
			log.Errorf("ingest: exec %s %s: %v", execType, name, err)
			continue
		}

		started++
		go func() {
			execSlot <- struct{}{}
			defer func() { <-execSlot }()
			runExec(execType, name, event)
		}()
	}

	return started
}

func runAlertRespRunner(execType, name string, event []byte) {
	ctx, cancel := context.WithTimeout(context.Background(), execTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, "hex_sdk", "alert_resp_runner", name, execType)
	cmd.Stdin = bytes.NewReader(event)
	out, err := cmd.CombinedOutput()
	if err != nil {
		log.Errorf("ingest: exec %s %s failed(%v): %s", execType, name, err, out)
	}
}

// KapacitorEvent is the alert Kapacitor's exec handler wrote, which the scripts read.
type KapacitorEvent struct {
	Id            string    `json:"id"`
	Message       string    `json:"message"`
	Details       string    `json:"details"`
	Time          time.Time `json:"time"`
	Duration      int64     `json:"duration"`
	Level         string    `json:"level"`
	PreviousLevel string    `json:"previousLevel"`
	Recoverable   bool      `json:"recoverable"`
	Data          struct {
		Series []KapacitorSeries `json:"series"`
	} `json:"data"`
}

type KapacitorSeries struct {
	Name    string            `json:"name"`
	Tags    map[string]string `json:"tags"`
	Columns []string          `json:"columns"`
	Values  [][]any           `json:"values"`
}

var kapacitorLevels = map[string]string{"I": "INFO", "W": "WARNING", "E": "CRITICAL", "C": "CRITICAL"}

// ExecEvent is the event alert as alert_events.tick's alert carried it: id <measurement>:nil,
// its message (<prefix>) [<LEVEL>] <message>, an instance alert's with the prefix twice, and
// the point as one series of one row. The tags are the event's own, the ones EventAlerts put in
// the labels and the annotations, and msgPrefix, which alert_events.tick added. The HTML details
// are left out.
func ExecEvent(prefix string, a WebhookAlert) KapacitorEvent {
	alertType := a.Labels["alert_type"]
	level := kapacitorLevels[a.Labels["severity"]]
	message := a.Annotations["message"]
	if alertType == "instance" {
		message = prefix + " " + message
	}

	tags := map[string]string{}
	for name, value := range a.Annotations {
		tag, found := strings.CutPrefix(name, "tag_")
		if found {
			set(tags, tag, value)
		}
	}
	for _, name := range []string{"key", "severity", "category"} {
		set(tags, name, a.Labels[name])
	}
	set(tags, "host", a.Annotations["reporter"])
	set(tags, "msgPrefix", prefix)

	event := KapacitorEvent{
		Id:            alertType + ":nil",
		Message:       fmt.Sprintf("(%s) [%s] %s", prefix, level, message),
		Time:          a.StartsAt.UTC(),
		Level:         level,
		PreviousLevel: "OK",
		Recoverable:   true,
	}
	event.Data.Series = []KapacitorSeries{{
		Name:    alertType,
		Tags:    tags,
		Columns: []string{"time", "message", "metadata"},
		Values:  [][]any{{a.StartsAt.UTC(), a.Annotations["message"], a.Annotations["metadata"]}},
	}}

	return event
}
