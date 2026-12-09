package config

import (
	"testing"
)

func clearFeedbackEnv(t *testing.T) {
	t.Helper()
	keys := []string{
		"FEEDBACK_ADDR",
		"FEEDBACK_DB_PATH",
		"FEEDBACK_MEDIA_DIR",
		"FEEDBACK_CHROME_PROFILE_DIR",
		"FEEDBACK_PUBLIC_URL",
		"FEEDBACK_PASSWORD",
		"FEEDBACK_PASSWORD_HASH",
		"FEEDBACK_AUTH_DISABLED",
		"FEEDBACK_CHROME_CDP_URL",
		"FEEDBACK_VNC_UPSTREAM",
		"FEEDBACK_CHROME_RECYCLE_HOURS",
		"FEEDBACK_MEDIA_MAX_MB",
		"FEEDBACK_THREAD_SETTLE_SEC",
		"FEEDBACK_NO_SUPERVISOR",
	}
	for _, k := range keys {
		t.Setenv(k, "")
	}
}

func TestLoadDefaults(t *testing.T) {
	clearFeedbackEnv(t)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}

	if cfg.Addr != ":8090" {
		t.Errorf("Addr = %q, want :8090", cfg.Addr)
	}
	if cfg.DBPath != "/data/feedback.db" {
		t.Errorf("DBPath = %q, want /data/feedback.db", cfg.DBPath)
	}
	if cfg.MediaDir != "/data/media" {
		t.Errorf("MediaDir = %q, want /data/media", cfg.MediaDir)
	}
	if cfg.ChromeProfileDir != "/data/chrome-profile" {
		t.Errorf("ChromeProfileDir = %q, want /data/chrome-profile", cfg.ChromeProfileDir)
	}
	if cfg.PublicURL != "" {
		t.Errorf("PublicURL = %q, want empty", cfg.PublicURL)
	}
	if cfg.Password != "" || cfg.PasswordHash != "" {
		t.Errorf("expected empty password fields, got Password=%q PasswordHash=%q", cfg.Password, cfg.PasswordHash)
	}
	if cfg.AuthDisabled {
		t.Errorf("AuthDisabled = true, want false")
	}
	if cfg.ChromeCDPURL != "http://127.0.0.1:9222" {
		t.Errorf("ChromeCDPURL = %q, want http://127.0.0.1:9222", cfg.ChromeCDPURL)
	}
	if cfg.VNCUpstream != "http://127.0.0.1:6080" {
		t.Errorf("VNCUpstream = %q, want http://127.0.0.1:6080", cfg.VNCUpstream)
	}
	if cfg.ChromeRecycleHours != 18 {
		t.Errorf("ChromeRecycleHours = %d, want 18", cfg.ChromeRecycleHours)
	}
	if cfg.MediaMaxMB != 2048 {
		t.Errorf("MediaMaxMB = %d, want 2048", cfg.MediaMaxMB)
	}
	if cfg.ThreadSettleSec != 120 {
		t.Errorf("ThreadSettleSec = %d, want 120", cfg.ThreadSettleSec)
	}
	if cfg.NoSupervisor {
		t.Errorf("NoSupervisor = true, want false")
	}
}

