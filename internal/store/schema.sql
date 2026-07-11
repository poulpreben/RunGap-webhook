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

-- Seconds spent at each integer heart rate, per activity. Lets training-load
-- queries integrate the full HR profile without rescanning `samples`, while
-- keeping HRmax/HRrest/sex as query-time parameters. Maintained by
-- InsertActivity; backfilled below for rows ingested before it existed.
CREATE TABLE IF NOT EXISTS activity_hr_seconds (
    activity_id  BIGINT           NOT NULL REFERENCES activities (id) ON DELETE CASCADE,
    hr           SMALLINT         NOT NULL,
    seconds      DOUBLE PRECISION NOT NULL,
    PRIMARY KEY (activity_id, hr)
);

WITH missing AS (
    SELECT a.id FROM activities a
    WHERE NOT EXISTS (SELECT 1 FROM activity_hr_seconds h WHERE h.activity_id = a.id)
),
deltas AS (
    -- Per-sample dt, capped at 30 s so recording pauses don't accrue time.
    SELECT s.activity_id, s.hr,
           LEAST(COALESCE(EXTRACT(EPOCH FROM
               s.time - lag(s.time) OVER (PARTITION BY s.activity_id ORDER BY s.time)
           ), 1), 30) AS dt_s
    FROM samples s
    JOIN missing m ON m.id = s.activity_id
    WHERE s.hr IS NOT NULL
)
INSERT INTO activity_hr_seconds (activity_id, hr, seconds)
SELECT activity_id, hr, sum(dt_s)
FROM deltas
GROUP BY activity_id, hr;

-- Watch-recorded segments from FIT Lap messages (auto-laps, manual lap
-- presses, structured-workout intervals). Maintained by InsertActivity; older
-- rows are backfilled at webhook startup by re-parsing the archived FIT files.
CREATE TABLE IF NOT EXISTS activity_laps (
    activity_id  BIGINT           NOT NULL REFERENCES activities (id) ON DELETE CASCADE,
    lap          SMALLINT         NOT NULL,   -- 1-based position within the activity
    start_time   TIMESTAMPTZ,
    elapsed_s    DOUBLE PRECISION,
    moving_s     DOUBLE PRECISION,
    distance_m   DOUBLE PRECISION,
    calories     INTEGER,
    avg_hr       SMALLINT,
    max_hr       SMALLINT,
    avg_power    INTEGER,
    max_power    INTEGER,
    avg_cadence  SMALLINT,
    avg_speed_ms DOUBLE PRECISION,
    max_speed_ms DOUBLE PRECISION,
    ascent_m     INTEGER,
    descent_m    INTEGER,
    trigger      TEXT,                        -- manual | distance | time | session_end | ...
    PRIMARY KEY (activity_id, lap)
);

-- Even splits computed from the sample stream (default: 1 km). Pace uses
-- pause-capped wall-clock deltas, so long GPS gaps don't ruin a split.
-- Each sample lands in the split its cumulative distance falls into; the last
-- split is usually partial, and per-split pace stays correct because both the
-- covered distance and elapsed time come from the same sample deltas.
CREATE OR REPLACE FUNCTION activity_splits(
    aid     bigint,
    split_m double precision DEFAULT 1000
)
RETURNS TABLE (
    split       integer,
    distance_m  double precision,
    seconds     double precision,
    pace_s_km   double precision,
    speed_kmh   double precision,
    avg_hr      double precision,
    avg_power   double precision,
    avg_cadence double precision,
    ascent_m    double precision
)
LANGUAGE sql STABLE AS $fn$
WITH s AS (
    SELECT floor(sm.distance_m / split_m)::int AS bucket,
           sm.hr, sm.power, sm.cadence,
           LEAST(COALESCE(EXTRACT(EPOCH FROM
               sm.time - lag(sm.time) OVER w
           ), 0), 30) AS dt_s,
           sm.distance_m - lag(sm.distance_m) OVER w AS dd_m,
           sm.altitude_m - lag(sm.altitude_m) OVER w AS dalt_m
    FROM samples sm
    WHERE sm.activity_id = aid AND sm.distance_m IS NOT NULL
    WINDOW w AS (ORDER BY sm.time)
)
SELECT bucket + 1,
       sum(dd_m),
       sum(dt_s),
       1000.0 * sum(dt_s) / NULLIF(sum(dd_m), 0),
       3.6 * sum(dd_m) / NULLIF(sum(dt_s), 0),
       avg(hr),
       avg(power),
       avg(cadence),
       sum(GREATEST(dalt_m, 0))
