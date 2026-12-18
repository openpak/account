// Package config loads service configuration. Missing required values fail
// startup (fail-closed), per PRD §8.
package config

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

type Config struct {
	DatabaseURL    string // required
	GRPCListenAddr string // internal API
	HTTPListenAddr string // web/API
	SessionSecret  string // required; pepper for token hashing
	SessionTTL     string
	Environment    string // "development" | "production"
	AllowedOrigins []string
	// TOTPKey seals two-factor secrets at rest (AES-256-GCM, key =
	// SHA-256 of it). Optional; unset derives the key from SessionSecret.
	// Changing it makes every enrolled second factor unreadable.
	TOTPKey string
	// NewSessionSecret (ACCOUNT_SESSION_SECRET_NEW), when set, is the current pepper; SessionSecret
	// then stays as the verify-only fallback until accounts have moved over.
	NewSessionSecret string
	// DeletionGrace is how long a closed account stays restorable before it
	// is erased everywhere (Go duration; default 720h, 30 days).
	DeletionGrace string
	// OfficialAccountID (optional ACCOUNT_OFFICIAL_ACCOUNT_ID) marks an account
	// as a canonical OpenPak official account at startup before running the
	// idempotent official-friends backfill.
	OfficialAccountID string
}

func Load() (*Config, error) {
	c := &Config{
		DatabaseURL:       os.Getenv("ACCOUNT_DATABASE_URL"),
		SessionSecret:     os.Getenv("ACCOUNT_SESSION_SECRET"),
		GRPCListenAddr:    envOr("ACCOUNT_GRPC_ADDR", ":7000"),
		HTTPListenAddr:    envOr("ACCOUNT_HTTP_ADDR", ":8000"),
		SessionTTL:        envOr("ACCOUNT_SESSION_TTL", "720h"),
		Environment:       envOr("ACCOUNT_ENVIRONMENT", "production"),
		TOTPKey:           os.Getenv("ACCOUNT_TOTP_KEY"),
		NewSessionSecret:  os.Getenv("ACCOUNT_SESSION_SECRET_NEW"),
		DeletionGrace:     envOr("ACCOUNT_DELETION_GRACE", "720h"),
		OfficialAccountID: strings.TrimSpace(os.Getenv("ACCOUNT_OFFICIAL_ACCOUNT_ID")),
	}
	if origins := os.Getenv("ACCOUNT_ALLOWED_ORIGINS"); origins != "" {
		c.AllowedOrigins = strings.Split(origins, ",")
	}
	var missing []string
	if c.DatabaseURL == "" {
		missing = append(missing, "ACCOUNT_DATABASE_URL")
	}
	if c.SessionSecret == "" {
		missing = append(missing, "ACCOUNT_SESSION_SECRET")
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("%w: %s", ErrMissingConfig, strings.Join(missing, ", "))
	}
	if len(c.SessionSecret) < 32 {
		return nil, errors.New("ACCOUNT_SESSION_SECRET must be at least 32 bytes")
	}
	if c.NewSessionSecret != "" && len(c.NewSessionSecret) < 32 {
		return nil, errors.New("ACCOUNT_SESSION_SECRET_NEW must be at least 32 bytes when set")
	}
	if c.TOTPKey != "" && len(c.TOTPKey) < 32 {
		return nil, errors.New("ACCOUNT_TOTP_KEY must be at least 32 bytes when set")
	}
	return c, nil
}

var ErrMissingConfig = errors.New("missing required configuration")

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
