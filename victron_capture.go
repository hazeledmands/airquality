package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/hazel/airquality/config"
	"github.com/hazel/airquality/metrics"
	"github.com/hazel/airquality/store"
	"github.com/hazel/airquality/victron"
)

// Battery data is pulled from the Victron Bluetooth logger (vlog) rather than
// received over Bluetooth: the logger sits within range of the monitor and
// keeps every sample, so this app stores one-minute summaries and any outage
// here fills itself in on the next poll.

const (
	victronPollEvery = time.Minute
	// victronSettle is how long after a minute ends before it is read: the
	// logger holds the last sample until its 5 s sampling interval is over.
	victronSettle = 10 * time.Second
)

type victronAPI interface {
	Devices(ctx context.Context) ([]victron.Device, error)
	Readings(ctx context.Context, dev victron.Device, from, to time.Time) ([]victron.Reading, error)
}

type victronStore interface {
	LatestBatteryReading(ctx context.Context, device string) (time.Time, bool, error)
	UpsertBatteryReadings(ctx context.Context, rows []victron.Reading) (int64, error)
}

// batteryRecorder copies finished minutes from the logger to the database.
type batteryRecorder struct {
	api victronAPI
	db  victronStore
	now func() time.Time
	// onReadings receives every stored batch; onLatest the newest reading
	// for a device once a poll has caught up, so gauges never replay history.
	onReadings func([]victron.Reading)
	onLatest   func(victron.Reading)

	next map[string]time.Time // first minute not read yet, per device
}

// Poll reads every device from the minute after its newest stored one. On
// the first run it goes back as far as the dashboard does.
func (r *batteryRecorder) Poll(ctx context.Context) error {
	devs, err := r.api.Devices(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, d := range devs {
		if err := r.pollDevice(ctx, d); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", d.Name, err))
		}
	}
	return errors.Join(errs...)
}

func (r *batteryRecorder) pollDevice(ctx context.Context, d victron.Device) error {
	end := r.now().UTC().Add(-victronSettle).Truncate(time.Minute)
	from, ok := r.next[d.Name]
	if !ok {
		last, stored, err := r.db.LatestBatteryReading(ctx, d.Name)
		if err != nil {
			return err
		}
		from = end.Add(-cacheDuration)
		if stored {
			from = last.Add(time.Minute)
		}
		// A row from the future must not stop polling until the clock gets there.
		if from.After(end) {
			from = end
		}
		if r.next == nil {
			r.next = make(map[string]time.Time)
		}
		r.next[d.Name] = from
	}
	var latest *victron.Reading
	defer func() {
		if latest != nil && r.onLatest != nil {
			r.onLatest(*latest)
		}
	}()
	for from.Before(end) {
		to := from.Add(victron.MaxWindow)
		if to.After(end) {
			to = end
		}
		rows, err := r.api.Readings(ctx, d, from, to)
		if err != nil {
			return err
		}
		if len(rows) > 0 {
			if _, err := r.db.UpsertBatteryReadings(ctx, rows); err != nil {
				return err
			}
			if r.onReadings != nil {
				r.onReadings(rows)
			}
			latest = &rows[len(rows)-1]
		}
		// Advance past empty hours too: the logger never adds old samples.
		from = to
		r.next[d.Name] = to
	}
	return nil
}

func runVictron(ctx context.Context, rec *batteryRecorder, once bool) {
	poll := func() {
		if err := rec.Poll(ctx); err != nil && ctx.Err() == nil {
			log.Printf("Victron error: %v", err)
		}
	}
	poll()
	if once {
		return
	}
	ticker := time.NewTicker(victronPollEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			poll()
		}
	}
}

func newBatteryRecorder(api victronAPI, db *store.Store, cache *dataCache, m *metrics.Metrics, cfg config.Config) *batteryRecorder {
	return &batteryRecorder{
		api: api, db: db, now: time.Now,
		onReadings: cache.addBattery,
		onLatest: func(r victron.Reading) {
			m.UpdateBattery(r, cfg.Room("victron", r.Device, r.Device))
			log.Printf("  victron/%s: latest %s", r.Device, r.Time.Format(time.RFC3339))
		},
	}
}

// resolveVictronURL prefers VICTRON_URL, then the config file.
func resolveVictronURL(env string, file config.Config) (string, error) {
	if env == "" {
		return file.Victron.URL, nil
	}
	if err := victron.ValidateURL(env); err != nil {
		return "", fmt.Errorf("VICTRON_URL %w", err)
	}
	return env, nil
}

type batteryTableChecker interface {
	BatteryTableExists(ctx context.Context) (bool, error)
}

// victronStartup decides whether battery recording runs. Like Tempest, it is
// optional: with the URL set but the table missing, it is disabled with a
// loud log line and the rest of the app keeps running.
func victronStartup(ctx context.Context, db batteryTableChecker, url string, m *metrics.Metrics, logf func(string, ...any)) bool {
	if url == "" {
		return false
	}
	ok, err := db.BatteryTableExists(ctx)
	if err != nil || !ok {
		reason := "table battery_readings not found"
		if err != nil {
			reason = err.Error()
		}
		logf("VICTRON DISABLED: the logger URL is set but %s; apply supabase/migrations/20261231000000_create_battery_readings.sql and restart", reason)
		m.SetVictronEnabled(false)
		return false
	}
	m.SetVictronEnabled(true)
	return true
}