FROM s
GROUP BY bucket
HAVING sum(dd_m) > 0 AND sum(dt_s) > 0
ORDER BY bucket
$fn$;

-- Notify listeners (the optional MQTT exporter) whenever a workout lands.
-- pg_notify delivers at commit, so listeners always see committed data.
CREATE OR REPLACE FUNCTION notify_activity_ingested() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    PERFORM pg_notify('activity_ingested', NEW.id::text);
    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS activities_notify_ingested ON activities;
CREATE TRIGGER activities_notify_ingested
    AFTER INSERT ON activities
    FOR EACH ROW EXECUTE FUNCTION notify_activity_ingested();

-- Daily training-load metrics following the Banister/Coggan model (see
-- docs/algorithms.md for formulas and sources). Returns one
-- row per calendar day (in tz) from the first activity to today; rest days are
-- included with trimp = 0 so the exponential averages decay correctly.
--
-- TRIMP integrates the full HR time series per activity; activities without HR
-- samples fall back to a single avg_hr-based estimate.
CREATE OR REPLACE FUNCTION training_load(
    hr_max  integer,
    hr_rest integer,
    sex     text DEFAULT 'male',
    tz      text DEFAULT 'Europe/Copenhagen'
)
RETURNS TABLE (
    day         date,
    trimp       double precision,
    atl         double precision,   -- fatigue: 7-day EWMA of daily TRIMP
    ctl         double precision,   -- fitness: 42-day EWMA of daily TRIMP
    tsb         double precision,   -- stress balance: ctl - atl
    ac_ratio    double precision,   -- workload ratio: atl / ctl (optimum 0.80-1.30)
    monotony    double precision,   -- avg/(stddev+avg) of last 7 days (>0.67 critical)
    strain      double precision,   -- sum(trimp,7d) * monotony / 0.5
    injury_risk double precision,   -- multiplier vs baseline, fitted Gabbett curve
    rest_days   double precision,   -- zero-load days until tsb reaches 0
    easy_trimp  double precision    -- max TRIMP tomorrow that keeps tsb >= 0
)
LANGUAGE plpgsql STABLE AS $fn$
DECLARE
    fa float8 := CASE WHEN lower(sex) = 'female' THEN 0.86 ELSE 0.64 END;
    fb float8 := CASE WHEN lower(sex) = 'female' THEN 1.67 ELSE 1.92 END;
    r record;
    v_atl float8 := 0;
    v_ctl float8 := 0;
    first boolean := true;
    win float8[] := '{}';         -- trailing <=7 days of TRIMP for monotony/strain
    n int; s1 float8; s2 float8; m float8; sdev float8; v float8;
