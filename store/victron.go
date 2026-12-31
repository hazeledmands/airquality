package store

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/hazel/airquality/victron"
)

// batteryCols are the battery_readings value columns, in the order
// batteryValues and batteryTargets return them.
var batteryCols = []string{
	"voltage_v", "current_a", "current_min_a", "current_max_a", "power_w", "power_min_w", "power_max_w",
	"soc_percent", "consumed_ah", "temp_c", "starter_v", "midpoint_v",
}

func batteryValues(r victron.Reading) []any {
	return []any{r.VoltageV, r.CurrentA, r.CurrentMinA, r.CurrentMaxA, r.PowerW, r.PowerMinW, r.PowerMaxW,
		r.SoCPercent, r.ConsumedAh, r.TemperatureC, r.StarterV, r.MidpointV}
}

func batteryTargets(r *victron.Reading) []any {
	return []any{&r.VoltageV, &r.CurrentA, &r.CurrentMinA, &r.CurrentMaxA, &r.PowerW, &r.PowerMinW, &r.PowerMaxW,
		&r.SoCPercent, &r.ConsumedAh, &r.TemperatureC, &r.StarterV, &r.MidpointV}
}

var upsertBatterySQL = mergeUpsertSQL("battery_readings", []string{"device", "timestamp"}, batteryCols)

// BatteryTableExists reports whether the battery migration has been applied.
func (s *Store) BatteryTableExists(ctx context.Context) (bool, error) {
	var ok bool
	if err := s.pool.QueryRow(ctx, `SELECT to_regclass('battery_readings') IS NOT NULL`).Scan(&ok); err != nil {
		return false, fmt.Errorf("check battery table: %w", err)
	}
	return ok, nil
}

// UpsertBatteryReadings writes readings (idempotent) and returns how many
// rows were inserted or changed.
func (s *Store) UpsertBatteryReadings(ctx context.Context, rows []victron.Reading) (int64, error) {
	return s.batchExec(ctx, len(rows), func(i int) (string, []any) {
		return upsertBatterySQL, append([]any{rows[i].Device, rows[i].Time}, batteryValues(rows[i])...)
	}, func(i int) string { return "battery " + rows[i].Device + " at " + rows[i].Time.Format(time.RFC3339) })
}

// QueryBatteryReadings returns readings in [from, to), oldest first.
func (s *Store) QueryBatteryReadings(ctx context.Context, from, to time.Time) ([]victron.Reading, error) {
	rows, err := s.pool.Query(ctx, `SELECT device, timestamp, `+strings.Join(batteryCols, ", ")+`
		FROM battery_readings WHERE timestamp >= $1 AND timestamp < $2 ORDER BY timestamp ASC, device ASC`, from, to)
	if err != nil {
		return nil, fmt.Errorf("query battery readings: %w", err)
	}
	defer rows.Close()
	var out []victron.Reading
	for rows.Next() {
		var r victron.Reading
		if err := rows.Scan(append([]any{&r.Device, &r.Time}, batteryTargets(&r)...)...); err != nil {
			return nil, fmt.Errorf("scan battery reading: %w", err)
		}
		r.Time = r.Time.UTC()
		out = append(out, r)
	}
	return out, rows.Err()
}

// LatestBatteryReading returns the newest stored minute for a device.
func (s *Store) LatestBatteryReading(ctx context.Context, device string) (time.Time, bool, error) {
	var ts *time.Time
	if err := s.pool.QueryRow(ctx, `SELECT max(timestamp) FROM battery_readings WHERE device = $1`, device).Scan(&ts); err != nil {
		return time.Time{}, false, fmt.Errorf("latest battery reading: %w", err)
	}
	if ts == nil {
		return time.Time{}, false, nil
	}
	return ts.UTC(), true, nil
}
