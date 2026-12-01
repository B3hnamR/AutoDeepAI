package proxy

import (
	"os"
	"strings"

	"autodeepai/internal/platform/envfile"
)

// Config is the proxy pool source config.
type Config struct {
	// Pool is the proxy list in an env var directly (PROXY_POOL).
	Pool string
	// File points at a proxy file (PROXY_POOL_FILE), read only when Pool is empty.
	File string
}

// LoadConfig reads proxy pool config; real env vars beat .env.
//
// DEEPAI_REGISTER_PROXY_POOL is a registration-era alias kept for existing .env files.
func LoadConfig() *Config {
	envfile.Load()
	return &Config{
		Pool: firstNonEmpty(os.Getenv("PROXY_POOL"), os.Getenv("DEEPAI_REGISTER_PROXY_POOL")),
		File: strings.TrimSpace(os.Getenv("PROXY_POOL_FILE")),
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
