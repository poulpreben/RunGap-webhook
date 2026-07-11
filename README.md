# RunGap Webhook — personal fitness backend

A small Go service that receives [RunGap](https://www.rungap.com/) **"Share to
Webhook"** deliveries, verifies their HMAC signature, archives the raw payload,
parses the FIT file, and stores the workout summary plus per-second samples in
**TimescaleDB** for **Grafana**.

Ingests everything RunGap can export — Zwift rides, Apple Health workouts, and
anything else — into one queryable place.

```
 RunGap ──POST multipart/form-data──▶  webhook (Go)
   (FIT + JSON, HMAC-SHA256)              │
                                          ├─▶ disk / S3      (raw FIT + JSON, kept verbatim)
                                          └─▶ TimescaleDB    (activities + samples)
                                                   │
                                              Grafana  ◀── dashboards
```

## What it does with the data

Each delivery carries two things:

- **A FIT file** — the rich payload: a *session summary* (sport, duration,
  distance, avg/max HR, power, cadence, calories, ascent) plus a stream of
  *record* messages (one per second) with timestamp, GPS, altitude, HR, power,
  cadence, speed and temperature.
- **JSON metadata** — RunGap's own view of the activity.

The service splits that into two tiers and stores both:

| Tier | Table | Grain |
|------|-------|-------|
| Summary | `activities` | one row per workout |
| Time series | `samples` (TimescaleDB hypertable) | one row per second |

The **raw FIT and JSON are always archived first** (to `./data/raw` or S3)
before parsing, so you can re-derive everything later as the parser improves —
nothing is lost even if a file fails to parse.

Two derived tables are maintained at ingest: `activity_hr_seconds` (seconds at
each integer heart rate, powering fast training-load queries) and
`activity_best_efforts` (fastest 5k/10k/15k/half/full segment per workout).

### Dashboards

Grafana comes pre-provisioned (folder *Fitness*) with three dashboards:

- **RunGap Fitness Overview** — volume by sport, recent activities, and a
  per-workout drill-down: summary stats, GPS route colored by heart rate, and
  HR/power/cadence traces.
- **RunGap Training Load** — daily TRIMP, fitness/fatigue/form (CTL/ATL/TSB),
  acute:chronic workload ratio, monotony and strain.
- **RunGap Shape & Prognosis** — effective VO2max trend, marathon shape, race
  predictions from four models, training pace zones, and personal bests linked
  to the underlying workouts.

The formulas behind the derived metrics are documented in
**[docs/algorithms.md](docs/algorithms.md)**. Set your max/resting HR in each
dashboard's variable boxes for accurate numbers.

### Home Assistant (optional MQTT exporter)

An optional companion container publishes the latest metrics to an MQTT broker
using **Home Assistant MQTT discovery** — no HA configuration needed; a
"RunGap" device with all sensors appears automatically under *Settings →
Devices & Services → MQTT* (your HA just needs the MQTT integration pointed at
the same broker).

Exported sensors: fitness/fatigue/form (CTL/ATL/TSB), acute:chronic ratio,
injury risk, rest days, VO2max shape, marathon shape, predicted 5k/10k/half/
marathon times, last activity (sport, distance, duration, pace, HR, time),
7-day totals — plus, per sport, *last workout time*, *days since*, and *last
distance*, so you can build "it's been a while since your last run/ride"
nudges with a plain numeric condition.

It republishes hourly (fitness/fatigue decay daily even without workouts) and
immediately after each ingest, signalled by a Postgres `LISTEN/NOTIFY` trigger
— the webhook service itself has no MQTT dependency. Enable it with:

```bash
# in .env: MQTT_BROKER_URL, MQTT_USERNAME/MQTT_PASSWORD (see .env.example).
# Athlete parameters come from the settings table (edit at /admin or, once this
# is running, from the writable entities on the Home Assistant "RunGap" device).
docker compose --profile mqtt up -d
```

## Quick start (isolated stack)

Prerequisites: **Podman** (preferred) or Docker.

```bash
cp .env.example .env
# edit .env: set RUNGAP_PASSKEY to the passkey you'll configure in RunGap

podman compose up -d      # or: podman-compose up -d  /  docker compose up -d
```

That brings up three services, with all state in plain host directories under
`./data/` (git-ignored):

| Service | URL | Purpose |
|---------|-----|---------|
| webhook | http://localhost:8080/webhook | RunGap delivery endpoint (public) |
| admin | http://localhost:8081/admin | settings endpoint (separate port; keep private) |
| Grafana | http://localhost:3000 | dashboards (admin/admin by default) |
| TimescaleDB | localhost:5432 | database |

All ports bind to `127.0.0.1` by default (`BIND_ADDR`). The webhook and admin run
on **separate ports** so the public port can be exposed through a tunnel while
`/admin` stays on a private network only — see
**[Exposing the service](#exposing-the-service)**.

Raw deliveries are archived to `./data/raw` by default. To archive to an
S3-compatible bucket instead, set `STORAGE_BACKEND=s3` and the `S3_*` variables
(remote bucket, no extra containers) — or use `compose-s3.yaml`, which bundles
a local MinIO.

Then point RunGap at your endpoint — see **[docs/rungap-setup.md](docs/rungap-setup.md)**.

> Already run Grafana elsewhere? See
> **[docs/existing-grafana.md](docs/existing-grafana.md)** to point your existing
> instance at this stack's TimescaleDB instead of using the bundled Grafana.

## Exposing the service

Only `/webhook` needs to face the internet (RunGap posts to it from your phone);
everything else — `/admin`, Grafana, the database — should stay private. Because
the webhook and admin run on **separate ports**, this is enforced by *which port
you expose where*, with no path-based proxy in front:

- **Public — webhook only.** Point your tunnel/reverse proxy at the webhook port
  (`127.0.0.1:8080`). With a Cloudflare Tunnel, set the Public Hostname's service
  to `http://localhost:8080`; RunGap then posts to
  `https://your-host.example.com/webhook`. The admin endpoint isn't on this port,
  so it can't be reached this way even by guessing the path.
- **Private — admin + Grafana.** Expose the admin port (`127.0.0.1:8081`) and
  Grafana (`127.0.0.1:3000`) on a private network only. With Tailscale:

  ```bash
  tailscale serve --bg --https=443  http://127.0.0.1:3000   # Grafana
  tailscale serve --bg --https=8443 http://127.0.0.1:8081   # /admin
  ```

  Use `tailscale serve` (tailnet-only), **not** `tailscale funnel` (public).

`BIND_ADDR` defaults to `127.0.0.1`, so nothing is published beyond loopback
until you deliberately proxy it. Keep `ADMIN_TOKEN` set regardless — it protects
`/admin` even from inside the private network.

## Configuration

All configuration is via environment variables (see `.env.example`):

| Variable | Default | Notes |
|----------|---------|-------|
| `RUNGAP_PASSKEY` | — | **required**; HMAC-SHA256 key, matches RunGap |
| `HMAC_REQUIRE` | `true` | set `false` only for local testing without a passkey |
| `HMAC_HEADER` | `X-RunGap-HMAC-SHA256` | signature header name |
| `WEBHOOK_PATH` | `/webhook` | delivery path |
| `ADMIN_TOKEN` | — | enables the `/admin` settings endpoint; disabled when unset |
| `ADMIN_PATH` | `/admin` | settings endpoint path |
| `ADMIN_LISTEN_ADDR` | `:8081` | separate listener for `/admin`, kept off the public webhook port |
| `BIND_ADDR` | `127.0.0.1` | host interface the published ports bind to (`0.0.0.0` for LAN) |
| `DATABASE_URL` | — | Postgres/TimescaleDB DSN |
| `STORAGE_BACKEND` | `disk` | `disk` or `s3` (remote bucket or MinIO via compose-s3.yaml) |
| `STORAGE_DIR` | `/data/raw` | used when `STORAGE_BACKEND=disk` |
| `S3_ENDPOINT` / `S3_REGION` / `S3_BUCKET` / `S3_ACCESS_KEY` / `S3_SECRET_KEY` / `S3_USE_SSL` | — | object storage, used when `STORAGE_BACKEND=s3` |
| `DEBUG` | `false` | log request headers + multipart field names |

The **athlete parameters** are no longer configured directly — they live in the
database and are edited at runtime (see [Athlete settings](#athlete-settings-admin--home-assistant)).
The `ATHLETE_*` / `VO2MAX_CORRECTION` env vars only **seed** them on the
webhook's first run:

| Variable | Default | Notes |
|----------|---------|-------|
| `ATHLETE_HR_MAX` / `ATHLETE_HR_REST` | — | seed HR max/rest on first run |
| `ATHLETE_SEX` | `male` | TRIMP weighting |
| `VO2MAX_CORRECTION` | `1.0` | VO2max calibration factor |
| `ATHLETE_TZ` | `Europe/Copenhagen` | day boundaries for daily metrics |
| `ATHLETE_HEIGHT_CM` | — | optional; height for BMI |

The MQTT exporter (`--profile mqtt`) has its own variables (broker connection
only — it reads the athlete parameters from the database):

| Variable | Default | Notes |
|----------|---------|-------|
| `MQTT_BROKER_URL` | — | **required**; `tcp://host:1883`, or `ssl://host:8883` for TLS |
| `MQTT_USERNAME` / `MQTT_PASSWORD` | — | broker authentication |
| `MQTT_TLS_INSECURE` | `false` | skip cert verification (self-signed TLS brokers) |
| `MQTT_CLIENT_ID` | `rungap-mqtt-exporter` | |
| `MQTT_TOPIC_PREFIX` | `rungap` | state/availability topics live under this |
| `MQTT_DISCOVERY_PREFIX` | `homeassistant` | must match HA's discovery prefix |
| `MQTT_PUBLISH_INTERVAL` | `1h` | periodic republish interval |

### Athlete settings (/admin & Home Assistant)

HR max/rest, sex, VO2max correction, timezone and height are **runtime
settings** stored in the `settings` table — a single source of truth read by the
Grafana dashboards (as auto-populated template variables) and the MQTT exporter.
Edit them two ways:

- **`/admin`** (always available when `ADMIN_TOKEN` is set): served on its own
  port (`:8081` by default, separate from the public webhook) — open
  `http://localhost:8081/admin` in a browser for a form (HTTP Basic — any
  username, the token as password), or use the JSON API:

  ```bash
  # read
  curl -H "Authorization: Bearer $ADMIN_TOKEN" localhost:8081/admin?format=json
  # write
  curl -X PUT -H "Authorization: Bearer $ADMIN_TOKEN" -H 'Content-Type: application/json' \
       -d '{"hr_max":190,"hr_rest":48,"sex":"male","vo2max_correction":1.0,"tz":"Europe/Copenhagen","height_cm":180,"weight_kg":72.5}' \
       localhost:8081/admin
  ```

- **Home Assistant** (when the `mqtt` profile is enabled): the exporter publishes
  the settings as writable entities on the "RunGap" device (number/select/text),
  so you can edit them from the HA UI; changes are validated and written back to
  the database, and picked up on the exporter's next publish.

**Weight** is a time series, not a single value (so BMI and future
weight-based metrics stay accurate as it drifts): record readings via the
`/admin` form, the JSON `weight_kg` field, or the Home Assistant **Weight**
number entity (point a smart-scale automation at it). BMI is derived from the
latest weight and current height, and surfaced in Grafana and as an HA sensor.

### A note on the HMAC signature

RunGap does not publish the exact wire encoding of the signature. This service
computes `HMAC-SHA256(rawRequestBody, passkey)` and compares it — in constant
time — against the `X-RunGap-HMAC-SHA256` header, accepting **hex or base64**
(with or without a `sha256=` prefix). That covers the common conventions. Once
real deliveries confirm the exact format we can tighten it. Run with `DEBUG=true`
for the first few deliveries to log exactly what RunGap sends.

## Inspecting real deliveries

The FIT/JSON field names and metadata schema here are based on reasonable
assumptions. To tune the parser against real data:

1. Set `DEBUG=true` and restart the `webhook` service.
2. Share a workout from RunGap.
3. The logs show every multipart field name, filename, content-type, and which
   part looked like FIT vs JSON.
4. The raw FIT + JSON land in `./data/raw` (or the S3 bucket) — inspect them
   directly.

## Development

```bash
go test ./...          # unit tests incl. a FIT encode→parse round-trip
go build ./...
go run ./cmd/rungap-webhook   # needs DATABASE_URL etc. in the environment
```

Layout:

```
cmd/rungap-webhook        entrypoint + wiring
cmd/rungap-mqtt-exporter  optional Home Assistant MQTT exporter
internal/config           env configuration
internal/webhook          HTTP handler, HMAC verification, multipart parsing
internal/fitparse         FIT decode -> domain structs
internal/storage          raw archive (disk + S3/MinIO)
internal/store            TimescaleDB schema + ingestion + metric functions
internal/mqtt             HA discovery payloads + MQTT publishing
grafana/                  datasource + dashboard provisioning
```

FIT decoding uses [`muktihari/fit`](https://github.com/muktihari/fit).
