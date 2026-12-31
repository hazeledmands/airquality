package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/hazel/airquality/calc"
	"github.com/hazel/airquality/config"
	"github.com/hazel/airquality/logger"
	"github.com/hazel/airquality/metrics"
	"github.com/hazel/airquality/openmeteo"
	"github.com/hazel/airquality/purpleair"
	"github.com/hazel/airquality/sensibo"
	"github.com/hazel/airquality/store"
	"github.com/hazel/airquality/tempest"
	"github.com/hazel/airquality/victron"
)

type options struct {
	configPath string
	interval   time.Duration
	port       int
	verbose    bool
	once       bool
	noMigrate  bool
}

func parseConfig(args []string) options {
	var cfg options
	fs := flag.NewFlagSet("airquality", flag.ExitOnError)

	fs.StringVar(&cfg.configPath, "config", os.Getenv("AIRQUALITY_CONFIG"), "")
	fs.DurationVar(&cfg.interval, "interval", 1*time.Minute, "")
	fs.DurationVar(&cfg.interval, "i", 1*time.Minute, "")
	fs.BoolVar(&cfg.verbose, "verbose", false, "")
	fs.BoolVar(&cfg.verbose, "v", false, "")
	fs.BoolVar(&cfg.once, "once", false, "")
	fs.BoolVar(&cfg.noMigrate, "no-migrate", false, "")
	fs.IntVar(&cfg.port, "port", 50233, "")
	fs.IntVar(&cfg.port, "p", 50233, "")

	fs.Usage = func() { printUsage(fs) }
	fs.Parse(args)
	return cfg
}

