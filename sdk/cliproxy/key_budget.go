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
	deps := keybudget.Deps{
		Enabled: func(authID string) bool {
			login, ok := s.coreManager.GetByID(authID)
			return ok && !login.Disabled && login.Status != coreauth.StatusDisabled
		},
		ProviderOf: func(authID string) string {
			if login, ok := s.coreManager.GetByID(authID); ok {
				return login.Provider
			}
			return ""
		},
	}
	budgets := keybudget.New(deps)
	s.keyBudgetGate = keybudget.NewGate(nil, deps, budgets.Neighbours())
	budgets.Join(keybudget.Neighbours{Pots: s.keyBudgetGate})
	budgets.DescribeWith(s.keyBudgetGate)
	s.keyBudgetRedeemer = keybudget.NewRedeemer(budgets, s.keyBudgetRedeemDeps(budgets))
	s.keyBudgetGate.RefillWith(s.keyBudgetRedeemer)
	budgets.DescribeWith(s.keyBudgetRedeemer)
	s.flushBeforeKeyBudgetLedger("a free reset being redeemed", s.keyBudgetRedeemer.Finish)
	s.stopKeyBudgetGate = func() {}
	s.flushBeforeKeyBudgetLedger("the limited keys' pot", func(context.Context) error {
		s.stopKeyBudgetGate()
		s.keyBudgetGate.SaveBeforeShutdown(time.Now())
		return nil
	})
	return budgets
}

func (s *Service) setKeyBudgetLevels(levels []keybudget.LoginLevels) {
	s.keyBudgets.SetLevels(levels)
	s.keyBudgetGate.SetLevels(levels)
	s.keyBudgetRedeemer.SetLevels(levels)
}

func (s *Service) startKeyBudgetGate() {
	ctx, cancel := context.WithCancel(context.Background())
	s.stopKeyBudgetGate = cancel
	s.coreManager.SetKeyBudget(s.keyBudgetGate)
	go s.keyBudgetGate.Run(ctx)
}

func (s *Service) applyKeyBudgetsConfig(cfg *config.Config) {
	if s == nil || cfg == nil || s.keyBudgets == nil {
		return
	}
	block := cfg.KeyBudgets
	if cfg.Home.Enabled {
		block = nil
	}
	s.keyBudgets.Apply(block)
	s.keyBudgetGate.SetConfig(s.keyBudgets.Block())
	if block != nil && s.keyBudgetsCounting.CompareAndSwap(false, true) {
		s.usageMgr().RegisterNamed(keyBudgetsUsagePlugin, s.keyBudgets)
		s.startKeyBudgetGate()
	}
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