BEGIN
    FOR r IN
        WITH
        sample_trimp AS (
            SELECT h.activity_id,
                   sum((h.seconds / 60.0)
                       * ((h.hr - hr_rest)::float8 / NULLIF(hr_max - hr_rest, 0))
                       * fa
                       * exp(fb * (h.hr - hr_rest)::float8 / NULLIF(hr_max - hr_rest, 0))
                   ) AS t
            FROM activity_hr_seconds h
            WHERE h.hr > hr_rest
            GROUP BY h.activity_id
        ),
        -- Fallback for activities without HR samples: single avg_hr estimate.
        avg_trimp AS (
            SELECT a.id AS activity_id,
                   (COALESCE(a.moving_s, a.elapsed_s) / 60.0)
                       * ((a.avg_hr - hr_rest)::float8 / NULLIF(hr_max - hr_rest, 0))
                       * fa
                       * exp(fb * (a.avg_hr - hr_rest)::float8 / NULLIF(hr_max - hr_rest, 0))
                   AS t
            FROM activities a
            LEFT JOIN sample_trimp st ON st.activity_id = a.id
            WHERE st.activity_id IS NULL
              AND a.avg_hr > hr_rest
              AND COALESCE(a.moving_s, a.elapsed_s) > 0
        ),
        daily AS (
            SELECT (a.start_time AT TIME ZONE tz)::date AS d, sum(x.t) AS day_trimp
            FROM (SELECT * FROM sample_trimp UNION ALL SELECT * FROM avg_trimp) x
            JOIN activities a ON a.id = x.activity_id
            WHERE a.start_time IS NOT NULL
            GROUP BY 1
        )
        SELECT gs.d::date AS d, COALESCE(dl.day_trimp, 0) AS day_trimp
        FROM generate_series(
            (SELECT min(dl2.d) FROM daily dl2),
            (now() AT TIME ZONE tz)::date,
            interval '1 day'
        ) AS gs(d)
        LEFT JOIN daily dl ON dl.d = gs.d::date
        ORDER BY gs.d
    LOOP
        IF first THEN
            v_atl := r.day_trimp / 7.0;
            v_ctl := r.day_trimp / 42.0;
            first := false;
        ELSE
            v_atl := v_atl + (r.day_trimp - v_atl) / 7.0;
            v_ctl := v_ctl + (r.day_trimp - v_ctl) / 42.0;
        END IF;

        win := array_append(win, r.day_trimp::float8);
        IF array_length(win, 1) > 7 THEN
            win := win[2:];
        END IF;
        n := array_length(win, 1);
        s1 := 0; s2 := 0;
        FOREACH v IN ARRAY win LOOP
            s1 := s1 + v;
            s2 := s2 + v * v;
        END LOOP;
        m  := s1 / n;
        sdev := sqrt(GREATEST(s2 / n - m * m, 0));   -- population stddev

        day      := r.d;
        trimp    := r.day_trimp;
        atl      := v_atl;
        ctl      := v_ctl;
        tsb      := v_ctl - v_atl;
        ac_ratio := CASE WHEN v_ctl > 0 THEN v_atl / v_ctl END;
        monotony := CASE WHEN sdev + m > 0 THEN m / (sdev + m) END;
        strain   := CASE WHEN monotony IS NOT NULL THEN s1 * monotony / 0.5 END;
        injury_risk := CASE WHEN ac_ratio IS NOT NULL
                            THEN 1.995 * ac_ratio ^ 2 - 3.685 * ac_ratio + 2.35 END;
        rest_days := CASE WHEN v_atl > v_ctl AND v_ctl > 0
                          THEN ln(v_atl / v_ctl) / ln((41.0 / 42.0) / (6.0 / 7.0))
                          ELSE 0 END;
        easy_trimp := GREATEST(0,
            (v_ctl * 41.0 / 42.0 - v_atl * 6.0 / 7.0) / (1.0 / 7.0 - 1.0 / 42.0));
        RETURN NEXT;
    END LOOP;
END;
$fn$;

-- Effective VO2max per run (Daniels/Gilbert VDOT estimated from pace vs heart
-- rate; see docs/algorithms.md). One row per running activity with HR data.
-- correction: manual calibration factor; values
-- outside the reasonable 15..90 band are dropped as unrepresentative.
CREATE OR REPLACE FUNCTION effective_vo2max(
    hr_max     integer,
    correction double precision DEFAULT 1.0
)
RETURNS TABLE (
    activity_id bigint,
    start_time  timestamptz,
    distance_km double precision,
    duration_s  double precision,
    vo2max      double precision
)
LANGUAGE sql STABLE AS $fn$
SELECT a.id, a.start_time, a.distance_m / 1000.0,
       COALESCE(a.moving_s, a.elapsed_s),
       vo2.val
FROM activities a
CROSS JOIN LATERAL (
    SELECT (-4.6 + 0.182258 * v.v100 + 0.000104 * v.v100 ^ 2) * correction AS val
    FROM (
        SELECT (60.0 * a.distance_m / COALESCE(a.moving_s, a.elapsed_s))
               / exp(((a.avg_hr::float8 / hr_max) - 1.00466) / 0.68725) AS v100
    ) v
) vo2
WHERE a.sport = 'running'
  AND a.start_time IS NOT NULL
  AND a.avg_hr > 0
  AND a.distance_m >= 1000
  AND COALESCE(a.moving_s, a.elapsed_s) >= 300
  AND vo2.val BETWEEN 15 AND 90
