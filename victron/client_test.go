package victron

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)

type sample struct {
	at time.Time
	v  float64
}

// fakeLogger serves /api/devices and /api/series like vlog: an inclusive
// range, and min/max thinning above 2000 points.
type fakeLogger struct {
	series   map[string][]sample
	requests []string
	status   int
}

func (f *fakeLogger) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if f.status != 0 {
		http.Error(w, "nope", f.status)
		return
	}
	if r.URL.Path == "/api/devices" {
		w.Write([]byte(`{"mode":"live","devices":[
			{"name":"solar","kind":"solar","model":"MPPT","metrics":[{"metric":"solar_power"}]},
			{"name":"house","kind":"battery","model":"BMV-712 Smart","metrics":[{"metric":"voltage"},{"metric":"current"},{"metric":"power"},{"metric":"soc"},{"metric":"consumed_ah"}]},
			{"name":"unseen","kind":null,"model":null,"metrics":[]}]}`))
		return
	}
	q := r.URL.Query()
	f.requests = append(f.requests, q.Get("metric"))
	from, _ := strconv.ParseFloat(q.Get("from"), 64)
	to, _ := strconv.ParseFloat(q.Get("to"), 64)
	var ts []float64
	var vs []any
	var in []sample
	for _, s := range f.series[q.Get("metric")] {
		x := float64(s.at.UnixMilli()) / 1000
		if x >= from && x <= to {
			in = append(in, s)
		}
	}
	const nb = 999
	if len(in) > 2000 { // min and max of each bucket
		width := (to - from) / nb
		thinned := []sample{}
		for i := 0; i < len(in); {
			b := int((float64(in[i].at.UnixMilli())/1000 - from) / width)
			lo, hi := in[i], in[i]
			for ; i < len(in) && int((float64(in[i].at.UnixMilli())/1000-from)/width) == b; i++ {
				if in[i].v < lo.v {
					lo = in[i]
				}
				if in[i].v > hi.v {
					hi = in[i]
				}
			}
			thinned = append(thinned, lo)
			if hi != lo {
				thinned = append(thinned, hi)
			}
		}
		in = thinned
	}
	var prev float64
	for _, s := range in {
		x := float64(s.at.UnixMilli()) / 1000
		if prev != 0 && x-prev > 60 {
			ts = append(ts, (x+prev)/2)
			vs = append(vs, nil)
		}
		ts = append(ts, x)
		vs = append(vs, s.v)
		prev = x
	}
	json.NewEncoder(w).Encode(map[string]any{"kind": "numeric", "ts": ts, "values": vs})
}

func start(t *testing.T, f *fakeLogger) *Client {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return NewClient(srv.URL + "/")
}

func eq(t *testing.T, name string, got *float64, want float64) {
	t.Helper()
	if got == nil || math.Abs(*got-want) > 1e-9 {
		t.Errorf("%s = %v, want %v", name, deref(got), want)
	}
}

func deref(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}

