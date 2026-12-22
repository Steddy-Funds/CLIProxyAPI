package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestUsageHistoryConfig(t *testing.T) {
	for name, tc := range map[string]struct {
		yaml     string
		enabled  bool
		interval time.Duration
		maxBytes int64
	}{
		"absent":       {"config-version: 8\n", false, 5 * time.Minute, 32 << 20},
		"on":           {"config-version: 8\nobservability:\n  usage:\n    history:\n      enabled: true\n", true, 5 * time.Minute, 32 << 20},
		"set":          {"config-version: 8\nobservability:\n  usage:\n    history:\n      enabled: true\n      interval: 10m\n      max-size-mb: 8\n", true, 10 * time.Minute, 8 << 20},
		"out of range": {"config-version: 8\nobservability:\n  usage:\n    history:\n      enabled: true\n      interval: 1s\n      max-size-mb: 999999\n", true, time.Minute, 1 << 30},
		"typo":         {"config-version: 8\nobservability:\n  usage:\n    history:\n      enabled: true\n      interval: often\n      max-size-mb: -4\n", true, 5 * time.Minute, 32 << 20},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if errWrite := os.WriteFile(path, []byte(tc.yaml), 0o600); errWrite != nil {
				t.Fatal(errWrite)
			}
			cfg, errLoad := LoadConfig(path)
			if errLoad != nil {
				t.Fatal(errLoad)
			}
			got := cfg.UsageHistory
			if got.Enabled != tc.enabled || got.EffectiveInterval() != tc.interval || got.EffectiveMaxBytes() != tc.maxBytes {
				t.Fatalf("usage history = %+v, interval %s, cap %d", got, got.EffectiveInterval(), got.EffectiveMaxBytes())
			}
		})
	}
}