$fn$;

-- Duration-weighted rolling average of effective_vo2max ("current shape").
-- One row per day that has at least one run in the trailing window.
CREATE OR REPLACE FUNCTION vo2max_shape(
    hr_max      integer,
    correction  double precision DEFAULT 1.0,
    window_days integer DEFAULT 30,
    tz          text DEFAULT 'Europe/Copenhagen'
)
RETURNS TABLE (day date, shape double precision)
LANGUAGE sql STABLE AS $fn$
WITH runs AS (
    SELECT (e.start_time AT TIME ZONE tz)::date AS d, e.vo2max AS v, e.duration_s AS w
    FROM effective_vo2max(hr_max, correction) e
)
SELECT dy.day::date, sum(r.v * r.w) / NULLIF(sum(r.w), 0)
FROM generate_series(
    (SELECT min(r2.d) FROM runs r2),
    (now() AT TIME ZONE tz)::date,
    interval '1 day'
) AS dy(day)
JOIN runs r ON r.d > dy.day::date - window_days AND r.d <= dy.day::date
GROUP BY dy.day
ORDER BY dy.day
$fn$;

-- Marathon shape / basic endurance, 0-100 % (see docs/algorithms.md).
-- Weekly volume (67 %) + long runs > 13 km (33 %)
-- against targets derived from the current VO2max shape.
CREATE OR REPLACE FUNCTION marathon_shape(
    hr_max     integer,
    correction double precision DEFAULT 1.0,
    tz         text DEFAULT 'Europe/Copenhagen'
)
RETURNS double precision
LANGUAGE plpgsql STABLE AS $fn$
DECLARE
    vo2 float8;
    target_week float8;
    target_jog  float8;
    week_km  float8;
    jog_pts  float8;
BEGIN
    SELECT s.shape INTO vo2 FROM vo2max_shape(hr_max, correction, 30, tz) s
    ORDER BY s.day DESC LIMIT 1;
    vo2 := GREATEST(COALESCE(vo2, 0), 25.0);      -- floor for sane targets

    target_week := GREATEST(vo2, 10) ^ 1.135;     -- km/week
    target_jog  := ln(vo2 / 4) * 12 - 13;         -- km above the 13 km threshold

    SELECT COALESCE(sum(a.distance_m), 0) / 1000.0 INTO week_km
    FROM activities a
    WHERE a.sport = 'running' AND a.start_time >= now() - interval '182 days';

    SELECT COALESCE(sum(
        (2 - 2.0 / 70 * floor(EXTRACT(EPOCH FROM now() - a.start_time) / 86400))
        * ((a.distance_m / 1000.0 - 13) / target_jog) ^ 2
    ), 0) INTO jog_pts
    FROM activities a
    WHERE a.sport = 'running' AND a.distance_m > 13000
      AND a.start_time >= now() - interval '70 days';

    RETURN LEAST(100, GREATEST(0, round(100 * (
        0.67 * (week_km * 7.0 / 182) / target_week +
        0.33 * jog_pts * 7.0 / 70
    ))));
END;
$fn$;

-- Race-time prediction (Jack Daniels VDOT damped by marathon shape, the
-- default model). Solves VDOT_by_time(d, t) = adjusted_vdot by
-- bisection; monotone in t.
CREATE OR REPLACE FUNCTION race_prognosis(
    hr_max     integer,
    correction double precision DEFAULT 1.0,
    tz         text DEFAULT 'Europe/Copenhagen'
)
RETURNS TABLE (
    distance_km   double precision,
    seconds       double precision,
    adjusted_vdot double precision
)
LANGUAGE plpgsql STABLE AS $fn$
DECLARE
    vdot float8;
    mshape float8;
    d float8;
    lo float8; hi float8; mid float8; f float8;