func printUsage(_ *flag.FlagSet) {
	fmt.Fprintf(os.Stderr, `Usage: airquality [options]
       airquality tempest-backfill [--from DATE] [--to DATE] [--station ID]
       airquality weather-backfill --from DATE [--to DATE]

Continuously logs air quality sensor data to PostgreSQL.

Options:
      --config path         YAML config file (default $AIRQUALITY_CONFIG)
  -i, --interval duration   capture interval (default 1m)
  -p, --port int            prometheus metrics port (default 50233)
  -v, --verbose             print detailed sensor data on each capture
      --once                capture once and exit
      --no-migrate          don't apply pending schema migrations at startup
  -h, --help                show this help

Environment:
  SENSIBO_API_KEY     Sensibo cloud API key
  PURPLEAIR_HOSTS     comma-separated PurpleAir sensor IPs (overrides config)
  WEATHER_LAT/LON     outdoor weather location (overrides config)
  TEMPEST_TOKEN       WeatherFlow personal access token; enables the Tempest
  TEMPEST_STATION_ID  Tempest station (overrides config; default: the first
                      station with a Tempest)
  TEMPEST_API_URL     override the WeatherFlow REST/WebSocket base URLs
  TEMPEST_WS_URL      (for testing against a stub)
  VICTRON_URL         Victron Bluetooth logger to read battery data from
                      (overrides config)
  DATABASE_URL        PostgreSQL connection string (required)
  AUTH_USER_HEADER    request header a trusted proxy sets to the signed-in
                      user (e.g. X-authentik-username); when set, writes
                      require it. Unset: anyone can edit annotations.

At least one sensor must be configured.
`)
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "tempest-backfill" {
		tempestBackfillMain(os.Args[2:])
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "weather-backfill" {
		weatherBackfillMain(os.Args[2:])
		return
	}
	cfg := parseConfig(os.Args[1:])

	fileCfg, err := config.Load(cfg.configPath)
	if err != nil {
		log.Fatalf("Config: %v", err)
	}
	if cfg.configPath != "" {
		log.Printf("Loaded config from %s (%d sensor overrides)", cfg.configPath, len(fileCfg.Sensors))
	}

	sensiboKey := os.Getenv("SENSIBO_API_KEY")
	purpleairHosts := resolvePurpleAirHosts(os.Getenv("PURPLEAIR_HOSTS"), fileCfg)
	weatherClient := resolveWeatherClient(os.Getenv("WEATHER_LAT"), os.Getenv("WEATHER_LON"), fileCfg)

	tempestToken := os.Getenv("TEMPEST_TOKEN")
	tempestStationID, err := resolveTempestStationID(os.Getenv("TEMPEST_STATION_ID"), fileCfg)
	if err != nil {
		log.Fatal(err)
	}

	victronURL, err := resolveVictronURL(os.Getenv("VICTRON_URL"), fileCfg)
	if err != nil {
		log.Fatal(err)
	}

	if sensiboKey == "" && len(purpleairHosts) == 0 && tempestToken == "" && victronURL == "" {
		log.Fatal("No sensors configured. Set SENSIBO_API_KEY, PURPLEAIR_HOSTS, TEMPEST_TOKEN and/or VICTRON_URL.")
	}

	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		log.Fatal("DATABASE_URL is required.")
	}
	db, err := store.New(context.Background(), dbURL)
	if err != nil {
		log.Fatalf("Failed to connect to database: %v", err)
	}
	defer db.Close()
	log.Printf("Connected to database")

	// Before anything reads the schema or the port opens: a failed migration
	// must not look like a working release.
	if !cfg.noMigrate {
		if err := db.Migrate(context.Background(), log.Printf); err != nil {
			log.Fatalf("Failed to migrate the database: %v", err)
		}
	}

	m := metrics.New()

	// Tempest is optional: without its migration it is disabled, loudly,
	// and everything else keeps running.
	tempestEnabled := tempestStartup(context.Background(), db, tempestToken, m, log.Printf)

	victronEnabled := victronStartup(context.Background(), db, victronURL, m, log.Printf)

	cache, err := newDataCache(context.Background(), db, tempestEnabled, victronEnabled)
	if err != nil {
		log.Fatalf("Failed to backfill cache: %v", err)
	}

	authn := authConfig{header: os.Getenv("AUTH_USER_HEADER")}
	if authn.header == "" {
		log.Printf("AUTH_USER_HEADER unset: anyone can edit annotations")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	var tempestRec *tempestRecorder
	var tempestWS string
	if tempestEnabled {
		tempestWS = tempestURLOverride("TEMPEST_WS_URL", "wss", "ws")
		client := tempest.NewClient(tempestToken)
		if u := tempestURLOverride("TEMPEST_API_URL", "https", "http"); u != "" {
			client.BaseURL = u
		}
		tempestRec = newTempestRecorder(client, db, cache, m, fileCfg, tempestStationID, cfg.verbose)
	}

	var weatherRec *weatherRecorder
	if weatherClient != nil {
		weatherRec = &weatherRecorder{
			api: weatherClient, db: db, cache: cache, m: m, now: time.Now,
			lat: weatherClient.Latitude, lon: weatherClient.Longitude, verbose: cfg.verbose,
		}
	}

	var batteryRec *batteryRecorder
	if victronEnabled {
		batteryRec = newBatteryRecorder(victron.NewClient(victronURL), db, cache, m, fileCfg)
	}

	if cfg.once {
		captureAll(ctx, m, db, cache, fileCfg, sensiboKey, purpleairHosts, cfg.verbose)
		if weatherRec != nil {
			runWeather(ctx, weatherRec, true)
		}
		if tempestRec != nil {
			runTempest(ctx, tempestRec, tempestToken, tempestWS, fileCfg.Tempest, true, cfg.verbose)
		}
		if batteryRec != nil {
			runVictron(ctx, batteryRec, true)
		}
		return
	}

	// Tempest polls on its own cadence (tempest.poll_interval), independent
	// of --interval; rows are deduplicated on (device, timestamp).
	if tempestRec != nil {
		go runTempest(ctx, tempestRec, tempestToken, tempestWS, fileCfg.Tempest, false, cfg.verbose)
	}
	// Open-Meteo, likewise: weather every 15 min, air quality and forecast hourly.
	if weatherRec != nil {
		go runWeather(ctx, weatherRec, false)
	}
	if batteryRec != nil {
		go runVictron(ctx, batteryRec, false)
	}

	go func() {
		addr := fmt.Sprintf(":%d", cfg.port)
		mux := routes(m, cache, fileCfg, authn, db)
		log.Printf("Dashboard at http://0.0.0.0:%d/ (accessible from any machine on the network)", cfg.port)
		log.Printf("Prometheus metrics at http://0.0.0.0:%d/metrics", cfg.port)
		if err := http.ListenAndServe(addr, mux); err != nil {
			log.Fatalf("Metrics server: %v", err)
		}
	}()

	log.Printf("Logging to database every %s (Ctrl+C to stop)", cfg.interval)
	captureAll(ctx, m, db, cache, fileCfg, sensiboKey, purpleairHosts, cfg.verbose)

	ticker := time.NewTicker(cfg.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			captureAll(ctx, m, db, cache, fileCfg, sensiboKey, purpleairHosts, cfg.verbose)
		case <-ctx.Done():
			log.Println("Stopping.")
			return
		}
	}
}

func captureAll(ctx context.Context, m *metrics.Metrics, db *store.Store, cache *dataCache, fileCfg config.Config, sensiboKey string, purpleairHosts []string, verbose bool) {
	now := time.Now()

	if sensiboKey != "" {
		captureSensibo(ctx, m, db, cache, fileCfg, sensiboKey, now, verbose)
		captureACStates(ctx, db, cache, sensiboKey, verbose)
	}
	if len(purpleairHosts) > 0 {
		capturePurpleAir(ctx, m, db, cache, fileCfg, purpleairHosts, now, verbose)
	}
}

