package main

import (
	"time"

	"github.com/hazel/airquality/config"
	"github.com/hazel/airquality/victron"
)

// addBattery appends readings the cache does not have yet and drops the ones
// older than the cache window. Each device's readings arrive in time order.
func (c *dataCache) addBattery(rows []victron.Reading) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.battery == nil {
		c.battery = make(map[string][]victron.Reading)
	}
	cutoff := time.Now().Add(-cacheDuration)
	for _, r := range rows {
		have := c.battery[r.Device]
		if n := len(have); n > 0 && !r.Time.After(have[n-1].Time) {
			continue
		}
		if len(have) == 0 {
			c.batteryOrder = append(c.batteryOrder, r.Device)
		}
		drop := 0
		for drop < len(have) && have[drop].Time.Before(cutoff) {
			drop++
		}
		c.battery[r.Device] = append(have[drop:], r)
	}
}

// snapshotBattery returns copies of the readings in [from, to], per device in
// the order they were first seen.
func (c *dataCache) snapshotBattery(from, to time.Time) [][]victron.Reading {
	c.mu.RLock()
	defer c.mu.RUnlock()
	var out [][]victron.Reading
	for _, name := range c.batteryOrder {
		var rows []victron.Reading
		for _, r := range c.battery[name] {
			if !r.Time.Before(from) && !r.Time.After(to) {
				rows = append(rows, r)
			}
		}
		if len(rows) > 0 {
			out = append(out, rows)
		}
	}
	return out
}

// downsampleBattery buckets readings into fixed steps per device. Extremes
// keep their extremes, charge state takes the bucket's last value and the
// rest the mean (so mean power times time is still the energy).
func downsampleBattery(rows []victron.Reading, from time.Time, stepMs int64) []victron.Reading {
	if stepMs <= 0 {
		return rows
	}
	type key struct {
		device string
		bucket int64
	}
	groups := make(map[key][]victron.Reading)
	var order []key
	fromMs := from.UnixMilli()
	for _, r := range rows {
		k := key{r.Device, fromMs + floorDiv(r.Time.UnixMilli()-fromMs, stepMs)*stepMs}
		if _, ok := groups[k]; !ok {
			order = append(order, k)
		}
		groups[k] = append(groups[k], r)
	}
	out := make([]victron.Reading, 0, len(order))
	for _, k := range order {
		g := groups[k]
		fold := func(get func(victron.Reading) *float64, f func(acc, v float64) float64) (*float64, float64) {
			var acc *float64
			n := 0.0
			for _, r := range g {
				v := get(r)
				if v == nil {
					continue
				}
				n++
				x := *v
				if acc != nil {
					x = f(*acc, x)
				}
				acc = &x
			}
			return acc, n
		}
		mean := func(get func(victron.Reading) *float64) *float64 {
			sum, n := fold(get, func(a, v float64) float64 { return a + v })
			if sum != nil {
				*sum /= n
			}
			return sum
		}
		pick := func(get func(victron.Reading) *float64, f func(acc, v float64) float64) *float64 {
			v, _ := fold(get, f)
			return v
		}
		lo := func(a, v float64) float64 { return min(a, v) }
		hi := func(a, v float64) float64 { return max(a, v) }
		last := func(_, v float64) float64 { return v }
		out = append(out, victron.Reading{
			Device: k.device, Time: time.UnixMilli(k.bucket).UTC(),
			VoltageV:     mean(func(r victron.Reading) *float64 { return r.VoltageV }),
			CurrentA:     mean(func(r victron.Reading) *float64 { return r.CurrentA }),
			CurrentMinA:  pick(func(r victron.Reading) *float64 { return r.CurrentMinA }, lo),
			CurrentMaxA:  pick(func(r victron.Reading) *float64 { return r.CurrentMaxA }, hi),
			PowerW:       mean(func(r victron.Reading) *float64 { return r.PowerW }),
			PowerMinW:    pick(func(r victron.Reading) *float64 { return r.PowerMinW }, lo),
			PowerMaxW:    pick(func(r victron.Reading) *float64 { return r.PowerMaxW }, hi),
			SoCPercent:   pick(func(r victron.Reading) *float64 { return r.SoCPercent }, last),
			ConsumedAh:   pick(func(r victron.Reading) *float64 { return r.ConsumedAh }, last),
			TemperatureC: mean(func(r victron.Reading) *float64 { return r.TemperatureC }),
			StarterV:     mean(func(r victron.Reading) *float64 { return r.StarterV }),
			MidpointV:    mean(func(r victron.Reading) *float64 { return r.MidpointV }),
		})
	}
	return out
}

type batteryData struct {
	// Enabled is true when recording runs, so the dashboard can say "no
	// readings in this range" rather than hide the section.
	Enabled bool                `json:"enabled"`
	Devices []batteryDeviceJSON `json:"devices"`
}

type batteryDeviceJSON struct {
	Name string `json:"name"`
	Room string `json:"room"` // config-file room, else the name
	// Latest is the newest raw (never downsampled) minute in range.
	Latest   batteryReadingJSON   `json:"latest"`
	Readings []batteryReadingJSON `json:"readings"`
}

type batteryReadingJSON struct {
	Timestamp    time.Time `json:"timestamp"`
	VoltageV     *float64  `json:"voltage_v"`
	CurrentA     *float64  `json:"current_a"`
	CurrentMinA  *float64  `json:"current_min_a"`
	CurrentMaxA  *float64  `json:"current_max_a"`
	PowerW       *float64  `json:"power_w"`
	PowerMinW    *float64  `json:"power_min_w"`
	PowerMaxW    *float64  `json:"power_max_w"`
	SoCPercent   *float64  `json:"soc_percent"`
	ConsumedAh   *float64  `json:"consumed_ah"`
	TemperatureC *float64  `json:"temp_c"`
	StarterV     *float64  `json:"starter_v"`
	MidpointV    *float64  `json:"midpoint_v"`
}

func batteryJSON(r victron.Reading) batteryReadingJSON {
	return batteryReadingJSON{
		Timestamp: r.Time, VoltageV: r.VoltageV, CurrentA: r.CurrentA, CurrentMinA: r.CurrentMinA, CurrentMaxA: r.CurrentMaxA,
		PowerW: r.PowerW, PowerMinW: r.PowerMinW, PowerMaxW: r.PowerMaxW, SoCPercent: r.SoCPercent, ConsumedAh: r.ConsumedAh,
		TemperatureC: r.TemperatureC, StarterV: r.StarterV, MidpointV: r.MidpointV,
	}
}

func buildBatteryData(enabled bool, perDevice [][]victron.Reading, from time.Time, stepMs int64, cfg config.Config) batteryData {
	bd := batteryData{Enabled: enabled, Devices: make([]batteryDeviceJSON, 0, len(perDevice))}
	for _, rows := range perDevice {
		name := rows[0].Device
		d := batteryDeviceJSON{Name: name, Room: cfg.Room("victron", name, name), Latest: batteryJSON(rows[len(rows)-1])}
		for _, r := range downsampleBattery(rows, from, stepMs) {
			d.Readings = append(d.Readings, batteryJSON(r))
		}
		bd.Devices = append(bd.Devices, d)
	}
	return bd
}
