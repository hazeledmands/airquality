package metrics

import (
	"testing"
	"time"

	"github.com/hazel/airquality/victron"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestUpdateBattery_SetsEveryField(t *testing.T) {
	m := New()
	r := victron.Reading{
		Device: "house", Time: time.Unix(1789564860, 0), VoltageV: fp(1), CurrentA: fp(2), CurrentMinA: fp(3), CurrentMaxA: fp(4),
		PowerW: fp(5), PowerMinW: fp(6), PowerMaxW: fp(7), SoCPercent: fp(8), ConsumedAh: fp(-9),
		TemperatureC: fp(10), StarterV: fp(11), MidpointV: fp(12),
	}
	m.UpdateBattery(r, "")
	l := []string{"victron", "house", "house", "house"}
	for name, want := range map[string]float64{
		"airquality_battery_voltage_volts": 1, "airquality_battery_current_amperes": 2,
		"airquality_battery_current_min_amperes": 3, "airquality_battery_current_max_amperes": 4,
		"airquality_battery_power_watts": 5, "airquality_battery_power_min_watts": 6, "airquality_battery_power_max_watts": 7,
		"airquality_battery_state_of_charge_percent": 8, "airquality_battery_consumed_amp_hours": -9,
		"airquality_battery_starter_voltage_volts": 11, "airquality_battery_midpoint_voltage_volts": 12,
		"airquality_battery_reading_timestamp_seconds": 1789564860,
	} {
		if got := testutil.ToFloat64(m.battery[name].WithLabelValues(l...)); got != want {
			t.Errorf("%s = %v, want %v", name, got, want)
		}
	}
	if got := testutil.ToFloat64(m.temperature.WithLabelValues(l...)); got != 10 {
		t.Errorf("temperature = %v", got)
	}
	// A value the monitor stops reporting disappears instead of going stale.
	r.StarterV = nil
	m.UpdateBattery(r, "")
	if n := testutil.CollectAndCount(m.battery["airquality_battery_starter_voltage_volts"]); n != 0 {
		t.Errorf("%d starter series left", n)
	}
}
