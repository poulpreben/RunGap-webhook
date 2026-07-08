// Command rungap-mqtt-exporter is the optional Home Assistant integration: it
// reads the latest training metrics from TimescaleDB (the same SQL functions
// the Grafana dashboards call) and publishes them to an MQTT broker with Home
// Assistant discovery, so all sensors appear automatically as one "RunGap"
// device. It republishes hourly and immediately after each webhook ingest
// (signalled by the activities NOTIFY trigger); the webhook service itself
// has no MQTT dependency.
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/poulpreben/rungap-webhook/internal/config"
	"github.com/poulpreben/rungap-webhook/internal/mqtt"
	"github.com/poulpreben/rungap-webhook/internal/store"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	if err := run(log); err != nil {
		log.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	cfg, err := config.LoadExporter()
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Retry briefly so we tolerate the DB starting alongside us. The webhook
	// service owns the schema; we only read (and LISTEN).
	db, err := connectDB(ctx, cfg.DatabaseURL, log)
	if err != nil {
		return err
	}
	defer db.Close()
	log.Info("database ready")

	exp := mqtt.New(mqtt.Options{
		BrokerURL:       cfg.BrokerURL,
		Username:        cfg.Username,
		Password:        cfg.Password,
		ClientID:        cfg.ClientID,
		TLSInsecure:     cfg.TLSInsecure,
		TopicPrefix:     cfg.TopicPrefix,
		DiscoveryPrefix: cfg.DiscoveryPrefix,
		Interval:        cfg.PublishInterval,
		Params: store.AthleteParams{
			HRMax:      cfg.HRMax,
			HRRest:     cfg.HRRest,
			Sex:        cfg.Sex,
			Correction: cfg.Correction,
			TZ:         cfg.TZ,
		},
	}, db, log)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		db.ListenActivityIngested(ctx, log, exp.Trigger)
	}()

	log.Info("mqtt exporter starting",
		"broker", cfg.BrokerURL, "topic_prefix", cfg.TopicPrefix,
		"discovery_prefix", cfg.DiscoveryPrefix, "interval", cfg.PublishInterval.String())
	err = exp.Run(ctx)
	wg.Wait()
	return err
}

func connectDB(ctx context.Context, databaseURL string, log *slog.Logger) (*store.Store, error) {
	var lastErr error
	for attempt := 1; attempt <= 10; attempt++ {
		db, err := store.New(ctx, databaseURL)
		if err == nil {
			return db, nil
		}
		lastErr = err
		log.Warn("database not ready, retrying", "attempt", attempt, "err", err)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return nil, lastErr
}
