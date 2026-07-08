# Using this stack with an existing Grafana

If you already run Grafana, you don't need the bundled instance. Point your
existing Grafana at this stack's TimescaleDB and skip the `grafana` service.

## 1. Don't start the bundled Grafana

Bring up only the pieces you need:

```bash
podman compose up -d db minio webhook
```

(Or delete the `grafana` service block from `compose.yaml`.)

## 2. Make TimescaleDB reachable from your Grafana

The `db` service already publishes `5432` on the host (`DB_PORT` in `.env`).

- **Grafana on the same host:** connect to `localhost:5432`.
- **Grafana elsewhere:** expose the DB host/port to it (VPN, reverse proxy, or a
  shared container network), and consider setting a strong `POSTGRES_PASSWORD`
  and enabling TLS. For a read-only dashboard user, create a limited role:

  ```sql
  CREATE ROLE grafana_ro LOGIN PASSWORD 'strong-password';
  GRANT CONNECT ON DATABASE fitness TO grafana_ro;
  GRANT USAGE ON SCHEMA public TO grafana_ro;
  GRANT SELECT ON ALL TABLES IN SCHEMA public TO grafana_ro;
  ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT SELECT ON TABLES TO grafana_ro;
  ```

## 3. Add the datasource in your Grafana

**Connections → Data sources → Add data source → PostgreSQL:**

| Field | Value |
|-------|-------|
| Host | `your-db-host:5432` |
| Database | `fitness` |
| User | `fitness` (or `grafana_ro`) |
| Password | from `.env` |
| TLS/SSL Mode | `disable` (or configure TLS) |
| Version | 16.0 |
| **TimescaleDB** | **enabled** |

## 4. Import the dashboard

Copy the JSON from
[`grafana/provisioning/dashboards/rungap-overview.json`](../grafana/provisioning/dashboards/rungap-overview.json)
and **Dashboards → New → Import** it.

The dashboard references the datasource by UID `rungap-timescaledb`. Either:

- set your new datasource's UID to `rungap-timescaledb` (Data source settings →
  the UID field), **or**
- after import, use the datasource picker on the dashboard to select yours.

## Schema reference

Two tables back every panel:

```sql
-- one row per workout
activities(
  id, fit_sha256, source, sport, sub_sport,
  start_time, end_time, elapsed_s, moving_s, distance_m, calories,
  avg_hr, max_hr, avg_power, max_power, avg_cadence,
  avg_speed_ms, max_speed_ms, ascent_m, descent_m,
  raw_fit_uri, raw_meta_uri, metadata jsonb, received_at
)

-- one row per second (TimescaleDB hypertable on `time`)
samples(
  time, activity_id, lat, lng, altitude_m, distance_m,
  hr, cadence, power, speed_ms, temperature
)
```

Two derived objects support the Training Load dashboard:

```sql
-- seconds spent at each integer heart rate, maintained at ingest
activity_hr_seconds(activity_id, hr, seconds)

-- one row per calendar day: TRIMP, ATL/CTL/TSB, A:C ratio, monotony,
-- strain, injury risk, rest days, easy TRIMP
-- (formulas: docs/algorithms.md)
training_load(hr_max int, hr_rest int, sex text, tz text)
```

Example queries:

```sql
-- weekly distance
SELECT time_bucket('1 week', start_time) AS wk, sum(distance_m)/1000.0 AS km
FROM activities GROUP BY wk ORDER BY wk;

-- one workout's HR/power trace
SELECT time, hr, power FROM samples WHERE activity_id = 42 ORDER BY time;

-- current form
SELECT * FROM training_load(185, 50, 'male', 'Europe/Copenhagen')
ORDER BY day DESC LIMIT 1;
```
