package store

import (
	"context"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hazel/airquality/supabase"
)

const (
	// migrateLock is the advisory lock that lets one instance migrate at a
	// time. The number is arbitrary but must never change.
	migrateLock = 7203118450
	// migrateTimeout bounds a whole run, waiting for another instance included.
	migrateTimeout = 5 * time.Minute
)

type migration struct{ version, name, sql string }

var migrationName = regexp.MustCompile(`^(\d{14})_\w+\.sql$`)

// loadMigrations reads migrations/<14-digit version>_<name>.sql in order.
func loadMigrations(fsys fs.FS) ([]migration, error) {
	files, err := fs.Glob(fsys, "migrations/*.sql")
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("no migrations found")
	}
	var out []migration
	for _, f := range files { // Glob sorts by name, so by version
		name := path.Base(f)
		m := migrationName.FindStringSubmatch(name)
		if m == nil {
			return nil, fmt.Errorf("migration %s: name must be YYYYMMDDHHMMSS_name.sql", name)
		}
		if n := len(out); n > 0 && out[n-1].version == m[1] {
			return nil, fmt.Errorf("migrations %s and %s have the same version", out[n-1].name, name)
		}
		sql, err := fs.ReadFile(fsys, f)
		if err != nil {
			return nil, err
		}
		out = append(out, migration{m[1], name, string(sql)})
	}
	return out, nil
}

func hasRelation(name string) string {
	return `SELECT to_regclass('` + name + `') IS NOT NULL`
}

func hasColumn(table, column string) string {
	return `SELECT EXISTS (SELECT 1 FROM pg_attribute
		WHERE attrelid = to_regclass('` + table + `') AND attname = '` + column + `' AND NOT attisdropped)`
}

// handApplied covers the migrations that were run with psql before the app
// kept a history. Each query asks whether the last thing its file creates
// exists; if so, the file is recorded without running it (two of them cannot
// run twice). Migrations added from now on need no entry.
var handApplied = map[string]string{
	"20260322000000": hasRelation("readings_sensor_idx"),
	"20260322000001": hasRelation("ac_states_device_idx"),
	"20260322000002": hasRelation("weather_timestamp_idx"),
	"20260323000000": hasRelation("annotations_timestamp_idx"),
	"20260323000001": hasColumn("annotations", "room"),
	"20260328000000": hasColumn("readings", "p100"),
	"20261120000000": hasRelation("tempest_events_timestamp_idx"),
	"20261121000000": hasRelation("weather_forecast_valid_time_idx"),
	"20261231000000": hasRelation("battery_readings_timestamp_idx"),
}

// Migrate applies the embedded migrations the database does not have yet, in
// order. Each runs in its own transaction together with its history row, so
// a failure leaves nothing half done and the next run resumes there.
// Instances starting together take turns.
func (s *Store) Migrate(ctx context.Context, logf func(string, ...any)) error {
	if err := s.migrate(ctx, supabase.Migrations, logf); err != nil {
		return err
	}
	s.extras = s.detectOpenMeteoExtras(ctx)
	return nil
}

func (s *Store) migrate(ctx context.Context, fsys fs.FS, logf func(string, ...any)) error {
	migrations, err := loadMigrations(fsys)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, migrateTimeout)
	defer cancel()
	// A connection of its own: closing it releases the lock, however this ends.
	conn, err := pgx.ConnectConfig(ctx, s.pool.Config().ConnConfig)
	if err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	defer conn.Close(context.Background())
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, int64(migrateLock)); err != nil {
		return fmt.Errorf("migrate: wait for lock: %w", err)
	}
	if _, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version    text        PRIMARY KEY,
		name       text        NOT NULL,
		applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		return fmt.Errorf("migrate: create history table: %w", err)
	}
	rows, err := conn.Query(ctx, `SELECT version FROM schema_migrations`)
	if err != nil {
		return fmt.Errorf("migrate: read history: %w", err)
	}
	versions, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("migrate: read history: %w", err)
	}
	done := make(map[string]bool, len(versions))
	for _, v := range versions {
		done[v] = true
	}
	for _, m := range migrations {
		if done[m.version] {
			continue
		}
		adopted, err := applyMigration(ctx, conn, m)
		if err != nil {
			return fmt.Errorf("migration %s: %w", m.name, err)
		}
		if adopted {
			logf("Migration %s: already in place, recorded", m.name)
		} else {
			logf("Migration %s: applied", m.name)
		}
	}
	return nil
}

// applyMigration runs and records m, or only records it if it was applied by
// hand (adopted).
func applyMigration(ctx context.Context, conn *pgx.Conn, m migration) (adopted bool, err error) {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(context.Background())
	if probe, ok := handApplied[m.version]; ok {
		if err := tx.QueryRow(ctx, probe).Scan(&adopted); err != nil {
			return false, err
		}
	}
	if !adopted {
		// The previous version keeps recording during a rollout. Give up
		// rather than queue behind a long query and block its writes.
		if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout = '10s'`); err != nil {
			return false, err
		}
		// The simple protocol allows several statements in one call.
		if _, err := conn.PgConn().Exec(ctx, m.sql).ReadAll(); err != nil {
			return false, err
		}
	}
	if _, err := tx.Exec(ctx, `INSERT INTO schema_migrations (version, name) VALUES ($1, $2)`, m.version, m.name); err != nil {
		return false, err
	}
	return adopted, tx.Commit(ctx)
}
