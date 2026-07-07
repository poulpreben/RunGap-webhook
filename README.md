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
                                          ├─▶ MinIO / disk   (raw FIT + JSON, kept verbatim)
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

The **raw FIT and JSON are always archived first** (to MinIO or disk) before
parsing, so you can re-derive everything later as the parser improves — nothing
is lost even if a file fails to parse.

### Where this goes next (dashboard ideas)

The schema is built to support:

- **Training load** — weekly/monthly volume by sport (starter dashboard
  included), and a CTL/ATL/TSB "fitness/fatigue/form" chart once you settle on a
  TSS definition.
- **Per-workout drill-down** — HR, power, cadence, speed traces on one axis.
- **HR & power zone distributions**, power curve / best efforts.
- **GPS track** on a Grafana Geomap panel (lat/lng are stored per sample).

## Quick start (isolated stack)

Prerequisites: **Podman** (preferred) or Docker.

```bash
cp .env.example .env
# edit .env: set RUNGAP_PASSKEY to the passkey you'll configure in RunGap

podman compose up -d      # or: podman-compose up -d  /  docker compose up -d
```

That brings up four services:

| Service | URL | Purpose |
|---------|-----|---------|
| webhook | http://localhost:8080/webhook | RunGap delivery endpoint |
| Grafana | http://localhost:3000 | dashboards (admin/admin by default) |
| MinIO console | http://localhost:9001 | browse the raw FIT/JSON archive |
| TimescaleDB | localhost:5432 | database |

Grafana comes pre-provisioned with the TimescaleDB datasource and a **RunGap
Fitness Overview** dashboard (folder *Fitness*).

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
| `STORAGE_BACKEND` | `s3` | `s3` (MinIO/S3) or `disk` |
| `STORAGE_DIR` | `/data/raw` | used when `STORAGE_BACKEND=disk` |
| `S3_ENDPOINT` / `S3_BUCKET` / `S3_ACCESS_KEY` / `S3_SECRET_KEY` / `S3_USE_SSL` | — | object storage |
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
4. The raw FIT + JSON land in MinIO (`rungap-raw` bucket) / the `raw-data`
   volume — download and inspect them directly.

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
internal/store       TimescaleDB schema + ingestion
grafana/             datasource + dashboard provisioning
```

FIT decoding uses [`muktihari/fit`](https://github.com/muktihari/fit).
