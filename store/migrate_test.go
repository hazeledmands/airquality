package store

import (
	"context"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hazel/airquality/supabase"
)

const batteryVersion = "20261231000000"

// newTestDatabase creates an empty database on the DATABASE_URL server and
// drops it afterwards.
func newTestDatabase(t *testing.T) *Store {
	t.Helper()
	raw := os.Getenv("DATABASE_URL")
	if raw == "" {
		t.Skip("DATABASE_URL not set")
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("aq_migrate_test_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		admin.Close(ctx)
		t.Skipf("cannot create a test database: %v", err)
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	s, err := New(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		s.Close()
		admin.Exec(ctx, "DROP DATABASE "+name+" WITH (FORCE)")
		admin.Close(ctx)
	})
	return s
}

func files(t *testing.T) []string {
	t.Helper()
	names, err := fs.Glob(supabase.Migrations, "migrations/*.sql")
	if err != nil || len(names) < 8 {
		t.Fatalf("embedded migrations = %v, %v", names, err)
	}
	return names
}

// applyByHand runs migration files the way psql did before this runner.
func applyByHand(t *testing.T, s *Store, names []string) {
	t.Helper()
	for _, n := range names {
		sql, err := fs.ReadFile(supabase.Migrations, n)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.pool.Exec(context.Background(), string(sql), pgx.QueryExecModeSimpleProtocol); err != nil {
			t.Fatalf("%s: %v", n, err)
		}
	}
}

func count(t *testing.T, s *Store, sql string) int {
	t.Helper()
	var n int
	if err := s.pool.QueryRow(context.Background(), sql).Scan(&n); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return n
}

func recorder() (func(string, ...any), func() string) {
	var mu sync.Mutex
	var b strings.Builder
	return func(f string, a ...any) { mu.Lock(); defer mu.Unlock(); fmt.Fprintf(&b, f+"\n", a...) },
		func() string { mu.Lock(); defer mu.Unlock(); return b.String() }
}

func TestMigrate_EmptyDatabaseThenNothingToDo(t *testing.T) {
	s := newTestDatabase(t)
	ctx := context.Background()
	if err := s.Migrate(ctx, t.Logf); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, `SELECT count(*) FROM schema_migrations`); n != len(files(t)) {
		t.Errorf("recorded %d of %d migrations", n, len(files(t)))
	}
	if ok, err := s.BatteryTableExists(ctx); err != nil || !ok {
		t.Errorf("battery table: %v %v", ok, err)
	}
	// New() looked for these tables before the migrations created them.
	if !s.OpenMeteoExtras() {
		t.Error("Open-Meteo extras still off after migrating")
	}
	logf, logged := recorder()
	if err := s.Migrate(ctx, logf); err != nil || logged() != "" {
		t.Errorf("second run: err=%v log=%q", err, logged())
	}
}

// Production was migrated by hand and has no history: what is there is
// recorded, not run again, and only the new file runs.
func TestMigrate_AdoptsHandMigratedDatabase(t *testing.T) {
	s := newTestDatabase(t)
	ctx := context.Background()
	var old []string
	for _, n := range files(t) {
		if n < "migrations/"+batteryVersion {
			old = append(old, n)
		}
	}
	applyByHand(t, s, old)
	if _, err := s.InsertAnnotation(ctx, time.Now(), "keep me", "Den"); err != nil {
		t.Fatal(err)
	}
	logf, logged := recorder()
	if err := s.Migrate(ctx, logf); err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(logged(), "already in place"); got != len(old) {
		t.Errorf("adopted %d, want %d:\n%s", got, len(old), logged())
	}
	if got := strings.Count(logged(), "applied"); got != 1 || !strings.Contains(logged(), "create_battery_readings") {
		t.Errorf("log:\n%s", logged())
	}
	if n := count(t, s, `SELECT count(*) FROM annotations WHERE room = 'Den'`); n != 1 {
		t.Errorf("annotations = %d", n)
	}
}

// Files a hand-migrated database lacks still run.
func TestMigrate_FillsInMissingOldMigrations(t *testing.T) {
	s := newTestDatabase(t)
	applyByHand(t, s, files(t)[:5])
	if err := s.Migrate(context.Background(), t.Logf); err != nil {
		t.Fatal(err)
	}
	count(t, s, `SELECT count(p03) FROM readings`)
	count(t, s, `SELECT count(*) FROM tempest_events`)
}

func TestMigrate_FailureRollsBackAndStops(t *testing.T) {
	s := newTestDatabase(t)
	ctx := context.Background()
	fsys := fstest.MapFS{
		"migrations/20300101000000_a.sql": {Data: []byte("CREATE TABLE a (x int);")},
		"migrations/20300102000000_b.sql": {Data: []byte("CREATE TABLE b (x int); SELECT nonsense;")},
		"migrations/20300103000000_c.sql": {Data: []byte("CREATE TABLE c (x int);")},
	}
	err := s.migrate(ctx, fsys, t.Logf)
	if err == nil || !strings.Contains(err.Error(), "20300102000000_b.sql") {
		t.Fatalf("err = %v, want one naming the file", err)
	}
	if n := count(t, s, `SELECT count(*) FROM pg_tables WHERE tablename IN ('a','b','c')`); n != 1 {
		t.Errorf("%d tables, want only a", n)
	}
	// Fixed, it resumes where it stopped.
	fsys["migrations/20300102000000_b.sql"].Data = []byte("CREATE TABLE b (x int);")
	if err := s.migrate(ctx, fsys, t.Logf); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, `SELECT count(*) FROM schema_migrations`); n != 3 {
		t.Errorf("recorded %d, want 3", n)
	}
}

func TestMigrate_ConcurrentInstances(t *testing.T) {
	s := newTestDatabase(t)
	logf, logged := recorder()
	errs := make(chan error, 3)
	for range 3 {
		instance, err := New(context.Background(), s.pool.Config().ConnString())
		if err != nil {
			t.Fatal(err)
		}
		defer instance.Close()
		go func() { errs <- instance.Migrate(context.Background(), logf) }()
	}
	for range 3 {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	if got := strings.Count(logged(), "applied"); got != len(files(t)) {
		t.Errorf("%d migrations applied, want each once:\n%s", got, logged())
	}
}

// After a rollback the database may know migrations this build does not.
func TestMigrate_IgnoresNewerHistory(t *testing.T) {
	s := newTestDatabase(t)
	ctx := context.Background()
	if err := s.Migrate(ctx, t.Logf); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(ctx, `INSERT INTO schema_migrations (version, name) VALUES ('20990101000000', 'future')`); err != nil {
		t.Fatal(err)
	}
	if err := s.Migrate(ctx, t.Logf); err != nil {
		t.Error(err)
	}
}

func TestMigrationFiles(t *testing.T) {
	ms, err := loadMigrations(supabase.Migrations)
	if err != nil {
		t.Fatal(err)
	}
	have := map[string]bool{}
	for _, m := range ms {
		have[m.version] = true
	}
	for v := range handApplied {
		if !have[v] {
			t.Errorf("handApplied names %s, which has no file", v)
		}
	}
	for name, fsys := range map[string]fstest.MapFS{
		"duplicate version": {"migrations/20300101000000_a.sql": {}, "migrations/20300101000000_b.sql": {}},
		"bad name":          {"migrations/add_stuff.sql": {}},
		"none":              {},
	} {
		if _, err := loadMigrations(fsys); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
