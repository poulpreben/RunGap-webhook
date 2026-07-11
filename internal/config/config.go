// Package config loads service configuration from environment variables.
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/poulpreben/rungap-webhook/internal/store"
)

type Config struct {
	ListenAddr  string
	WebhookPath string
	HealthPath  string

	// Admin config endpoint
	AdminListenAddr string // separate listener for /admin, kept off the public port
	AdminPath       string // path serving the settings form/API
	AdminToken      string // bearer/basic token; endpoint is disabled when empty

	// HMAC / auth
	Passkey     string // RunGap passkey used as the HMAC-SHA256 key
	HMACRequire bool   // reject requests that fail HMAC verification
	HMACHeader  string // header carrying the signature

	// Persistence
	DatabaseURL string

	// Raw archival
	StorageBackend string // "disk" or "s3"
	StorageDir     string // used when StorageBackend == "disk"

	// S3 / MinIO (used when StorageBackend == "s3")
	S3Endpoint  string
	S3Bucket    string
	S3AccessKey string
	S3SecretKey string
	S3Region    string
	S3UseSSL    bool

	// Operational
	MaxBodyBytes int64
	Debug        bool // verbose logging of request internals (headers, part names)

	// AthleteSeed holds the optional ATHLETE_* env used to seed the settings
	// table on first run. AthleteSeedSet is false when it should be skipped.
	AthleteSeed    store.AthleteParams
	AthleteSeedSet bool
}

func Load() (*Config, error) {
	c := &Config{
		ListenAddr:      env("LISTEN_ADDR", ":8080"),
		WebhookPath:     env("WEBHOOK_PATH", "/webhook"),
		HealthPath:      env("HEALTH_PATH", "/healthz"),
		AdminListenAddr: env("ADMIN_LISTEN_ADDR", ":8081"),
		AdminPath:       env("ADMIN_PATH", "/admin"),
		AdminToken:      os.Getenv("ADMIN_TOKEN"),
		Passkey:         os.Getenv("RUNGAP_PASSKEY"),
		HMACRequire:     envBool("HMAC_REQUIRE", true),
		HMACHeader:      env("HMAC_HEADER", "X-RunGap-HMAC-SHA256"),
		DatabaseURL:     env("DATABASE_URL", ""),
		StorageBackend:  strings.ToLower(env("STORAGE_BACKEND", "disk")),
		StorageDir:      env("STORAGE_DIR", "/data/raw"),
		S3Endpoint:      env("S3_ENDPOINT", ""),
		S3Bucket:        env("S3_BUCKET", "rungap-raw"),
		S3AccessKey:     os.Getenv("S3_ACCESS_KEY"),
		S3SecretKey:     os.Getenv("S3_SECRET_KEY"),
		S3Region:        env("S3_REGION", "us-east-1"),
		S3UseSSL:        envBool("S3_USE_SSL", false),
		MaxBodyBytes:    envInt64("MAX_BODY_BYTES", 64<<20), // 64 MiB
		Debug:           envBool("DEBUG", false),
	}

	if c.DatabaseURL == "" {
		return nil, fmt.Errorf("DATABASE_URL is required")
	}
	if c.HMACRequire && c.Passkey == "" {
		return nil, fmt.Errorf("RUNGAP_PASSKEY is required when HMAC_REQUIRE is true (set HMAC_REQUIRE=false only for local testing)")
	}
	switch c.StorageBackend {
	case "disk":
	case "s3":
		if c.S3Endpoint == "" {
			return nil, fmt.Errorf("S3_ENDPOINT is required when STORAGE_BACKEND=s3")
		}
	default:
		return nil, fmt.Errorf("STORAGE_BACKEND must be 'disk' or 's3', got %q", c.StorageBackend)
	}

	c.AthleteSeed, c.AthleteSeedSet = athleteSeedFromEnv()
	return c, nil
}

// athleteSeedFromEnv reads the optional ATHLETE_* / VO2MAX_CORRECTION env used
// to seed the settings table on first run. ok is false when the required HR
// values are absent, in which case the caller keeps the schema placeholder.
func athleteSeedFromEnv() (p store.AthleteParams, ok bool) {
	hrMax := envInt("ATHLETE_HR_MAX", 0)
	hrRest := envInt("ATHLETE_HR_REST", 0)
	if hrMax == 0 && hrRest == 0 {
		return store.AthleteParams{}, false
	}
	p = store.AthleteParams{
		HRMax:      hrMax,
		HRRest:     hrRest,
		Sex:        strings.ToLower(env("ATHLETE_SEX", "male")),
		Correction: envFloat("VO2MAX_CORRECTION", 1.0),
		TZ:         env("ATHLETE_TZ", "Europe/Copenhagen"),
	}
	if h := envInt("ATHLETE_HEIGHT_CM", 0); h > 0 {
		p.HeightCm = &h
	}
	return p, true
}

// ExporterConfig configures the standalone MQTT exporter binary. It shares only
// DATABASE_URL with the webhook service; everything else is exporter-specific
// (broker connection and Home Assistant discovery). The athlete parameters are
// no longer read here — the exporter loads them from the settings table (fed by
// /admin and by the writable Home Assistant entities it publishes).
type ExporterConfig struct {
	DatabaseURL string

	// MQTT broker
	BrokerURL       string // e.g. tcp://host:1883, or ssl://host:8883 for TLS
	Username        string
	Password        string
	ClientID        string
	TLSInsecure     bool // skip certificate verification (self-signed brokers)
	TopicPrefix     string
	DiscoveryPrefix string // Home Assistant discovery prefix
	PublishInterval time.Duration
}

func LoadExporter() (*ExporterConfig, error) {
	c := &ExporterConfig{
		DatabaseURL:     env("DATABASE_URL", ""),
		BrokerURL:       env("MQTT_BROKER_URL", ""),
		Username:        os.Getenv("MQTT_USERNAME"),
		Password:        os.Getenv("MQTT_PASSWORD"),
		ClientID:        env("MQTT_CLIENT_ID", "rungap-mqtt-exporter"),
		TLSInsecure:     envBool("MQTT_TLS_INSECURE", false),
		TopicPrefix:     env("MQTT_TOPIC_PREFIX", "rungap"),
		DiscoveryPrefix: env("MQTT_DISCOVERY_PREFIX", "homeassistant"),
		PublishInterval: envDuration("MQTT_PUBLISH_INTERVAL", time.Hour),
	}

	if c.DatabaseURL == "" {
		return nil, fmt.Errorf("DATABASE_URL is required")
	}
	if c.BrokerURL == "" {
		return nil, fmt.Errorf("MQTT_BROKER_URL is required (e.g. tcp://homeassistant.local:1883)")
	}
	return c, nil
}

func env(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return def
}

func envBool(key string, def bool) bool {
	v, ok := os.LookupEnv(key)
	if !ok || v == "" {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return def
	}
	return b
}

func envInt64(key string, def int64) int64 {
	v, ok := os.LookupEnv(key)
	if !ok || v == "" {
		return def
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return def
	}
	return n
}

func envInt(key string, def int) int {
	return int(envInt64(key, int64(def)))
}

func envFloat(key string, def float64) float64 {
	v, ok := os.LookupEnv(key)
	if !ok || v == "" {
		return def
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return def
	}
	return f
}

func envDuration(key string, def time.Duration) time.Duration {
	v, ok := os.LookupEnv(key)
	if !ok || v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return def
	}
	return d
}
