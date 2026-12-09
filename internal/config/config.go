package config

import (
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
)

// Config holds runtime configuration loaded from FEEDBACK_* environment variables.
type Config struct {
	Addr               string
	DBPath             string
	MediaDir           string
	ChromeProfileDir   string
	PublicURL          string
	Password           string
	PasswordHash       string
	AuthDisabled       bool
	ChromeCDPURL       string
	VNCUpstream        string
	ChromeRecycleHours int
	MediaMaxMB         int
	ThreadSettleSec    int
	NoSupervisor       bool
}

// Load reads environment variables, applies defaults, and validates values.
func Load() (Config, error) {
	var err error
	cfg := Config{
		Addr:               envOrDefault("FEEDBACK_ADDR", ":8090"),
		DBPath:             envOrDefault("FEEDBACK_DB_PATH", "/data/feedback.db"),
		MediaDir:           envOrDefault("FEEDBACK_MEDIA_DIR", "/data/media"),
		ChromeProfileDir:   envOrDefault("FEEDBACK_CHROME_PROFILE_DIR", "/data/chrome-profile"),
		PublicURL:          strings.TrimRight(strings.TrimSpace(os.Getenv("FEEDBACK_PUBLIC_URL")), "/"),
		Password:           os.Getenv("FEEDBACK_PASSWORD"),
		PasswordHash:       strings.TrimSpace(os.Getenv("FEEDBACK_PASSWORD_HASH")),
		ChromeCDPURL:       strings.TrimRight(envOrDefault("FEEDBACK_CHROME_CDP_URL", "http://127.0.0.1:9222"), "/"),
		VNCUpstream:        strings.TrimRight(envOrDefault("FEEDBACK_VNC_UPSTREAM", "http://127.0.0.1:6080"), "/"),
		ChromeRecycleHours: 18,
		MediaMaxMB:         2048,
		ThreadSettleSec:    120,
	}

	if cfg.PublicURL != "" {
		if err := validateHTTPURL("FEEDBACK_PUBLIC_URL", cfg.PublicURL); err != nil {
			return Config{}, err
		}
	}
	if err := validateHTTPURL("FEEDBACK_CHROME_CDP_URL", cfg.ChromeCDPURL); err != nil {
		return Config{}, err
	}
	if err := validateHTTPURL("FEEDBACK_VNC_UPSTREAM", cfg.VNCUpstream); err != nil {
		return Config{}, err
	}

	if cfg.AuthDisabled, err = parseEnvBool("FEEDBACK_AUTH_DISABLED", false); err != nil {
		return Config{}, err
	}
	if cfg.NoSupervisor, err = parseEnvBool("FEEDBACK_NO_SUPERVISOR", false); err != nil {
		return Config{}, err
	}
	if cfg.ChromeRecycleHours, err = parseEnvNonNegInt("FEEDBACK_CHROME_RECYCLE_HOURS", 18); err != nil {
		return Config{}, err
	}
	if cfg.MediaMaxMB, err = parseEnvNonNegInt("FEEDBACK_MEDIA_MAX_MB", 2048); err != nil {
		return Config{}, err
	}
	if cfg.ThreadSettleSec, err = parseEnvNonNegInt("FEEDBACK_THREAD_SETTLE_SEC", 120); err != nil {
		return Config{}, err
	}

	return cfg, nil
}

func envOrDefault(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func parseEnvBool(key string, def bool) (bool, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return def, nil
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("invalid %s=%q: %w", key, raw, err)
	}
	return v, nil
}

func parseEnvNonNegInt(key string, def int) (int, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return def, nil
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid %s=%q: %w", key, raw, err)
	}
	if v < 0 {
		return 0, fmt.Errorf("invalid %s=%d: must be >= 0", key, v)
	}
	return v, nil
}

func validateHTTPURL(key, raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid %s=%q: %w", key, raw, err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("invalid %s=%q: must be an http or https URL with host", key, raw)
	}
	return nil
}