BEGIN
    SELECT s.shape INTO vdot FROM vo2max_shape(hr_max, correction, 30, tz) s
    ORDER BY s.day DESC LIMIT 1;
    IF vdot IS NULL THEN RETURN; END IF;
    mshape := marathon_shape(hr_max, correction, tz);

    FOREACH d IN ARRAY ARRAY[1, 3, 5, 10, 21.0975, 42.195] LOOP
        adjusted_vdot := vdot * LEAST(1, 0.6 + 0.4 * GREATEST(0, 1 - (d ^ 1.23 - mshape) / 100));
        lo := d * 1000 / 600;   -- minutes at 600 m/min (unreachably fast)
        hi := d * 1000 / 60;    -- minutes at 60 m/min (unreachably slow)
        FOR i IN 1..60 LOOP
            mid := (lo + hi) / 2;
            f := (-4.6 + 0.182258 * (d * 1000 / mid) + 0.000104 * (d * 1000 / mid) ^ 2)
                 / (0.8 + 0.1894393 * exp(-0.012778 * mid) + 0.2989558 * exp(-0.1932605 * mid))
                 - adjusted_vdot;
            IF f > 0 THEN lo := mid; ELSE hi := mid; END IF;
        END LOOP;
        distance_km := d;
        seconds := mid * 60;
        RETURN NEXT;
    END LOOP;
END;
$fn$;

-- Training pace zones from the current VO2max shape (Zintl & Eisenhut bands
-- as % of HRmax). Pace via the Daniels velocity
-- inverse and the log HR<->%vVO2max mapping.
CREATE OR REPLACE FUNCTION training_paces(
    hr_max     integer,
    correction double precision DEFAULT 1.0,
    tz         text DEFAULT 'Europe/Copenhagen'
)
RETURNS TABLE (
    zone       text,
    hr_range   text,
    pace_fast  double precision,   -- s/km at the zone's upper HR bound
    pace_slow  double precision    -- s/km at the zone's lower HR bound
)
LANGUAGE plpgsql STABLE AS $fn$
DECLARE
    vdot float8;
    v100 float8;
    z record;
BEGIN
    SELECT s.shape INTO vdot FROM vo2max_shape(hr_max, correction, 30, tz) s
    ORDER BY s.day DESC LIMIT 1;
    IF vdot IS NULL THEN RETURN; END IF;
    v100 := -876 + sqrt(876 ^ 2 + (4.6 + vdot) / 0.000104);   -- m/min at 100 % vVO2max

    FOR z IN SELECT * FROM (VALUES
        ('REKOM', 0.55, 0.64),
        ('GA1',   0.60, 0.74),
        ('GA1/2', 0.69, 0.80),
        ('GA2',   0.74, 0.86),
        ('WSA',   0.86, 0.98)
    ) AS t(name, lo, hi) LOOP
        zone      := z.name;
        hr_range  := round(z.lo * 100) || '-' || round(z.hi * 100) || '%';
        pace_fast := 60000.0 / (v100 * exp((z.hi - 1.00466) / 0.68725)) ;
        pace_slow := 60000.0 / (v100 * exp((z.lo - 1.00466) / 0.68725)) ;
        RETURN NEXT;
    END LOOP;
END;
$fn$;

-- Best running performances, ranked by Daniels-equivalent race value
-- (VDOT-by-time). Stand-in for flagged race results: we have no
-- race flag, so the fastest training efforts serve as reference results.
CREATE OR REPLACE FUNCTION best_results()
RETURNS TABLE (
    activity_id bigint,
    distance_km double precision,
    seconds     double precision,
    vdot_time   double precision
)
LANGUAGE sql STABLE AS $fn$
SELECT a.id, a.distance_m / 1000.0, COALESCE(a.moving_s, a.elapsed_s),
       (-4.6 + 0.182258 * v.mpm + 0.000104 * v.mpm ^ 2)
       / (0.8 + 0.1894393 * exp(-0.012778 * v.mins) + 0.2989558 * exp(-0.1932605 * v.mins))
FROM activities a
CROSS JOIN LATERAL (
    SELECT a.distance_m / (COALESCE(a.moving_s, a.elapsed_s) / 60.0) AS mpm,
           COALESCE(a.moving_s, a.elapsed_s) / 60.0 AS mins
) v
WHERE a.sport = 'running'
  AND a.distance_m >= 3000
  AND COALESCE(a.moving_s, a.elapsed_s) > 0
  -- sanity: 2:23/km .. 11:06/km rules out GPS glitches
  AND a.distance_m / COALESCE(a.moving_s, a.elapsed_s) BETWEEN 1.5 AND 7.0
