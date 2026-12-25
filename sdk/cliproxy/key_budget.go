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
	keyBudgetFeedFlushTimeout  = time.Second
)

func (s *Service) newKeyBudgets() *keybudget.Budgets {
	if s.coreManager == nil {
		return nil
	}
	deps := keybudget.Deps{
		Enabled:    s.coreManager.LoginEnabled,
		ProviderOf: s.coreManager.LoginProvider,

		SignInNeededSince: s.coreManager.LoginNeedsSignInSince,
		HeldByProvider:    s.coreManager.LoginHeldByProvider,
	}
	budgets := keybudget.New(deps)
	s.keyBudgetFeed = keybudget.NewEventFeed(budgets.Neighbours().Store, time.Now)
	budgets.Join(keybudget.Neighbours{Feed: s.keyBudgetFeed})
	s.keyBudgetGate = keybudget.NewGate(nil, deps, budgets.Neighbours())
	budgets.Join(keybudget.Neighbours{Pots: s.keyBudgetGate})
	s.keyBudgetRedeemer = keybudget.NewRedeemer(budgets, s.keyBudgetRedeemDeps(budgets))
	s.keyBudgetGate.RefillWith(s.keyBudgetRedeemer)
	s.flushBeforeKeyBudgetLedger("a free reset being redeemed", s.keyBudgetRedeemer.Finish)
	s.keyBudgetControl = keybudget.NewControl(budgets.Neighbours(), keybudget.ControlDeps{
		Levels:      budgets.Levels,
		Enabled:     deps.Enabled,
		Enforcing:   s.keyBudgetGate.Enforcing,
		Redemptions: s.keyBudgetRedeemer.Redemptions,
	})
	s.keyBudgetGate.SetControls(s.keyBudgetControl)
	budgets.Join(keybudget.Neighbours{Controls: s.keyBudgetControl})
	for _, part := range []keybudget.Describer{s.keyBudgetGate, s.keyBudgetRedeemer, s.keyBudgetControl, s.keyBudgetFeed} {
		budgets.DescribeWith(part)
	}
	s.stopKeyBudgetGate = func() {}
	s.flushBeforeKeyBudgetLedger("the limited keys' pot", func(context.Context) error {
		s.stopKeyBudgetGate()
		s.keyBudgetGate.SaveBeforeShutdown(time.Now())
		return nil
	})
	return budgets
}

func (s *Service) startKeyBudgetGate() {
	ctx, cancel := context.WithCancel(context.Background())
	s.stopKeyBudgetGate = cancel
	s.coreManager.SetKeyBudget(s.keyBudgetGate)
	parts := s.keyBudgets.Neighbours()
	s.coreManager.SetChildBudget(keybudget.NewChildCap(parts.Children, parts.Ledger, s.usageMgr().AfterPublished))
	go s.keyBudgetGate.Run(ctx)
	go s.keyBudgetControl.Run(ctx, time.Now)
	go s.keyBudgetFeed.Run(ctx)
}

func (s *Service) applyKeyBudgetsConfig(cfg *config.Config) {
	if s == nil || cfg == nil || s.keyBudgets == nil {
		return
	}
	block := cfg.KeyBudgets
	if cfg.Home.Enabled {
		block = nil
	}
	s.keyBudgetControl.HideClientKeys(cfg.APIKeys)
	s.keyBudgets.SetClientKeys(cfg.APIKeys)
	counted := s.keyBudgets.Counting()
	s.keyBudgets.Apply(block)
	s.keyBudgetControl.Apply(s.keyBudgets.Block(), time.Now())
	s.keyBudgetGate.SetConfig(s.keyBudgets.Block())
	if s.keyBudgets.Counting() != counted {
		s.keyBudgetRates.CountingSwitched()
	}
	if s.keyBudgets.Block() != nil && s.keyBudgetsCounting.CompareAndSwap(false, true) {
		s.usageMgr().RegisterNamed(keyBudgetsUsagePlugin, s.keyBudgets)
		s.startKeyBudgetGate()
	}
}

func (s *Service) startKeyBudgetRates() {
	if s.keyBudgets == nil {
		return
	}
	s.keyBudgetRates = keybudget.StartLearning(s.keyBudgets)
	s.keyBudgetGate.SetRates(s.keyBudgets.Neighbours().Rates)
	s.coreManager.AddHook(loginSwitches{learning: s.keyBudgetRates})
	s.flushBeforeKeyBudgetLedger("what the rates learned last", s.keyBudgetRates.Finish)
}

func (s *Service) setKeyBudgetLevels(levels []keybudget.LoginLevels) {
	s.keyBudgetRedeemer.SetLevels(levels)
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

func (s *Service) keyBudgetChangesThenTheFeed() []keyBudgetPart {
	if !s.keyBudgetsCounting.Load() {
		return nil
	}
	return []keyBudgetPart{
		{name: "the last changes and spare", flush: func(context.Context) error {
			s.keyBudgetControl.Finish(time.Now())
			return nil
		}},
		{name: "the last events", flush: func(ctx context.Context) error {
			return s.keyBudgetFeed.Flush(ctx, time.Now())
		}},
	}
}

func (s *Service) flushKeyBudgetsBeforeStoreCloses() {
	ctx, cancel := context.WithTimeout(context.Background(), keyBudgetsShutdownTimeout)
	defer cancel()
	flushKeyBudgetParts(ctx, keyBudgetPartsFlushTimeout, s.keyBudgetParts)
	flushKeyBudgetParts(ctx, keyBudgetFeedFlushTimeout, s.keyBudgetChangesThenTheFeed())
	s.keyBudgets.Shutdown(ctx)
}

func flushKeyBudgetParts(ctx context.Context, within time.Duration, parts []keyBudgetPart) {
	ctx, cancel := context.WithTimeout(ctx, within)
	defer cancel()
	for _, part := range parts {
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
