package ingest

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/bigstack-oss/cube-cos-api/internal/config"
	log "go-micro.dev/v5/logger"
)

// The forward is step 1 of #674 only. Logstash's event mappers and Kapacitor's alert records
// reached InfluxDB through Kapacitor's write endpoint, whose relay writes every control's
// InfluxDB and whose event alerts read the same stream. Until both are retired, what they send
// goes on to it as before, whole: InfluxDB 1.x takes lines the ingest refuses, and a line the
// ingest could not store must still reach InfluxDB and the alerts. hex_sdk's lines are not
// forwarded: hex_sdk still writes InfluxDB itself.

const (
	forwardLimit   = 10000
	forwardTimeout = 5 * time.Second
)

type forwardBatch struct {
	body      string
	precision string
}

var (
	forwards      = make(chan forwardBatch, forwardLimit)
	forwardClient = &http.Client{Timeout: forwardTimeout}
)

// Forward queues a write's body for Kapacitor when the caller is one whose writes went there
// before the ingest existed.
func Forward(caller string, body []byte, precision string) {
	if len(bytes.TrimSpace(body)) == 0 || !forwardsFor(caller) || config.Opts.Spec.Ingest.Forward.Url == "" {
		return
	}

	select {
	case forwards <- forwardBatch{body: string(body), precision: precision}:
	default:
		log.Warnf("ingest: forward queue is full, a write of %d bytes from %s was not forwarded", len(body), caller)
	}
}

func forwardsFor(caller string) bool {
	c, found := callerNamed(caller)
	return found && c.Forward
}

// runForward sends the queued batches in order. A batch the receiver could not take for now is
// sent again; one it refused is dropped, since sending it again would only be refused again.
func runForward(ctx context.Context) {
	for {
		var batch forwardBatch
		select {
		case <-ctx.Done():
			return
		case batch = <-forwards:
		}

		backoff := time.Second
		for {
			retry, err := post(ctx, batch)
			if err == nil {
				break
			}

			if !retry {
				log.Errorf("ingest: forward refused, batch dropped(%v)", err)
				break
			}

			log.Warnf("ingest: forward failed, retrying in %s(%v)", backoff, err)
			if !sleep(ctx, backoff) {
				return
			}
			backoff = min(backoff*2, maxBackoff)
		}
	}
}

func post(ctx context.Context, batch forwardBatch) (bool, error) {
	target, err := url.Parse(config.Opts.Spec.Ingest.Forward.Url)
	if err != nil {
		return false, err
	}

	query := target.Query()
	query.Set("precision", batch.precision)
	target.RawQuery = query.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.String(), strings.NewReader(batch.body))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "text/plain; charset=utf-8")

	resp, err := forwardClient.Do(req)
	if err != nil {
		return true, err
	}
	resp.Body.Close()

	switch {
	case resp.StatusCode < 300:
		return false, nil
	case resp.StatusCode < 500:
		return false, fmt.Errorf("%s answered %s", target.Host, resp.Status)
	default:
		return true, fmt.Errorf("%s answered %s", target.Host, resp.Status)
	}
}