func TestLoadOverridesAndURLTrim(t *testing.T) {
	clearFeedbackEnv(t)

	t.Setenv("FEEDBACK_ADDR", "127.0.0.1:9090")
	t.Setenv("FEEDBACK_DB_PATH", "/tmp/fb.db")
	t.Setenv("FEEDBACK_MEDIA_DIR", "/tmp/media")
	t.Setenv("FEEDBACK_CHROME_PROFILE_DIR", "/tmp/chrome")
	t.Setenv("FEEDBACK_PUBLIC_URL", "https://magic-kingdom.trout-rigel.ts.net:8444///")
	t.Setenv("FEEDBACK_PASSWORD", "super-secret-pw")
	t.Setenv("FEEDBACK_PASSWORD_HASH", "$2a$10$hashvalue")
	t.Setenv("FEEDBACK_AUTH_DISABLED", "true")
	t.Setenv("FEEDBACK_CHROME_CDP_URL", "http://127.0.0.1:9333/")
	t.Setenv("FEEDBACK_VNC_UPSTREAM", "http://127.0.0.1:6081/")
	t.Setenv("FEEDBACK_CHROME_RECYCLE_HOURS", "24")
	t.Setenv("FEEDBACK_MEDIA_MAX_MB", "4096")
	t.Setenv("FEEDBACK_THREAD_SETTLE_SEC", "0")
	t.Setenv("FEEDBACK_NO_SUPERVISOR", "1")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}

	if cfg.Addr != "127.0.0.1:9090" {
		t.Errorf("Addr = %q", cfg.Addr)
	}
	if cfg.DBPath != "/tmp/fb.db" || cfg.MediaDir != "/tmp/media" || cfg.ChromeProfileDir != "/tmp/chrome" {
		t.Errorf("unexpected path overrides: %+v", cfg)
	}
	if cfg.PublicURL != "https://magic-kingdom.trout-rigel.ts.net:8444" {
		t.Errorf("PublicURL = %q, want trimmed URL", cfg.PublicURL)
	}
	if cfg.Password != "super-secret-pw" || cfg.PasswordHash != "$2a$10$hashvalue" {
		t.Errorf("unexpected password fields")
	}
	if !cfg.AuthDisabled || !cfg.NoSupervisor {
		t.Errorf("expected booleans true: AuthDisabled=%v NoSupervisor=%v", cfg.AuthDisabled, cfg.NoSupervisor)
	}
	if cfg.ChromeCDPURL != "http://127.0.0.1:9333" || cfg.VNCUpstream != "http://127.0.0.1:6081" {
		t.Errorf("unexpected trimmed service URLs: cdp=%q vnc=%q", cfg.ChromeCDPURL, cfg.VNCUpstream)
	}
	if cfg.ChromeRecycleHours != 24 || cfg.MediaMaxMB != 4096 || cfg.ThreadSettleSec != 0 {
		t.Errorf("unexpected numeric overrides: recycle=%d media=%d settle=%d", cfg.ChromeRecycleHours, cfg.MediaMaxMB, cfg.ThreadSettleSec)
	}
}

func TestLoadValidationErrors(t *testing.T) {
	invalidCases := []struct {
		name string
		key  string
		val  string
	}{
		{name: "bad auth disabled bool", key: "FEEDBACK_AUTH_DISABLED", val: "maybe"},
		{name: "bad no supervisor bool", key: "FEEDBACK_NO_SUPERVISOR", val: "nope"},
		{name: "non-int recycle hours", key: "FEEDBACK_CHROME_RECYCLE_HOURS", val: "abc"},
		{name: "negative recycle hours", key: "FEEDBACK_CHROME_RECYCLE_HOURS", val: "-1"},
		{name: "non-int media max mb", key: "FEEDBACK_MEDIA_MAX_MB", val: "xyz"},
		{name: "negative media max mb", key: "FEEDBACK_MEDIA_MAX_MB", val: "-10"},
		{name: "non-int settle sec", key: "FEEDBACK_THREAD_SETTLE_SEC", val: "fast"},
		{name: "negative settle sec", key: "FEEDBACK_THREAD_SETTLE_SEC", val: "-5"},
		{name: "bad public url scheme", key: "FEEDBACK_PUBLIC_URL", val: "ftp://example.com"},
		{name: "bad public url host", key: "FEEDBACK_PUBLIC_URL", val: "not-a-url"},
		{name: "bad cdp url", key: "FEEDBACK_CHROME_CDP_URL", val: "://bad"},
		{name: "bad vnc upstream", key: "FEEDBACK_VNC_UPSTREAM", val: "ws://127.0.0.1:6080"},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			clearFeedbackEnv(t)
			t.Setenv(tc.key, tc.val)
			if _, err := Load(); err == nil {
				t.Fatalf("expected error for %s=%q, got nil", tc.key, tc.val)
			}
		})
	}
}
