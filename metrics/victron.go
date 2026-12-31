package metrics

import (
	"github.com/hazel/airquality/victron"
	"github.com/prometheus/client_golang/prometheus"
)

var batteryGauges = []struct {
	name, help string
	value      func(victron.Reading) *float64
}{
	{"airquality_battery_voltage_volts", "Battery voltage, one-minute mean.", func(r victron.Reading) *float64 { return r.VoltageV }},
	{"airquality_battery_current_amperes", "Battery current, one-minute mean; positive while charging.", func(r victron.Reading) *float64 { return r.CurrentA }},
	{"airquality_battery_current_min_amperes", "Lowest battery current in the minute.", func(r victron.Reading) *float64 { return r.CurrentMinA }},
	{"airquality_battery_current_max_amperes", "Highest battery current in the minute.", func(r victron.Reading) *float64 { return r.CurrentMaxA }},
	{"airquality_battery_power_watts", "Battery power, one-minute mean; positive while charging.", func(r victron.Reading) *float64 { return r.PowerW }},
	{"airquality_battery_power_min_watts", "Lowest battery power in the minute.", func(r victron.Reading) *float64 { return r.PowerMinW }},
	{"airquality_battery_power_max_watts", "Highest battery power in the minute.", func(r victron.Reading) *float64 { return r.PowerMaxW }},
	{"airquality_battery_state_of_charge_percent", "Battery state of charge.", func(r victron.Reading) *float64 { return r.SoCPercent }},
	{"airquality_battery_consumed_amp_hours", "Charge taken from the battery since full; negative, zero when full.", func(r victron.Reading) *float64 { return r.ConsumedAh }},
	{"airquality_battery_starter_voltage_volts", "Starter battery voltage (auxiliary input).", func(r victron.Reading) *float64 { return r.StarterV }},
	{"airquality_battery_midpoint_voltage_volts", "Battery bank midpoint voltage (auxiliary input).", func(r victron.Reading) *float64 { return r.MidpointV }},
	{"airquality_battery_reading_timestamp_seconds", "Unix time of the latest battery reading.", func(r victron.Reading) *float64 {
		v := float64(r.Time.Unix())
		return &v
	}},
}

func (m *Metrics) registerVictron() {
	m.battery = make(map[string]*prometheus.GaugeVec)
	for _, g := range batteryGauges {
		m.battery[g.name] = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: g.name, Help: g.help}, sensorLabels)
		m.registry.MustRegister(m.battery[g.name])
	}
	m.victronEnabled = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "airquality_victron_enabled",
		Help: "1 when battery recording is running, 0 when off or disabled (e.g. migration not applied).",
	})
	m.registry.MustRegister(m.victronEnabled)
}

// SetVictronEnabled reports whether battery recording is running.
func (m *Metrics) SetVictronEnabled(on bool) {
	m.victronEnabled.Set(0)
	if on {
		m.victronEnabled.Set(1)
	}
}

// UpdateBattery sets gauges from the latest reading. Temperature shares the
// gauge other sources use. A null value removes its series. room empty means
// the device name.
func (m *Metrics) UpdateBattery(r victron.Reading, room string) {
	if room == "" {
		room = r.Device
	}
	l := []string{"victron", r.Device, r.Device, room}
	setOrDelete(m.temperature, l, r.TemperatureC)
	for _, g := range batteryGauges {
		setOrDelete(m.battery[g.name], l, g.value(r))
	}
}
