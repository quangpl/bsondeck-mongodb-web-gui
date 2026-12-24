// Package config loads MongoView settings from environment variables.
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	Addr          string
	DataDir       string
	AdminUser     string
	AdminPassword string
	// SeedURI (MONGO_URI) only seeds a first connection when the store has none.
	SeedURI       string
	SessionTTL    time.Duration
	SecureCookies bool
	// TrustedProxy takes the client address from the last X-Forwarded-For hop.
	TrustedProxy bool
}

func Load() (Config, error) {
	c := Config{
		Addr:          env("MONGOVIEW_ADDR", ":8080"),
		DataDir:       env("MONGOVIEW_DATA_DIR", "data"),
		AdminUser:     env("MONGOVIEW_ADMIN_USER", "admin"),
		AdminPassword: os.Getenv("MONGOVIEW_ADMIN_PASSWORD"),
		SeedURI:       env("MONGO_URI", ""),
	}
	ttl, err := time.ParseDuration(env("MONGOVIEW_SESSION_TTL", "24h"))
	if err != nil {
		return c, fmt.Errorf("MONGOVIEW_SESSION_TTL: %w", err)
	}
	if ttl < time.Minute {
		return c, fmt.Errorf("MONGOVIEW_SESSION_TTL: must be at least 1m, got %s", ttl)
	}
	c.SessionTTL = ttl
	if c.SecureCookies, err = strconv.ParseBool(env("MONGOVIEW_SECURE_COOKIES", "false")); err != nil {
		return c, fmt.Errorf("MONGOVIEW_SECURE_COOKIES: expected true or false: %w", err)
	}
	if c.TrustedProxy, err = strconv.ParseBool(env("MONGOVIEW_TRUSTED_PROXY", "false")); err != nil {
		return c, fmt.Errorf("MONGOVIEW_TRUSTED_PROXY: expected true or false: %w", err)
	}
	return c, nil
}

func env(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}