ORDER BY 4 DESC
$fn$;

-- Robert Bock (CPP): power law t = K * d^e fitted through the shortest and
-- longest of the top-10 reference results. Returns nothing if the fit is
-- outside Bock's validity bounds.
CREATE OR REPLACE FUNCTION race_prognosis_bock()
RETURNS TABLE (distance_km double precision, seconds double precision)
LANGUAGE plpgsql STABLE AS $fn$
DECLARE
    shortr record; longr record;
    e float8; k float8; d float8;
BEGIN
    SELECT * INTO longr  FROM (SELECT * FROM best_results() LIMIT 10) t
    ORDER BY t.distance_km DESC, t.vdot_time DESC LIMIT 1;
    SELECT * INTO shortr FROM (SELECT * FROM best_results() LIMIT 10) t
    ORDER BY t.distance_km ASC, t.vdot_time DESC LIMIT 1;
    IF longr IS NULL OR shortr IS NULL
       OR longr.distance_km / shortr.distance_km < 1.15 THEN
        RETURN;
    END IF;
    e := ln(longr.seconds / shortr.seconds) / ln(longr.distance_km / shortr.distance_km);
    k := longr.seconds / longr.distance_km ^ e;
    IF k <= 132 OR k >= 1800 OR e <= 1.0 OR e >= 2.0 THEN RETURN; END IF;
    FOREACH d IN ARRAY ARRAY[1, 3, 5, 10, 21.0975, 42.195] LOOP
        distance_km := d;
        seconds := k * d ^ e;
        RETURN NEXT;
    END LOOP;
END;
$fn$;

-- Herbert Steffny: fixed conversion chain between anchor distances, linear
-- pace interpolation in between. Reference = best result, normalized to a
-- 10k-equivalent time.
CREATE OR REPLACE FUNCTION race_prognosis_steffny()
RETURNS TABLE (distance_km double precision, seconds double precision)
LANGUAGE plpgsql STABLE AS $fn$
DECLARE
    ref record;
    t15 float8; t3 float8; t5 float8; t10 float8; thm float8; tm float8; t100 float8;
    ad float8[] := ARRAY[1.5, 3, 5, 10, 21.0975, 42.195, 100];
    at float8[];
    d float8; p1 float8; p2 float8;
BEGIN
    SELECT * INTO ref FROM best_results() LIMIT 1;
    IF ref IS NULL THEN RETURN; END IF;

    IF ref.distance_km <= 4 THEN                          -- via 3000 m
        t3  := ref.seconds * 3.0 / ref.distance_km;
        t5  := (t3 + 20) * 1.666;
        t10 := t5 * 2 + 60;
    ELSIF ref.distance_km <= 7.5 THEN                     -- via 5 km
        t5  := ref.seconds * 5.0 / ref.distance_km;
        t10 := t5 * 2 + 60;
    ELSIF ref.distance_km < 15.55 THEN                    -- treat as 10 km
        t10 := ref.seconds * 10.0 / ref.distance_km;
    ELSIF ref.distance_km < 31.6 THEN                     -- via half marathon
        t10 := ref.seconds * 21.0975 / ref.distance_km / 2.21;
    ELSE                                                  -- via marathon
        t10 := ref.seconds * 42.195 / ref.distance_km / 2.11 / 2.21;
    END IF;

    t5   := (t10 - 60) / 2;
    t3   := t5 / 1.666 - 20;
    t15  := (t3 - 20) / 2;
    thm  := t10 * 2.21;
    tm   := thm * 2.11;
    t100 := tm * 3 - GREATEST(0, 3 * 3600 - tm);
    at   := ARRAY[t15, t3, t5, t10, thm, tm, t100];

    FOREACH d IN ARRAY ARRAY[1, 3, 5, 10, 21.0975, 42.195] LOOP
        IF d <= ad[1] THEN
            seconds := d * at[1] / ad[1];
        ELSE
            FOR i IN 1..6 LOOP
                IF d > ad[i] AND d <= ad[i + 1] THEN
                    p1 := at[i] / ad[i];
                    p2 := at[i + 1] / ad[i + 1];
                    seconds := d * (p1 + (p2 - p1) * (d - ad[i]) / (ad[i + 1] - ad[i]));
                END IF;
            END LOOP;
        END IF;
        distance_km := d;
        RETURN NEXT;
    END LOOP;
