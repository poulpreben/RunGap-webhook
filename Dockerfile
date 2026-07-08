# syntax=docker/dockerfile:1

# ---- build stage ----
FROM golang:1.25-alpine AS build
WORKDIR /src

# Cache module downloads.
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" \
    -o /out/rungap-webhook ./cmd/rungap-webhook \
 && CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" \
    -o /out/rungap-mqtt-exporter ./cmd/rungap-mqtt-exporter

# ---- runtime: optional MQTT / Home Assistant exporter ----
FROM gcr.io/distroless/static-debian12:nonroot AS mqtt-exporter
COPY --from=build /out/rungap-mqtt-exporter /rungap-mqtt-exporter
USER nonroot:nonroot
ENTRYPOINT ["/rungap-mqtt-exporter"]

# ---- runtime: webhook (default/last stage, so a bare `build: .` still gets it) ----
FROM gcr.io/distroless/static-debian12:nonroot AS webhook
COPY --from=build /out/rungap-webhook /rungap-webhook
EXPOSE 8080
USER nonroot:nonroot
ENTRYPOINT ["/rungap-webhook"]
