# Configuring RunGap to share to this webhook

RunGap can share activities to a webhook, POSTing the FIT workout data plus JSON
metadata as `multipart/form-data`, signed with an HMAC-SHA256 header.

## 1. Expose your endpoint

The service listens on `:8080` at `/webhook`. RunGap runs on your phone and must
reach it over the internet, so publish it via one of:

- A reverse proxy with HTTPS (Caddy/nginx/Traefik) in front of port `8080`.
- A tunnel (Cloudflare Tunnel, Tailscale Funnel, `ngrok`) for quick testing.

Use **HTTPS** — the delivery contains your workout data and travels the public
internet.

Your endpoint URL will look like: `https://fitness.example.com/webhook`

## 2. Configure the webhook in RunGap

In RunGap:

1. Share/Export settings → add a **Webhook** destination.
2. **URL:** your public endpoint (e.g. `https://fitness.example.com/webhook`).
3. **Passkey:** choose a strong secret. Put the *same* value in this service's
   `RUNGAP_PASSKEY` (`.env`). This is the HMAC-SHA256 signing key.
4. Share a workout to test.

The service replies `204 No Content` on success (RunGap accepts 200/201/202/204).
Duplicate re-sends of the same FIT file return `200` and are ignored (dedup is by
FIT content hash), so retries are safe.

## 3. Verify it arrived

- **Logs:** `podman compose logs -f webhook` — you'll see an `activity ingested`
  line with sport, start time and sample count.
- **Grafana:** http://localhost:3000 → *Fitness* → *RunGap Fitness Overview*.
- **Raw archive:** MinIO console http://localhost:9001 → `rungap-raw` bucket.

## Troubleshooting

| Symptom | Likely cause |
|---------|--------------|
| `401 invalid signature` | `RUNGAP_PASSKEY` doesn't match RunGap's passkey |
| `400 no FIT file in request` | payload shape differs from assumptions — run with `DEBUG=true` and inspect the logged field names |
| `400 cannot parse multipart body` | not `multipart/form-data`, or a malformed boundary |
| nothing in Grafana but logs show ingest | check the dashboard time range covers the workout date |

### First deliveries: turn on DEBUG

Because RunGap's exact multipart field names and metadata schema aren't publicly
documented, run the first few real deliveries with `DEBUG=true` (in `.env`, then
`podman compose up -d webhook`). The logs will show every multipart part's field
name, filename and content-type, and the raw files are archived for inspection.
Share those details and the parser/HMAC handling can be tuned to match exactly.
