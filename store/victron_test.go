package store

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/hazel/airquality/victron"
)

const testBattery = "test-battery"

func cleanupBattery(t *testing.T, s *Store) {
	t.Helper()
	clean := func() {
		if _, err := s.pool.Exec(context.Background(), `DELETE FROM battery_readings WHERE device = $1`, testBattery); err != nil {
			t.Fatalf("cleanup: %v", err)
		}
	}
	clean()
	t.Cleanup(clean)
}

func TestBatteryReadings_RoundTripAndIdempotent(t *testing.T) {
	s := openTestStore(t)
	cleanupBattery(t, s)
	ctx := context.Background()
	t0 := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	full := victron.Reading{
		Device: testBattery, Time: t0, VoltageV: fp(13.7), CurrentA: fp(1), CurrentMinA: fp(-2), CurrentMaxA: fp(3),
		PowerW: fp(14), PowerMinW: fp(-27), PowerMaxW: fp(41), SoCPercent: fp(99.9), ConsumedAh: fp(-0.2),
		TemperatureC: fp(20), StarterV: fp(12.6), MidpointV: fp(6.8),
	}
	sparse := victron.Reading{Device: testBattery, Time: t0.Add(time.Minute), VoltageV: fp(13.6)}

	for i, want := range []int64{2, 0} {
		n, err := s.UpsertBatteryReadings(ctx, []victron.Reading{full, sparse})
		if err != nil || n != want {
			t.Fatalf("write %d: n=%d err=%v, want %d", i, n, err, want)
		}
	}
	got, err := s.QueryBatteryReadings(ctx, t0, t0.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, []victron.Reading{full, sparse}) {
		t.Errorf("got %+v", got)
	}
}

func TestLatestBatteryReading(t *testing.T) {
	s := openTestStore(t)
	cleanupBattery(t, s)
	ctx := context.Background()
	if _, ok, err := s.LatestBatteryReading(ctx, testBattery); err != nil || ok {
		t.Fatalf("empty: ok=%v err=%v", ok, err)
	}
	t0 := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, err := s.UpsertBatteryReadings(ctx, []victron.Reading{
		{Device: testBattery, Time: t0.Add(time.Minute), VoltageV: fp(1)}, {Device: testBattery, Time: t0, VoltageV: fp(1)},
	}); err != nil {
		t.Fatal(err)
	}
	ts, ok, err := s.LatestBatteryReading(ctx, testBattery)
	if err != nil || !ok || !ts.Equal(t0.Add(time.Minute)) {
		t.Errorf("latest = %v %v %v", ts, ok, err)
	}
}

func TestBatteryTableExists(t *testing.T) {
	s := openTestStore(t)
	if ok, err := s.BatteryTableExists(context.Background()); err != nil || !ok {
		t.Errorf("ok=%v err=%v", ok, err)
	}
}
