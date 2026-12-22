package cliproxy

import (
	"context"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/usagehistory"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestShutdownWaitsForUsageHistoryLast(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		polling, release := make(chan struct{}), make(chan struct{})
		recorder := usagehistory.NewRecorder(usagehistory.Deps{Auths: func() []*coreauth.Auth {
			close(polling)
			<-release // a poll that does not stop when it is told to
			return nil
		}})
		recorder.Apply(&usagehistory.Settings{Dir: t.TempDir(), MaxBytes: 1 << 20, Interval: 5 * time.Minute})
		<-polling
		const budget = 10 * time.Second
		ctx, cancel := context.WithTimeout(context.Background(), budget)
		defer cancel()
		started, drained := time.Now(), false
		s := &Service{cfg: &config.Config{}, usageHistory: recorder, usageManager: usage.NewManager(1)}
		s.usageDrainWaitHook = func() { // the server has stopped, its usage is about to be drained
			drained = true
			if recorder.Settings() != nil {
				t.Error("still polling while the server drained")
			}
			if used := time.Since(started); used != 0 {
				t.Errorf("the poll used up %s of the drain time", used)
			}
		}
		if errShutdown := s.Shutdown(ctx); errShutdown != nil {
			t.Fatal(errShutdown)
		}
		if waited := time.Since(started); !drained || waited != budget {
			t.Errorf("drained %v, waited %s for the poll", drained, waited)
		}
		close(release)
		if errShutdown := recorder.Shutdown(context.Background()); errShutdown != nil {
			t.Fatal(errShutdown)
		}
	})
}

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
