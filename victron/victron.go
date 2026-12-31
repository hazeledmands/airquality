// Package victron reads battery monitor data from vlog, the Victron Bluetooth
// logger, over its HTTP API and summarises it per minute.
package victron

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// MaxWindow is the longest range one Readings call should cover. The logger
// stores a sample every 5 s by default, so an hour is about 720 per metric.
const MaxWindow = time.Hour

// maxSamples is the most samples trusted to be complete. Above 2000 the
// logger returns only the min and max of each of 999 buckets, whose mean is
// not the mean of the data; a bucket holding one value yields one point, so
// a thinned answer can be as small as 999.
const maxSamples = 900

// Device is a battery monitor the logger has seen.
type Device struct {
	Name    string
	Model   string
	Metrics []string // the logger's metric names it has recorded
}

// Reading summarises one minute of a battery monitor's samples. Time is the
// start of the minute. Nil means the monitor did not report the value.
// Current and power are positive while charging.
type Reading struct {
	Device      string
	Time        time.Time
	VoltageV    *float64 // mean
	CurrentA    *float64 // mean, with the extremes so short loads stay visible
	CurrentMinA *float64
	CurrentMaxA *float64
	PowerW      *float64
	PowerMinW   *float64
	PowerMaxW   *float64
	SoCPercent  *float64 // last sample
	ConsumedAh  *float64 // last sample; negative, zero when full
	// A monitor's auxiliary input reports at most one of these. Mean.
	TemperatureC *float64
	StarterV     *float64
	MidpointV    *float64
}

type stats struct{ sum, min, max, last, n float64 }

func (s stats) mean() *float64 { v := s.sum / s.n; return &v }

// metric says which values are plausible and how a minute is summarised.
type metric struct {
	name     string
	min, max float64
	set      func(*Reading, stats)
}

// voltage is first: it is in every broadcast, so an hour without it is an
// hour without data.
var metrics = []metric{
	{"voltage", 0, 1000, func(r *Reading, s stats) { r.VoltageV = s.mean() }},
	{"current", -1e4, 1e4, func(r *Reading, s stats) { r.CurrentA, r.CurrentMinA, r.CurrentMaxA = s.mean(), &s.min, &s.max }},
	{"power", -1e6, 1e6, func(r *Reading, s stats) { r.PowerW, r.PowerMinW, r.PowerMaxW = s.mean(), &s.min, &s.max }},
	{"soc", 0, 100, func(r *Reading, s stats) { r.SoCPercent = &s.last }},
	{"consumed_ah", -1e6, 1e6, func(r *Reading, s stats) { r.ConsumedAh = &s.last }},
	{"temperature", -100, 200, func(r *Reading, s stats) { r.TemperatureC = s.mean() }},
	{"starter_voltage", -1000, 1000, func(r *Reading, s stats) { r.StarterV = s.mean() }},
	{"midpoint_voltage", 0, 1000, func(r *Reading, s stats) { r.MidpointV = s.mean() }},
}

// Client calls the logger's HTTP API.
type Client struct {
	base string
	http *http.Client
}

// NewClient returns a client for the logger at base (see ValidateURL).
func NewClient(base string) *Client {
	return &Client{base: strings.TrimRight(base, "/"), http: &http.Client{Timeout: 15 * time.Second}}
}

// ValidateURL checks a logger base URL. Errors never repeat the URL, which
// could hold credentials.
func ValidateURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return errors.New("must be an http:// or https:// URL with a host")
	}
	if u.User != nil {
		return errors.New("must not contain credentials")
	}
	return nil
}