func captureSensibo(ctx context.Context, m *metrics.Metrics, db *store.Store, cache *dataCache, fileCfg config.Config, apiKey string, now time.Time, verbose bool) {
	client := sensibo.NewClient(apiKey)
	devices, err := client.GetDevices(ctx)
	if err != nil {
		log.Printf("Sensibo error: %v", err)
		return
	}
	for _, dev := range devices {
		measurements, err := client.GetHistoricalMeasurements(ctx, dev.ID, 1)
		if err != nil {
			log.Printf("Sensibo %s (%s): %v", dev.Room.Name, dev.ID, err)
			continue
		}
		if len(measurements.Temperature) == 0 {
			continue
		}
		latest := measurements.Temperature[len(measurements.Temperature)-1]
		rec := logger.Record{
			Timestamp: now,
			Source:    "sensibo",
			SensorID:  dev.ID,
			Location:  dev.Room.Name,
			TempC:     latest.Value,
		}
		if len(measurements.Humidity) > 0 {
			h := measurements.Humidity[len(measurements.Humidity)-1].Value
			rec.Humidity = h
			rec.DewPointC = calc.DewPoint(latest.Value, h)
		}
		if err := db.InsertReading(context.Background(), rec); err != nil {
			log.Printf("DB write error: %v", err)
		}
		cache.addReading(rec)
		m.Update(rec, fileCfg.Room(rec.Source, rec.SensorID, rec.Location))
		if verbose {
			printVerboseRecord(rec)
		} else {
			log.Printf("  sensibo/%s (%s): %.1f°C, %.1f%%, dew point %.1f°C", dev.ID, dev.Room.Name, rec.TempC, rec.Humidity, rec.DewPointC)
		}
	}
}

func capturePurpleAir(ctx context.Context, m *metrics.Metrics, db *store.Store, cache *dataCache, fileCfg config.Config, hosts []string, now time.Time, verbose bool) {
	client := purpleair.NewClient(hosts)
	for _, host := range hosts {
		reading, err := client.Fetch(ctx, host)
		if err != nil {
			log.Printf("PurpleAir %s: %v", host, err)
			continue
		}
		s := reading.Summary()
		rec := logger.Record{
			Timestamp: now,
			Source:    "purpleair",
			SensorID:  s.SensorID,
			Location:  s.Place,
			TempC:     s.TempC,
			Humidity:  s.Humidity,
			DewPointC: s.DewPointC,
			Pressure:  s.Pressure,
			PM1:       s.PM1,
			PM25:      s.PM25,
			PM10:      s.PM10,
			AQI:       s.AQI,
			VOC:       s.Gas680,
			P03:       s.P03,
			P05:       s.P05,
			P10:       s.P10,
			P25:       s.P25,
			P50:       s.P50,
			P100:      s.P100,
		}
		if err := db.InsertReading(context.Background(), rec); err != nil {
			log.Printf("DB write error: %v", err)
		}
		cache.addReading(rec)
		m.Update(rec, fileCfg.Room(rec.Source, rec.SensorID, rec.Location))
		if verbose {
			printVerboseRecord(rec)
		} else {
			log.Printf("  purpleair/%s (%s): %.1f°C, %.1f%%, dew point %.1f°C, PM2.5=%.1f", s.SensorID, s.Place, s.TempC, s.Humidity, s.DewPointC, s.PM25)
		}
	}
}

func captureACStates(ctx context.Context, db *store.Store, cache *dataCache, apiKey string, verbose bool) {
	client := sensibo.NewClient(apiKey)
	devices, err := client.GetDevices(ctx)
	if err != nil {
		log.Printf("Sensibo error (AC states): %v", err)
		return
	}
	for _, dev := range devices {
		states, err := client.GetACStates(ctx, dev.ID, 20)
		if err != nil {
			log.Printf("Sensibo AC states %s (%s): %v", dev.Room.Name, dev.ID, err)
			continue
		}
		for _, sc := range states {
			rec := logger.ACStateRecord{
				Timestamp:         sc.Time.Time,
				DeviceID:          dev.ID,
				RoomName:          dev.Room.Name,
				On:                sc.ACState.On,
				Mode:              sc.ACState.Mode,
				TargetTemp:        sc.ACState.TargetTemperature,
				TempUnit:          sc.ACState.TemperatureUnit,
				FanLevel:          sc.ACState.FanLevel,
				Swing:             sc.ACState.Swing,
				HorizontalSwing:   sc.ACState.HorizontalSwing,
				ChangedProperties: strings.Join(sc.ChangedProperties, ";"),
				Reason:            sc.Reason,
				SensiboID:         sc.ID,
			}
			if err := db.InsertACState(context.Background(), rec); err != nil {
				log.Printf("DB AC state write error: %v", err)
			}
			cache.addACState(rec)
			if verbose {
				log.Printf("  AC state: %s (%s) on=%v mode=%s temp=%d%s fan=%s reason=%s [%s]",
					dev.Room.Name, dev.ID, sc.ACState.On, sc.ACState.Mode,
					sc.ACState.TargetTemperature, sc.ACState.TemperatureUnit,
					sc.ACState.FanLevel, sc.Reason,
					strings.Join(sc.ChangedProperties, ","))
			}
		}
	}
}