func TestDevices_OnlyBatteryMonitors(t *testing.T) {
	c := start(t, &fakeLogger{})
	devs, err := c.Devices(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(devs) != 1 || devs[0].Name != "house" || devs[0].Model != "BMV-712 Smart" || len(devs[0].Metrics) != 5 {
		t.Fatalf("devices = %+v", devs)
	}
}

func TestReadings_SummarisesEachMinute(t *testing.T) {
	at := func(sec int) time.Time { return t0.Add(time.Duration(sec) * time.Second) }
	f := &fakeLogger{series: map[string][]sample{
		"voltage":     {{at(0), 13}, {at(30), 14}, {at(60), 12}},
		"current":     {{at(0), -1}, {at(30), 5}},
		"power":       {{at(0), -13}, {at(30), 70}, {at(60), 0}},
		"soc":         {{at(0), 80}, {at(30), 81}},
		"consumed_ah": {{at(0), -20}, {at(30), -19}},
	}}
	c := start(t, f)
	dev := Device{Name: "house", Metrics: []string{"voltage", "current", "power", "soc", "consumed_ah"}}
	// The sample at 60 s belongs to the next minute although the logger's
	// range includes its end.
	rs, err := c.Readings(context.Background(), dev, t0, t0.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) != 1 {
		t.Fatalf("got %d readings: %+v", len(rs), rs)
	}
	r := rs[0]
	if r.Device != "house" || !r.Time.Equal(t0) {
		t.Errorf("key = %s %s", r.Device, r.Time)
	}
	eq(t, "voltage", r.VoltageV, 13.5)
	eq(t, "current", r.CurrentA, 2)
	eq(t, "current min", r.CurrentMinA, -1)
	eq(t, "current max", r.CurrentMaxA, 5)
	eq(t, "power", r.PowerW, 28.5)
	eq(t, "power min", r.PowerMinW, -13)
	eq(t, "power max", r.PowerMaxW, 70)
	eq(t, "soc", r.SoCPercent, 81)
	eq(t, "consumed", r.ConsumedAh, -19)
	if r.TemperatureC != nil || r.StarterV != nil || r.MidpointV != nil {
		t.Errorf("metrics the monitor does not report must stay null: %+v", r)
	}
}

func TestReadings_GapsAreMissingNotZero(t *testing.T) {
	f := &fakeLogger{series: map[string][]sample{
		"voltage": {{t0, 13}, {t0.Add(5 * time.Minute), 12}},
		"current": {{t0, 1}},
	}}
	c := start(t, f)
	rs, err := c.Readings(context.Background(), Device{Name: "house", Metrics: []string{"voltage", "current"}}, t0, t0.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) != 2 || !rs[1].Time.Equal(t0.Add(5*time.Minute)) {
		t.Fatalf("readings = %+v", rs)
	}
	if rs[1].CurrentA != nil {
		t.Errorf("missing current = %v, want nil", *rs[1].CurrentA)
	}
}

// Above 2000 points the logger returns only bucket extremes, whose mean is
// wrong. The client must narrow the range until it gets every sample.
func TestReadings_NeverAveragesThinnedData(t *testing.T) {
	var s []sample
	for i := 0; i < 3600; i++ { // 1 Hz, one spike per minute
		v := 10.0
		if i%60 == 0 {
			v = 610
		}
		s = append(s, sample{t0.Add(time.Duration(i) * time.Second), v})
	}
	c := start(t, &fakeLogger{series: map[string][]sample{"power": s}})
	rs, err := c.Readings(context.Background(), Device{Name: "house", Metrics: []string{"power"}}, t0, t0.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) != 60 {
		t.Fatalf("got %d minutes", len(rs))
	}
	for _, r := range rs {
		eq(t, "mean power", r.PowerW, 20)
		eq(t, "max power", r.PowerMaxW, 610)
	}
}

// Empty hours cost one request, so catching up over a long outage is cheap.
func TestReadings_EmptyRangeStopsAfterVoltage(t *testing.T) {
	f := &fakeLogger{}
	c := start(t, f)
	rs, err := c.Readings(context.Background(), Device{Name: "house", Metrics: []string{"current", "voltage", "soc"}}, t0, t0.Add(time.Hour))
	if err != nil || len(rs) != 0 {
		t.Fatalf("rs=%v err=%v", rs, err)
	}
	if strings.Join(f.requests, ",") != "voltage" {
		t.Errorf("requests = %v", f.requests)
	}
}

func TestReadings_ImplausibleValuesDropped(t *testing.T) {
	f := &fakeLogger{series: map[string][]sample{
		"voltage": {{t0, 13}},
		"soc":     {{t0, 4000}},
	}}
	c := start(t, f)
	rs, err := c.Readings(context.Background(), Device{Name: "house", Metrics: []string{"voltage", "soc"}}, t0, t0.Add(time.Minute))
	if err != nil || len(rs) != 1 {
		t.Fatalf("rs=%v err=%v", rs, err)
	}
	if rs[0].SoCPercent != nil {
		t.Errorf("soc = %v, want nil", *rs[0].SoCPercent)
	}
}

func TestClient_HTTPErrorIsReported(t *testing.T) {
	c := start(t, &fakeLogger{status: 502})
	if _, err := c.Devices(context.Background()); err == nil || !strings.Contains(err.Error(), "502") {
		t.Errorf("err = %v", err)
	}
}

func TestValidateURL(t *testing.T) {
	for raw, ok := range map[string]bool{
		"http://192.168.1.50:8080":    true,
		"https://battery.example.org": true,
		"192.168.1.50:8080":           false,
		"ftp://host":                  false,
		"http://":                     false,
		"http://user:secret@host":     false,
	} {
		err := ValidateURL(raw)
		if (err == nil) != ok {
			t.Errorf("%s: err = %v, want ok=%v", raw, err, ok)
		}
		if err != nil && strings.Contains(err.Error(), "secret") {
			t.Errorf("error leaks credentials: %v", err)
		}
	}
}
