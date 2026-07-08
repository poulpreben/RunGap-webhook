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
| webhook | http://localhost:8080/webhook | RunGap delivery endpoint |
| Grafana | http://localhost:3000 | dashboards (admin/admin by default) |
| TimescaleDB | localhost:5432 | database |

Raw deliveries are archived to `./data/raw` by default. To archive to an
S3-compatible bucket instead, set `STORAGE_BACKEND=s3` and the `S3_*` variables
(remote bucket, no extra containers) — or use `compose-s3.yaml`, which bundles
a local MinIO.

Then point RunGap at your endpoint — see **[docs/rungap-setup.md](docs/rungap-setup.md)**.

> Already run Grafana elsewhere? See
> **[docs/existing-grafana.md](docs/existing-grafana.md)** to point your existing
> instance at this stack's TimescaleDB instead of using the bundled Grafana.

## Configuration

All configuration is via environment variables (see `.env.example`):

| Variable | Default | Notes |
|----------|---------|-------|
| `RUNGAP_PASSKEY` | — | **required**; HMAC-SHA256 key, matches RunGap |
| `HMAC_REQUIRE` | `true` | set `false` only for local testing without a passkey |
| `HMAC_HEADER` | `X-RunGap-HMAC-SHA256` | signature header name |
| `WEBHOOK_PATH` | `/webhook` | delivery path |
| `DATABASE_URL` | — | Postgres/TimescaleDB DSN |
| `STORAGE_BACKEND` | `disk` | `disk` or `s3` (remote bucket or MinIO via compose-s3.yaml) |
| `STORAGE_DIR` | `/data/raw` | used when `STORAGE_BACKEND=disk` |
| `S3_ENDPOINT` / `S3_REGION` / `S3_BUCKET` / `S3_ACCESS_KEY` / `S3_SECRET_KEY` / `S3_USE_SSL` | — | object storage, used when `STORAGE_BACKEND=s3` |
| `DEBUG` | `false` | log request headers + multipart field names |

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
cmd/rungap-webhook   entrypoint + wiring
internal/config      env configuration
internal/webhook     HTTP handler, HMAC verification, multipart parsing
internal/fitparse    FIT decode -> domain structs
internal/storage     raw archive (disk + S3/MinIO)
internal/store       TimescaleDB schema + ingestion + metric functions
grafana/             datasource + dashboard provisioning
```

FIT decoding uses [`muktihari/fit`](https://github.com/muktihari/fit).