func printVerboseRecord(rec logger.Record) {
	f := calc.CtoF
	fmt.Printf("  %s/%s (%s)\n", rec.Source, rec.SensorID, rec.Location)
	fmt.Printf("    Temperature: %.1f°C / %.1f°F\n", rec.TempC, f(rec.TempC))
	fmt.Printf("    Humidity:    %.1f%%\n", rec.Humidity)
	fmt.Printf("    Dew Point:   %.1f°C / %.1f°F\n", rec.DewPointC, f(rec.DewPointC))
	if rec.Pressure != 0 {
		fmt.Printf("    Pressure:    %.1f mbar\n", rec.Pressure)
	}
	if rec.VOC != 0 {
		fmt.Printf("    VOC (gas):   %.1f kOhm\n", rec.VOC)
	}
	if rec.PM1 != 0 || rec.PM25 != 0 || rec.PM10 != 0 {
		fmt.Printf("    PM1.0:       %.1f µg/m³\n", rec.PM1)
		fmt.Printf("    PM2.5:       %.1f µg/m³\n", rec.PM25)
		fmt.Printf("    PM10:        %.1f µg/m³\n", rec.PM10)
		fmt.Printf("    AQI:         %.0f\n", rec.AQI)
		fmt.Printf("    ≥0.3µm:      %.1f /dL\n", rec.P03)
		fmt.Printf("    ≥0.5µm:      %.1f /dL\n", rec.P05)
		fmt.Printf("    ≥1.0µm:      %.1f /dL\n", rec.P10)
		fmt.Printf("    ≥2.5µm:      %.1f /dL\n", rec.P25)
		fmt.Printf("    ≥5.0µm:      %.1f /dL\n", rec.P50)
		fmt.Printf("    ≥10µm:       %.1f /dL\n", rec.P100)
	}
}

func parseWeatherClient(latStr, lonStr string) *openmeteo.Client {
	if latStr == "" || lonStr == "" {
		return nil
	}
	var lat, lon float64
	if _, err := fmt.Sscanf(latStr, "%f", &lat); err != nil {
		log.Printf("Invalid WEATHER_LAT %q: %v", latStr, err)
		return nil
	}
	if _, err := fmt.Sscanf(lonStr, "%f", &lon); err != nil {
		log.Printf("Invalid WEATHER_LON %q: %v", lonStr, err)
		return nil
	}
	return openmeteo.NewClient(lat, lon)
}

func parsePurpleAirHosts(hostsStr string) []string {
	var hosts []string
	for _, h := range strings.Split(hostsStr, ",") {
		h = strings.TrimSpace(h)
		if h != "" {
			hosts = append(hosts, h)
		}
	}
	return hosts
}

// resolvePurpleAirHosts prefers PURPLEAIR_HOSTS, falling back to the config file.
func resolvePurpleAirHosts(env string, file config.Config) []string {
	if hosts := parsePurpleAirHosts(env); len(hosts) > 0 {
		return hosts
	}
	return file.PurpleAir.Hosts
}

// resolveWeatherClient prefers WEATHER_LAT/WEATHER_LON, falling back to the
// config file.
func resolveWeatherClient(latEnv, lonEnv string, file config.Config) *openmeteo.Client {
	if latEnv != "" && lonEnv != "" {
		return parseWeatherClient(latEnv, lonEnv)
	}
	if file.Weather.Lat != nil && file.Weather.Lon != nil {
		return openmeteo.NewClient(*file.Weather.Lat, *file.Weather.Lon)
	}
	return nil
}

// routes is the HTTP surface. The dashboard page and its data are gzipped
// (nothing in front of the app compresses); /metrics compresses itself.
func routes(m *metrics.Metrics, cache *dataCache, fileCfg config.Config, authn authConfig, db *store.Store) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/metrics", m.Handler())
	mux.Handle("/api/data", withGzip(dataHandler(cache, fileCfg)))
	mux.HandleFunc("GET /api/me", authn.meHandler())
	mux.HandleFunc("GET /login", loginHandler())
	mux.HandleFunc("POST /api/annotations", authn.requireUser(annotationsWriteHandler(db, cache)))
	mux.HandleFunc("DELETE /api/annotations/{id}", authn.requireUser(annotationsDeleteHandler(db, cache)))
	mux.Handle("/", withGzip(roomsHandler()))
	return mux
}
