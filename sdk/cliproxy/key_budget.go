package cliproxy

import (
	"context"
	"fmt"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/keybudget"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

const (
	keyBudgetsUsagePlugin      = "key-budgets"
	keyBudgetsShutdownTimeout  = 5 * time.Second
	keyBudgetPartsFlushTimeout = 3 * time.Second
)

func (s *Service) newKeyBudgets() *keybudget.Budgets {
	if s.coreManager == nil {
		return nil
	}
	return keybudget.New(keybudget.Deps{
		Enabled: func(authID string) bool {
			login, ok := s.coreManager.GetByID(authID)
			return ok && loginIsOn(login)
		},
		ProviderOf: func(authID string) string {
			if login, ok := s.coreManager.GetByID(authID); ok {
				return login.Provider
			}
			return ""
		},
	})
}

func (s *Service) applyKeyBudgetsConfig(cfg *config.Config) {
	if s == nil || cfg == nil || s.keyBudgets == nil {
		return
	}
	block := cfg.KeyBudgets
	if cfg.Home.Enabled {
		block = nil
	}
	counted := s.keyBudgets.Counting()
	s.keyBudgets.Apply(block)
	if s.keyBudgets.Counting() != counted {
		s.keyBudgetRates.CountingSwitched()
	}
	if block != nil && s.keyBudgetsCounting.CompareAndSwap(false, true) {
		s.usageMgr().RegisterNamed(keyBudgetsUsagePlugin, s.keyBudgets)
	}
}

func (s *Service) startKeyBudgetRates() {
	if s.keyBudgets == nil {
		return
	}
	s.keyBudgetRates = keybudget.StartLearning(s.keyBudgets)
	s.coreManager.AddHook(loginSwitches{learning: s.keyBudgetRates})
	s.flushBeforeKeyBudgetLedger("what the rates learned last", s.keyBudgetRates.Finish)
}

func (s *Service) setKeyBudgetLevels(levels []keybudget.LoginLevels) {
	s.keyBudgets.SetLevels(levels)
	s.keyBudgetRates.Learn(levels)
}

type loginSwitches struct {
	coreauth.NoopHook
	learning *keybudget.Learning
}

func (loginSwitches) NeedsOriginalRequestOnResult() bool { return false }

func (h loginSwitches) OnAuthRegistered(ctx context.Context, login *coreauth.Auth) {
	if login != nil {
		wasGoneUntilNow := false
		h.learning.LoginSwitched(login.EnsureIndex(), wasGoneUntilNow)
	}
	h.OnAuthUpdated(ctx, login)
}

func (h loginSwitches) OnAuthUpdated(_ context.Context, login *coreauth.Auth) {
	if login != nil {
		h.learning.LoginSwitched(login.EnsureIndex(), loginIsOn(login))
	}
}

func loginIsOn(login *coreauth.Auth) bool {
	return !login.Disabled && login.Status != coreauth.StatusDisabled
}

type keyBudgetPart struct {
	name  string
	flush func(context.Context) error
}

func (s *Service) flushBeforeKeyBudgetLedger(name string, flush func(context.Context) error) {
	s.keyBudgetParts = append(s.keyBudgetParts, keyBudgetPart{name: name, flush: flush})
}

func (s *Service) flushKeyBudgetsBeforeStoreCloses() {
	ctx, cancel := context.WithTimeout(context.Background(), keyBudgetsShutdownTimeout)
	defer cancel()
	s.flushKeyBudgetParts(ctx)
	s.keyBudgets.Shutdown(ctx)
}

func (s *Service) flushKeyBudgetParts(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, keyBudgetPartsFlushTimeout)
	defer cancel()
	for _, part := range s.keyBudgetParts {
		flushed := make(chan error, 1)
		go func() {
			defer func() {
				if cause := recover(); cause != nil {
					flushed <- fmt.Errorf("a panic with a %T", cause)
				}
			}()
			flushed <- part.flush(ctx)
		}()
		select {
		case err := <-flushed:
			if err != nil {
				log.Warnf("key budgets: %s wasn't written at shutdown: %v", part.name, err)
			}
		case <-ctx.Done():
			log.Warnf("key budgets: %s wasn't written in time at shutdown", part.name)
		}
	}
}
