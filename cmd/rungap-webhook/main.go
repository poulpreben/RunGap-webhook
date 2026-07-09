// Command rungap-webhook receives RunGap "Share to Webhook" deliveries
// (multipart/form-data: a FIT file plus JSON metadata, authenticated with an
// HMAC-SHA256 header), archives the raw payload, parses the FIT file, and stores
// the summary and per-second samples in TimescaleDB for Grafana.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/poulpreben/rungap-webhook/internal/config"
	"github.com/poulpreben/rungap-webhook/internal/storage"
	"github.com/poulpreben/rungap-webhook/internal/store"
	"github.com/poulpreben/rungap-webhook/internal/webhook"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	if err := run(log); err != nil {
		log.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Storage backend (retry so we tolerate MinIO starting alongside us).
	st, err := newStorageWithRetry(ctx, cfg, log)
	if err != nil {
		return err
	}
	log.Info("storage ready", "backend", cfg.StorageBackend)

	// Database (retry briefly so we tolerate the DB starting alongside us).
	db, err := connectDB(ctx, cfg, log)
	if err != nil {
		return err
	}
	defer db.Close()
	if err := db.Migrate(ctx); err != nil {
		return err
	}
	log.Info("database ready, schema applied")

	// Seed the settings row from ATHLETE_* env on first run only; after any
	// /admin or Home Assistant edit this is a no-op. A bad seed value must not
	// brick startup — the placeholder row remains editable via /admin.
	if cfg.AthleteSeedSet {
		if err := db.SeedSettingsFromEnv(ctx, cfg.AthleteSeed); err != nil {
			log.Warn("could not seed settings from env (leaving existing settings)", "err", err)
		} else {
			log.Info("settings seeded from env (first run only)")
		}
	}

	h := &webhook.Handler{
		Passkey:      []byte(cfg.Passkey),
		HMACRequire:  cfg.HMACRequire,
		HMACHeader:   cfg.HMACHeader,
		MaxBodyBytes: cfg.MaxBodyBytes,
		Debug:        cfg.Debug,
		Storage:      st,
		DB:           db,
		Log:          log,
	}

	mux := http.NewServeMux()
	mux.Handle(cfg.WebhookPath, h)

	// The admin settings endpoint is only mounted when a token is configured,
	// so it can never run open on an internet-exposed service.
	if cfg.AdminToken != "" {
		mux.Handle(cfg.AdminPath, &webhook.AdminHandler{DB: db, Token: cfg.AdminToken, Log: log})
		log.Info("admin endpoint enabled", "path", cfg.AdminPath)
	} else {
		log.Info("admin endpoint disabled (ADMIN_TOKEN unset)")
	}

	mux.HandleFunc(cfg.HealthPath, func(w http.ResponseWriter, r *http.Request) {
		if err := db.Ping(r.Context()); err != nil {
			http.Error(w, "db down", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	srv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	log.Info("listening", "addr", cfg.ListenAddr, "webhook", cfg.WebhookPath, "hmac_required", cfg.HMACRequire)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func newStorageWithRetry(ctx context.Context, cfg *config.Config, log *slog.Logger) (storage.Store, error) {
	var lastErr error
	for attempt := 1; attempt <= 10; attempt++ {
		st, err := newStorage(ctx, cfg)
		if err == nil {
			return st, nil
		}
		lastErr = err
		log.Warn("storage not ready, retrying", "backend", cfg.StorageBackend, "attempt", attempt, "err", err)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return nil, lastErr
}

func newStorage(ctx context.Context, cfg *config.Config) (storage.Store, error) {
	if cfg.StorageBackend == "s3" {
		return storage.NewS3(ctx, storage.S3Options{
			Endpoint:  cfg.S3Endpoint,
			Bucket:    cfg.S3Bucket,
			AccessKey: cfg.S3AccessKey,
			SecretKey: cfg.S3SecretKey,
			Region:    cfg.S3Region,
			UseSSL:    cfg.S3UseSSL,
		})
	}
	return storage.NewDisk(cfg.StorageDir)
}

func connectDB(ctx context.Context, cfg *config.Config, log *slog.Logger) (*store.Store, error) {
	var lastErr error
	for attempt := 1; attempt <= 10; attempt++ {
		db, err := store.New(ctx, cfg.DatabaseURL)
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
