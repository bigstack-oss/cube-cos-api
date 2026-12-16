// Package prometheus is a minimal client for the Prometheus HTTP API.
//
// CubeCOS serves Prometheus behind haproxy at /prometheus: the local server on a
// single node, the deduplicating thanos queriers in HA. Pointing at that route,
// not at :9091, follows whichever one is wired.
package prometheus

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

type Client struct {
	url  string
	http *http.Client
}

type Sample struct {
	Time  time.Time
	Value float64
}

// Series is one series of a result: its labels, and its one sample when it answers an
// instant query.
type Series struct {
	Labels  map[string]string
	Samples []Sample
}

type response struct {
	Status string `json:"status"`
	Error  string `json:"error"`
	Data   struct {
		Result []struct {
			Metric map[string]string `json:"metric"`
			Value  *[2]any           `json:"value"`
			Values [][2]any          `json:"values"`
		} `json:"result"`
	} `json:"data"`
}

var (
	global *Client

	errNotInitialized = errors.New("prometheus: client is not initialized")
)

func NewClient(url string) *Client {
	return &Client{url: url, http: &http.Client{Timeout: 30 * time.Second}}
}

func NewGlobalClient(url string) {
	global = NewClient(url)
}

func Query(query string) ([]Series, error) {
	if global == nil {
		return nil, errNotInitialized
	}

	return global.Query(query)
}

func QueryRange(query string, start, end time.Time, step time.Duration) ([]Sample, error) {
	if global == nil {
		return nil, errNotInitialized
	}

	return global.QueryRange(query, start, end, step)
}

func QueryRangeSeries(query string, start, end time.Time, step time.Duration) ([]Series, error) {
	if global == nil {
		return nil, errNotInitialized
	}

	return global.QueryRangeSeries(query, start, end, step)
}

// Query runs an instant query and returns every series, each with the value it has now.
func (c *Client) Query(query string) ([]Series, error) {
	params := url.Values{}
	params.Set("query", query)

	return c.get("/api/v1/query", params)
}

// QueryRange runs a range query and returns the samples of the first series.
// Callers aggregate in PromQL (sum(...)), so the result holds one series at most.
func (c *Client) QueryRange(query string, start, end time.Time, step time.Duration) ([]Sample, error) {
	series, err := c.QueryRangeSeries(query, start, end, step)
	if err != nil {
		return nil, err
	}
	if len(series) == 0 {
		return []Sample{}, nil
	}

	return series[0].Samples, nil
}

// QueryRangeSeries runs a range query and returns every series.
func (c *Client) QueryRangeSeries(query string, start, end time.Time, step time.Duration) ([]Series, error) {
	params := url.Values{}
	params.Set("query", query)
	params.Set("start", strconv.FormatInt(start.Unix(), 10))
	params.Set("end", strconv.FormatInt(end.Unix(), 10))
	params.Set("step", strconv.FormatInt(int64(step.Seconds()), 10))

	return c.get("/api/v1/query_range", params)
}

func (c *Client) get(path string, params url.Values) ([]Series, error) {
	resp, err := c.http.Get(c.url + path + "?" + params.Encode())
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body := response{}
	err = json.NewDecoder(resp.Body).Decode(&body)
	if err != nil {
		return nil, fmt.Errorf("prometheus: failed to decode response(%s): %v", resp.Status, err)
	}
	if body.Status != "success" {
		return nil, fmt.Errorf("prometheus: query failed(%s): %s", resp.Status, body.Error)
	}

	series := make([]Series, 0, len(body.Data.Result))
	for _, r := range body.Data.Result {
		values := r.Values
		if r.Value != nil {
			values = append(values, *r.Value)
		}

		samples, err := parseValues(values)
		if err != nil {
			return nil, err
		}

		series = append(series, Series{Labels: r.Metric, Samples: samples})
	}

	return series, nil
}

// parseValues reads [<unix seconds>, "<value>"] pairs. Prometheus sends the value
// as a string so it can carry NaN and Inf.
func parseValues(values [][2]any) ([]Sample, error) {
	samples := make([]Sample, 0, len(values))
	for _, v := range values {
		ts, ok := v[0].(float64)
		if !ok {
			return nil, fmt.Errorf("prometheus: unexpected timestamp %v", v[0])
		}
		str, ok := v[1].(string)
		if !ok {
			return nil, fmt.Errorf("prometheus: unexpected value %v", v[1])
		}
		value, err := strconv.ParseFloat(str, 64)
		if err != nil {
			return nil, err
		}

		samples = append(samples, Sample{Time: time.Unix(int64(ts), 0), Value: value})
	}

	return samples, nil
}
