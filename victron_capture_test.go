package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hazel/airquality/config"
	"github.com/hazel/airquality/metrics"
	"github.com/hazel/airquality/victron"
)

type window struct{ from, to time.Time }

// fakeVictronAPI has a reading for every minute from first to last.
type fakeVictronAPI struct {
	first, last time.Time
	calls       []window
	failAfter   int // fail calls beyond this many; 0 never
}

func (f *fakeVictronAPI) Devices(context.Context) ([]victron.Device, error) {
	return []victron.Device{{Name: "house", Metrics: []string{"voltage"}}}, nil
}

func (f *fakeVictronAPI) Readings(_ context.Context, d victron.Device, from, to time.Time) ([]victron.Reading, error) {
	if f.failAfter > 0 && len(f.calls) >= f.failAfter {
		return nil, errors.New("logger down")
	}
	f.calls = append(f.calls, window{from, to})
	var out []victron.Reading
	for t := from; t.Before(to); t = t.Add(time.Minute) {
		if !t.Before(f.first) && !t.After(f.last) {
			out = append(out, victron.Reading{Device: d.Name, Time: t, VoltageV: fp(13)})
		}
	}
	return out, nil
}

type fakeVictronStore struct {
	rows   map[time.Time]victron.Reading
	latest time.Time
}

func (s *fakeVictronStore) LatestBatteryReading(context.Context, string) (time.Time, bool, error) {
	return s.latest, !s.latest.IsZero(), nil
}

func (s *fakeVictronStore) UpsertBatteryReadings(_ context.Context, rs []victron.Reading) (int64, error) {
	for _, r := range rs {
		s.rows[r.Time] = r
	}
	return int64(len(rs)), nil
}

func newBatteryTest(now time.Time) (*batteryRecorder, *fakeVictronAPI, *fakeVictronStore) {
	api := &fakeVictronAPI{first: now.Add(-365 * 24 * time.Hour), last: now}
	db := &fakeVictronStore{rows: map[time.Time]victron.Reading{}}
	return &batteryRecorder{api: api, db: db, now: func() time.Time { return now }}, api, db
}

var batNow = time.Date(2026, 12, 31, 12, 30, 20, 0, time.UTC)

func TestBatteryPoll_ResumesAfterLastStoredMinute(t *testing.T) {
	rec, api, db := newBatteryTest(batNow)
	db.latest = batNow.Truncate(time.Minute).Add(-150 * time.Minute)
	if err := rec.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(db.rows) != 149 {
		t.Errorf("stored %d minutes, want 149", len(db.rows))
	}
	for _, c := range api.calls {
		if c.to.Sub(c.from) > victron.MaxWindow {
			t.Errorf("window %v is longer than MaxWindow", c)
		}
	}
	// Nothing new: a second poll in the same minute asks for nothing.
	n := len(api.calls)
	if err := rec.Poll(context.Background()); err != nil || len(api.calls) != n {
		t.Errorf("err=%v, %d extra calls", err, len(api.calls)-n)
	}
}

func TestBatteryPoll_StoresOnlyFinishedMinutes(t *testing.T) {
	// 5 s past the minute the logger may still hold the last sample.
	now := batNow.Truncate(time.Minute).Add(5 * time.Second)
	rec, _, db := newBatteryTest(now)
	db.latest = now.Truncate(time.Minute).Add(-3 * time.Minute)
	if err := rec.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(db.rows) != 1 {
		t.Errorf("stored %d minutes, want 1", len(db.rows))
	}
}

func TestBatteryPoll_FirstRunLoadsTheDashboardWindow(t *testing.T) {
	rec, _, db := newBatteryTest(batNow)
	if err := rec.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if want := int(cacheDuration / time.Minute); len(db.rows) != want {
		t.Errorf("stored %d minutes, want %d", len(db.rows), want)
	}
}

func TestBatteryPoll_FailureKeepsProgressAndResumes(t *testing.T) {
	rec, api, db := newBatteryTest(batNow)
	db.latest = batNow.Truncate(time.Minute).Add(-181 * time.Minute)
	api.failAfter = 1
	if err := rec.Poll(context.Background()); err == nil {
		t.Fatal("want an error")
	}
	if len(db.rows) != 60 {
		t.Fatalf("stored %d minutes before the failure, want 60", len(db.rows))
	}
	api.failAfter = 0
	if err := rec.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(db.rows) != 180 {
		t.Errorf("stored %d minutes, want 180", len(db.rows))
	}
}

// While the logger is down for days, polls must not rescan the whole gap.
func TestBatteryPoll_DoesNotRescanEmptyHours(t *testing.T) {
	rec, api, db := newBatteryTest(batNow)
	db.latest = batNow.Truncate(time.Minute).Add(-10 * 24 * time.Hour)
	api.last = db.latest
	if err := rec.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	n := len(api.calls)
	rec.now = func() time.Time { return batNow.Add(time.Minute) }
	if err := rec.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := len(api.calls) - n; got != 1 {
		t.Errorf("second poll made %d requests, want 1", got)
	}
}

func TestBatteryPoll_FutureRowDoesNotStopPolling(t *testing.T) {
	rec, api, db := newBatteryTest(batNow)
	api.last = batNow.Add(time.Hour)
	db.latest = batNow.Add(48 * time.Hour)
	if err := rec.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	rec.now = func() time.Time { return batNow.Add(2 * time.Minute) }
	if err := rec.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(db.rows) != 2 {
		t.Errorf("stored %d minutes, want 2", len(db.rows))
	}
}

