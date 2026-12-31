-- Battery monitor readings, one row per device per minute, summarised from
-- the 5-second samples the Victron Bluetooth logger (vlog) keeps. NULL means
-- the monitor did not report the value, never zero. Current and power are
-- positive while charging.
CREATE TABLE IF NOT EXISTS battery_readings (
    device        text             NOT NULL,  -- the logger's name for the monitor
    timestamp     timestamptz      NOT NULL,  -- start of the minute
    voltage_v     double precision,           -- mean
    current_a     double precision,           -- mean
    current_min_a double precision,
    current_max_a double precision,
    power_w       double precision,           -- mean
    power_min_w   double precision,
    power_max_w   double precision,
    soc_percent   double precision,           -- last sample in the minute
    consumed_ah   double precision,           -- last sample; negative, zero when full
    temp_c        double precision,           -- auxiliary input, one of these three at most
    starter_v     double precision,
    midpoint_v    double precision,
    -- The key is the dedup rule: catching up may fetch a minute twice.
    PRIMARY KEY (device, timestamp)
);

CREATE INDEX IF NOT EXISTS battery_readings_timestamp_idx
    ON battery_readings (timestamp DESC);