END;
$fn$;

-- David Cameron: T2 = T1 * (D2/D1) * f(D1)/f(D2), D in meters.
CREATE OR REPLACE FUNCTION race_prognosis_cameron()
RETURNS TABLE (distance_km double precision, seconds double precision)
LANGUAGE plpgsql STABLE AS $fn$
DECLARE
    ref record; d float8; d1 float8; f1 float8; f2 float8;
BEGIN
    SELECT * INTO ref FROM best_results() LIMIT 1;
    IF ref IS NULL THEN RETURN; END IF;
    d1 := ref.distance_km * 1000;
    f1 := 13.49681 - 0.000030363 * d1 + 835.7114 / (d1 ^ 0.7905);
    FOREACH d IN ARRAY ARRAY[1, 3, 5, 10, 21.0975, 42.195] LOOP
        f2 := 13.49681 - 0.000030363 * (d * 1000) + 835.7114 / ((d * 1000) ^ 0.7905);
        distance_km := d;
        seconds := ref.seconds * (d * 1000 / d1) * (f1 / f2);
        RETURN NEXT;
    END LOOP;
END;
$fn$;

-- All four prognosis models side by side. Daniels reflects current shape;
-- the other three extrapolate from reference results (fastest efforts).
CREATE OR REPLACE FUNCTION race_prognosis_all(
    hr_max     integer,
    correction double precision DEFAULT 1.0,
    tz         text DEFAULT 'Europe/Copenhagen'
)
RETURNS TABLE (
    distance_km double precision,
    daniels     double precision,
    bock        double precision,
    steffny     double precision,
    cameron     double precision
)
LANGUAGE sql STABLE AS $fn$
SELECT dist.d, dan.seconds, b.seconds, s.seconds, c.seconds
FROM unnest(ARRAY[1, 3, 5, 10, 21.0975, 42.195]::float8[]) AS dist(d)
LEFT JOIN race_prognosis(hr_max, correction, tz) dan ON dan.distance_km = dist.d
LEFT JOIN race_prognosis_bock()    b ON b.distance_km = dist.d
LEFT JOIN race_prognosis_steffny() s ON s.distance_km = dist.d
LEFT JOIN race_prognosis_cameron() c ON c.distance_km = dist.d
ORDER BY dist.d
$fn$;

-- Best efforts: fastest contiguous segment per standard distance within each
-- activity (Strava-style), from cumulative sample distance. Maintained by
-- InsertActivity via compute_best_efforts(); backfilled below.
CREATE TABLE IF NOT EXISTS activity_best_efforts (
    activity_id  BIGINT           NOT NULL REFERENCES activities (id) ON DELETE CASCADE,
    distance_m   INTEGER          NOT NULL,   -- 400 .. 42195, see compute_best_efforts
    seconds      DOUBLE PRECISION NOT NULL,
    PRIMARY KEY (activity_id, distance_m)
);

-- Two-pointer scan over one activity's samples; O(n) per target distance.
-- Elapsed wall-clock time is used, so efforts spanning pauses are penalized.
CREATE OR REPLACE FUNCTION compute_best_efforts(aid bigint)
RETURNS void
LANGUAGE plpgsql AS $fn$
DECLARE
    ts float8[];
    ds float8[];
    targets int[] := ARRAY[400, 1000, 1609, 3000, 5000, 10000, 15000, 21097, 42195];
    tgt int;
    n int; j int;
    best float8;
BEGIN
    SELECT array_agg(EXTRACT(EPOCH FROM s.time) ORDER BY s.time),
           array_agg(s.distance_m ORDER BY s.time)
      INTO ts, ds
    FROM samples s
    WHERE s.activity_id = aid AND s.distance_m IS NOT NULL;

    n := COALESCE(array_length(ts, 1), 0);
    IF n < 2 THEN RETURN; END IF;

    FOREACH tgt IN ARRAY targets LOOP
        best := NULL;
        j := 2;
        FOR i IN 1..n LOOP
            IF j <= i THEN j := i + 1; END IF;
            WHILE j <= n AND ds[j] - ds[i] < tgt LOOP
                j := j + 1;
            END LOOP;
            EXIT WHEN j > n;
            IF best IS NULL OR ts[j] - ts[i] < best THEN
                best := ts[j] - ts[i];
            END IF;
        END LOOP;
        IF best IS NOT NULL AND best > 0 THEN
            INSERT INTO activity_best_efforts (activity_id, distance_m, seconds)
            VALUES (aid, tgt, best)
            ON CONFLICT (activity_id, distance_m) DO UPDATE SET seconds = EXCLUDED.seconds;
        END IF;
    END LOOP;