type fakeBatteryTable struct {
	ok  bool
	err error
}

func (f fakeBatteryTable) BatteryTableExists(context.Context) (bool, error) { return f.ok, f.err }

func TestVictronStartup(t *testing.T) {
	cases := []struct {
		url   string
		table fakeBatteryTable
		want  bool
		log   string
	}{
		{"http://h:8080", fakeBatteryTable{ok: true}, true, ""},
		{"http://h:8080", fakeBatteryTable{}, false, "20261231000000_create_battery_readings.sql"},
		{"http://h:8080", fakeBatteryTable{err: errors.New("denied")}, false, "denied"},
		{"", fakeBatteryTable{ok: true}, false, ""},
	}
	for _, c := range cases {
		var logged string
		m := metrics.New()
		got := victronStartup(context.Background(), c.table, c.url, m, func(f string, a ...any) { logged += fmt.Sprintf(f, a...) })
		if got != c.want || !strings.Contains(logged, c.log) || (c.log == "") != (logged == "") {
			t.Errorf("%+v: got %v, log %q", c, got, logged)
		}
		if v := gaugeValue(t, m, "airquality_victron_enabled"); (v == 1) != c.want {
			t.Errorf("%+v: enabled gauge %v", c, v)
		}
	}
}

func TestDownsampleBattery(t *testing.T) {
	from := batNow.Truncate(time.Hour)
	rows := []victron.Reading{
		{Device: "house", Time: from, VoltageV: fp(13), PowerW: fp(100), PowerMinW: fp(-500), PowerMaxW: fp(200), SoCPercent: fp(80), CurrentA: fp(1), CurrentMinA: fp(0), CurrentMaxA: fp(2)},
		{Device: "van", Time: from, VoltageV: fp(24)},
		{Device: "house", Time: from.Add(time.Minute), VoltageV: fp(14), PowerW: fp(-50), PowerMinW: fp(-60), PowerMaxW: fp(900), SoCPercent: fp(81), CurrentA: fp(3), CurrentMinA: fp(-9), CurrentMaxA: fp(4)},
		{Device: "house", Time: from.Add(10 * time.Minute), VoltageV: fp(12)},
	}
	got := downsampleBattery(rows, from, (10 * time.Minute).Milliseconds())
	if len(got) != 3 {
		t.Fatalf("got %d buckets: %+v", len(got), got)
	}
	b := got[0]
	for name, v := range map[string][2]float64{
		"voltage": {*b.VoltageV, 13.5}, "power": {*b.PowerW, 25}, "power min": {*b.PowerMinW, -500}, "power max": {*b.PowerMaxW, 900},
		"soc": {*b.SoCPercent, 81}, "current min": {*b.CurrentMinA, -9}, "current max": {*b.CurrentMaxA, 4},
	} {
		if v[0] != v[1] {
			t.Errorf("%s = %v, want %v", name, v[0], v[1])
		}
	}
	if b.StarterV != nil || got[2].PowerW != nil {
		t.Error("unreported values must stay null")
	}
}

func TestDataHandler_Battery(t *testing.T) {
	c := newTestCache()
	c.victronEnabled = true
	now := time.Now().UTC().Truncate(time.Minute)
	var rows []victron.Reading
	for i := 20; i > 0; i-- {
		rows = append(rows, victron.Reading{Device: "house", Time: now.Add(-time.Duration(i) * time.Minute), VoltageV: fp(float64(i))})
	}
	c.addBattery(rows)
	c.addBattery(rows[10:]) // repeats are ignored
	cfg := config.Config{Sensors: map[string]config.Sensor{"victron/house": {Room: "Shed"}}}
	w := httptest.NewRecorder()
	url := fmt.Sprintf("/api/data?from=%d&stepSize=600000", now.Add(-20*time.Minute).UnixMilli())
	dataHandler(c, cfg).ServeHTTP(w, httptest.NewRequest("GET", url, nil))
	var body struct {
		Battery struct {
			Enabled bool `json:"enabled"`
			Devices []struct {
				Name, Room string
				Latest     struct {
					VoltageV float64 `json:"voltage_v"`
				}
				Readings []struct {
					VoltageV float64 `json:"voltage_v"`
				}
			}
		} `json:"battery"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	b := body.Battery
	if !b.Enabled || len(b.Devices) != 1 || b.Devices[0].Name != "house" || b.Devices[0].Room != "Shed" {
		t.Fatalf("battery = %+v", b)
	}
	// The latest value is a raw minute, not a bucket.
	if len(b.Devices[0].Readings) != 2 || b.Devices[0].Readings[0].VoltageV != 15.5 || b.Devices[0].Latest.VoltageV != 1 {
		t.Errorf("device = %+v", b.Devices[0])
	}
}

func TestResolveVictronURL(t *testing.T) {
	file := config.Config{Victron: config.Victron{URL: "http://file:1"}}
	if u, err := resolveVictronURL("", file); err != nil || u != "http://file:1" {
		t.Errorf("file: %q %v", u, err)
	}
	if u, err := resolveVictronURL("http://env:2", file); err != nil || u != "http://env:2" {
		t.Errorf("env: %q %v", u, err)
	}
	if _, err := resolveVictronURL("nope", file); err == nil {
		t.Error("invalid VICTRON_URL accepted")
	}
	if u, err := resolveVictronURL("", config.Config{}); err != nil || u != "" {
		t.Errorf("unset: %q %v", u, err)
	}
}
