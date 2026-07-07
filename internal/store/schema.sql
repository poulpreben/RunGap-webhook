-- Idempotent schema for the RunGap fitness backend.
-- Executed on service startup; safe to run repeatedly.

CREATE EXTENSION IF NOT EXISTS timescaledb;

-- One row per workout (derived from a FIT Session message).
CREATE TABLE IF NOT EXISTS activities (
    id             BIGSERIAL PRIMARY KEY,
    fit_sha256     TEXT        NOT NULL UNIQUE,     -- dedup key: hash of the raw FIT bytes
    source         TEXT,                            -- e.g. "Zwift", "Apple Health" (from RunGap metadata)
    sport          TEXT,
    sub_sport      TEXT,
    start_time     TIMESTAMPTZ,
    end_time       TIMESTAMPTZ,
    elapsed_s      DOUBLE PRECISION,
    moving_s       DOUBLE PRECISION,
    distance_m     DOUBLE PRECISION,
    calories       INTEGER,
    avg_hr         INTEGER,
    max_hr         INTEGER,
    avg_power      INTEGER,
    max_power      INTEGER,
    avg_cadence    INTEGER,
    avg_speed_ms   DOUBLE PRECISION,
    max_speed_ms   DOUBLE PRECISION,
    ascent_m       INTEGER,
    descent_m      INTEGER,
    raw_fit_uri    TEXT,                            -- where the original FIT was archived
    raw_meta_uri   TEXT,                            -- where the RunGap JSON metadata was archived
    metadata       JSONB,                           -- raw RunGap metadata, verbatim
    received_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS activities_start_time_idx ON activities (start_time DESC);
CREATE INDEX IF NOT EXISTS activities_sport_idx      ON activities (sport);

-- Per-second time-series samples from FIT Record messages.
CREATE TABLE IF NOT EXISTS samples (
    time         TIMESTAMPTZ      NOT NULL,
    activity_id  BIGINT           NOT NULL REFERENCES activities (id) ON DELETE CASCADE,
    lat          DOUBLE PRECISION,
    lng          DOUBLE PRECISION,
    altitude_m   DOUBLE PRECISION,
    distance_m   DOUBLE PRECISION,
    hr           SMALLINT,
    cadence      SMALLINT,
    power        INTEGER,
    speed_ms     DOUBLE PRECISION,
    temperature  SMALLINT,
    PRIMARY KEY (activity_id, time)
);

SELECT create_hypertable('samples', 'time', if_not_exists => TRUE);

CREATE INDEX IF NOT EXISTS samples_activity_time_idx ON samples (activity_id, time DESC);
