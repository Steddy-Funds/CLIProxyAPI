package cliproxy

import (
	"path/filepath"
	"strings"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/usagehistory"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	log "github.com/sirupsen/logrus"
)

func (s *Service) newUsageHistory() *usagehistory.Recorder {
	if s.coreManager == nil {
		return nil
	}
	return usagehistory.NewRecorder(usagehistory.Deps{
		Auths:              s.coreManager.List,
		Do:                 s.coreManager.HttpRequest,
		AntigravityBaseURL: effectiveAntigravityV1InternalEndpoint,
		SetFreeResets:      s.coreManager.SetFreeResets,
	})
}

// applyUsageHistoryConfig starts, changes or stops the usage-limit poller. It never
// waits for the poller and never fails the config it is part of.
func (s *Service) applyUsageHistoryConfig(cfg *config.Config) {
	if s == nil || cfg == nil || s.usageHistory == nil {
		return
	}
	// In Home mode the logins and their limits belong to the Home server.
	if !cfg.UsageHistory.Enabled || cfg.Home.Enabled {
		s.usageHistory.Apply(nil)
		return
	}
	dir, errDir := usageHistoryDir(cfg)
	if errDir != nil {
		log.Warnf("usage history: off: %v", errDir)
		s.usageHistory.Apply(nil)
		return
	}
	s.usageHistory.Apply(&usagehistory.Settings{
		Dir:      dir,
		MaxBytes: cfg.UsageHistory.EffectiveMaxBytes(),
		Interval: cfg.UsageHistory.EffectiveInterval(),
	})
}

func usageHistoryDir(cfg *config.Config) (string, error) {
	if dir := strings.TrimSpace(cfg.UsageHistory.Dir); dir != "" {
		return util.ResolveAuthDir(dir)
	}
	authDir, errResolve := util.ResolveAuthDir(strings.TrimSpace(cfg.AuthDir))
	if errResolve != nil {
		return "", errResolve
	}
	return filepath.Join(authDir, internalconfig.DefaultUsageHistoryDir), nil
}
