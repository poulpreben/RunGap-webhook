// Package config loads service configuration from environment variables.
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

type Config struct {
	ListenAddr  string
	WebhookPath string
	HealthPath  string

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
}

func Load() (*Config, error) {
	c := &Config{
		ListenAddr:     env("LISTEN_ADDR", ":8080"),
		WebhookPath:    env("WEBHOOK_PATH", "/webhook"),
		HealthPath:     env("HEALTH_PATH", "/healthz"),
		Passkey:        os.Getenv("RUNGAP_PASSKEY"),
		HMACRequire:    envBool("HMAC_REQUIRE", true),
		HMACHeader:     env("HMAC_HEADER", "X-RunGap-HMAC-SHA256"),
		DatabaseURL:    env("DATABASE_URL", ""),
		StorageBackend: strings.ToLower(env("STORAGE_BACKEND", "disk")),
		StorageDir:     env("STORAGE_DIR", "/data/raw"),
		S3Endpoint:     env("S3_ENDPOINT", ""),
		S3Bucket:       env("S3_BUCKET", "rungap-raw"),
		S3AccessKey:    os.Getenv("S3_ACCESS_KEY"),
		S3SecretKey:    os.Getenv("S3_SECRET_KEY"),
		S3Region:       env("S3_REGION", "us-east-1"),
		S3UseSSL:       envBool("S3_USE_SSL", false),
		MaxBodyBytes:   envInt64("MAX_BODY_BYTES", 64<<20), // 64 MiB
		Debug:          envBool("DEBUG", false),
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
