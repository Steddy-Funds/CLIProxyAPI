package cliproxy

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestApplyUsageHistoryConfig(t *testing.T) {
	s := &Service{coreManager: coreauth.NewManager(nil, nil, nil)}
	s.applyUsageHistoryConfig(&config.Config{}) // before the recorder exists
	s.usageHistory = s.newUsageHistory()
	defer func() {
		if errShutdown := s.usageHistory.Shutdown(context.Background()); errShutdown != nil {
			t.Error(errShutdown)
		}
	}()
	cfg := &config.Config{}
	cfg.AuthDir = t.TempDir()
	s.applyUsageHistoryConfig(cfg)
	if s.usageHistory.Settings() != nil {
		t.Fatal("on without config")
	}
	cfg.UsageHistory.Enabled = true
	s.applyUsageHistoryConfig(cfg)
	got := s.usageHistory.Settings()
	if got == nil || got.Dir != filepath.Join(cfg.AuthDir, "usage-history") || got.Interval != 5*time.Minute || got.MaxBytes != 32<<20 {
		t.Fatalf("settings = %+v", got)
	}
	cfg.UsageHistory.Dir = filepath.Join(cfg.AuthDir, "elsewhere")
	s.applyUsageHistoryConfig(cfg)
	if got = s.usageHistory.Settings(); got == nil || got.Dir != cfg.UsageHistory.Dir {
		t.Fatalf("settings = %+v", got)
	}
	cfg.Home.Enabled = true
	s.applyUsageHistoryConfig(cfg)
	if s.usageHistory.Settings() != nil {
		t.Fatal("on in Home mode")
	}
}