END;
$fn$;

-- Backfill activities ingested before best efforts existed (or before the
-- current target list). Keyed on the smallest target: any activity long
-- enough must have a 400 m row, so adding new distances triggers a recompute.
DO $$
DECLARE a record;
BEGIN
    FOR a IN SELECT act.id FROM activities act
             WHERE act.distance_m >= 400
               AND NOT EXISTS (SELECT 1 FROM activity_best_efforts e
                               WHERE e.activity_id = act.id AND e.distance_m = 400)
    LOOP
        PERFORM compute_best_efforts(a.id);
    END LOOP;
END $$;

-- Runtime-tunable athlete configuration: a single source of truth for the
-- values the MQTT exporter needs and the Grafana dashboards read as template
-- variables. Edited via the webhook's /admin endpoint and, when the MQTT
-- profile is enabled, via writable Home Assistant entities that the exporter
-- syncs back here. One row only; the CHECK pins id = 1 so upserts always
-- target the same row. `seeded` guards one-time seeding from env (see
-- store.SeedSettingsFromEnv): once true, env no longer overwrites edits.
CREATE TABLE IF NOT EXISTS settings (
    id                SMALLINT     PRIMARY KEY DEFAULT 1 CHECK (id = 1),
    hr_max            INTEGER      NOT NULL,
    hr_rest           INTEGER      NOT NULL,
    sex               TEXT         NOT NULL DEFAULT 'male' CHECK (sex IN ('male','female')),
    vo2max_correction DOUBLE PRECISION NOT NULL DEFAULT 1.0 CHECK (vo2max_correction > 0),
    tz                TEXT         NOT NULL DEFAULT 'Europe/Copenhagen',
    height_cm         INTEGER      CHECK (height_cm IS NULL OR height_cm > 0),  -- nullable: context only
    seeded            BOOLEAN      NOT NULL DEFAULT FALSE,
    updated_at        TIMESTAMPTZ  NOT NULL DEFAULT now(),
    CHECK (hr_rest > 0 AND hr_max > 0 AND hr_rest < hr_max)
);

-- Guarantee the config row always exists so the exporter and Grafana never hit
-- an empty table. These are placeholders (seeded = false); real values arrive
-- from env on first webhook run or via /admin / Home Assistant.
INSERT INTO settings (id, hr_max, hr_rest, sex, vo2max_correction, tz)
VALUES (1, 185, 50, 'male', 1.0, 'Europe/Copenhagen')
ON CONFLICT (id) DO NOTHING;

-- Body weight over time. Unlike the static settings above, weight drifts, so it
-- is a dated series rather than a scalar: the latest row is the current weight,
-- and older rows let queries join weight as-of each workout for accurate
-- historical metrics. Fed by MQTT (a smart scale via Home Assistant) or /admin.
CREATE TABLE IF NOT EXISTS weight_log (
    measured_at TIMESTAMPTZ      NOT NULL PRIMARY KEY,
    weight_kg   DOUBLE PRECISION NOT NULL CHECK (weight_kg > 0)
);

-- BMI over time, derived (not stored): each weigh-in against the current height.
-- Always consistent with settings.height_cm; NULL when height is unset. Lets
-- Grafana and the exporter track BMI as weight drifts without a redundant column.
CREATE OR REPLACE VIEW weight_bmi AS
SELECT w.measured_at,
       w.weight_kg,
       s.height_cm,
       CASE WHEN s.height_cm IS NULL OR s.height_cm <= 0 THEN NULL
            ELSE w.weight_kg / power(s.height_cm / 100.0, 2) END AS bmi
FROM weight_log w CROSS JOIN settings s;