func (c *Client) get(ctx context.Context, path string, q url.Values, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path+"?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("victron logger: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("victron logger: %s: HTTP %d", path, resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(out); err != nil {
		return fmt.Errorf("victron logger: %s: %w", path, err)
	}
	return nil
}

// Devices lists the battery monitors the logger has data for. Solar chargers
// and inverters, which it can also log, are left out.
func (c *Client) Devices(ctx context.Context) ([]Device, error) {
	var body struct {
		Devices []struct {
			Name    string `json:"name"`
			Kind    string `json:"kind"`
			Model   string `json:"model"`
			Metrics []struct {
				Metric string `json:"metric"`
			} `json:"metrics"`
		} `json:"devices"`
	}
	if err := c.get(ctx, "/api/devices", nil, &body); err != nil {
		return nil, err
	}
	var out []Device
	for _, d := range body.Devices {
		if d.Kind != "battery" || len(d.Metrics) == 0 {
			continue
		}
		dev := Device{Name: d.Name, Model: d.Model}
		for _, m := range d.Metrics {
			dev.Metrics = append(dev.Metrics, m.Metric)
		}
		out = append(out, dev)
	}
	return out, nil
}

type point struct{ ts, v float64 }

// series returns every sample of one metric in [from, to), both on whole
// minutes, halving the range as needed so the logger never thins the answer.
func (c *Client) series(ctx context.Context, device, metric string, from, to time.Time) ([]point, error) {
	var body struct {
		TS     []float64  `json:"ts"`
		Values []*float64 `json:"values"`
	}
	q := url.Values{
		"device": {device}, "metric": {metric},
		"from": {strconv.FormatInt(from.Unix(), 10)}, "to": {strconv.FormatInt(to.Unix(), 10)},
	}
	if err := c.get(ctx, "/api/series", q, &body); err != nil {
		return nil, err
	}
	if len(body.TS) != len(body.Values) {
		return nil, fmt.Errorf("victron logger: %s: %d timestamps for %d values", metric, len(body.TS), len(body.Values))
	}
	if half := (to.Sub(from) / 2).Truncate(time.Minute); len(body.TS) >= maxSamples && half > 0 {
		a, err := c.series(ctx, device, metric, from, from.Add(half))
		if err != nil {
			return nil, err
		}
		b, err := c.series(ctx, device, metric, from.Add(half), to)
		return append(a, b...), err
	}
	pts := make([]point, 0, len(body.TS))
	for i, ts := range body.TS {
		// A null marks a gap. The range's end is inclusive in the API.
		if v := body.Values[i]; v != nil && ts >= float64(from.Unix()) && ts < float64(to.Unix()) {
			pts = append(pts, point{ts, *v})
		}
	}
	return pts, nil
}

// Readings returns one summary per minute that has samples in [from, to),
// oldest first. from and to must be whole minutes, at most MaxWindow apart.
func (c *Client) Readings(ctx context.Context, dev Device, from, to time.Time) ([]Reading, error) {
	has := make(map[string]bool, len(dev.Metrics))
	for _, m := range dev.Metrics {
		has[m] = true
	}
	minutes := make(map[int64]*Reading)
	for _, m := range metrics {
		if !has[m.name] {
			continue
		}
		pts, err := c.series(ctx, dev.Name, m.name, from, to)
		if err != nil {
			return nil, err
		}
		if m.name == "voltage" && len(pts) == 0 {
			return nil, nil
		}
		byMinute := make(map[int64]stats)
		for _, p := range pts {
			if p.v < m.min || p.v > m.max {
				continue
			}
			k := int64(math.Floor(p.ts / 60))
			s, ok := byMinute[k]
			if !ok {
				s.min, s.max = p.v, p.v
			}
			s.sum, s.n, s.last = s.sum+p.v, s.n+1, p.v
			s.min, s.max = math.Min(s.min, p.v), math.Max(s.max, p.v)
			byMinute[k] = s
		}
		for k, s := range byMinute {
			r := minutes[k]
			if r == nil {
				r = &Reading{Device: dev.Name, Time: time.Unix(k*60, 0).UTC()}
				minutes[k] = r
			}
			m.set(r, s)
		}
	}
	out := make([]Reading, 0, len(minutes))
	for _, r := range minutes {
		out = append(out, *r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Time.Before(out[j].Time) })
	return out, nil
}
