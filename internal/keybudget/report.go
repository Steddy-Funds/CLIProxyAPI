package keybudget

import (
	"slices"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func (b *Budgets) Report(caller string) any {
	if b == nil {
		return Disabled{Version: StatusVersion}
	}
	current := b.state.Load()
	if current == nil {
		return Disabled{Version: StatusVersion, Problems: b.problems.list()}
	}
	now := b.now()
	week := now.Add(-weekLong)
	role := RoleReader
	if current.mode(caller) == config.KeyBudgetModeControl {
		role = RoleManager
	}
	manager := role == RoleManager
	readings := b.Levels()

	local := now.In(current.zone)
	midnight := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, current.zone)
	today := b.ledger.ByKey(midnight, now)
	lastWeek := b.ledger.ByKey(week, now)

	parts := b.Neighbours()
	status := Status{
		Version:        StatusVersion,
		Enabled:        true,
		Now:            now.UTC().Truncate(time.Second),
		You:            Caller{Key: caller, Role: role},
		Enforce:        current.block.Enforce,
		USDBasis:       USDBasis,
		PricesAt:       At(b.ledger.PricesAt()),
		UnpricedModels: b.ledger.Unpriced(week),
		Providers:      b.providerReports(current, readings, lastWeek, parts.Rates, manager, now),
		Events:         []Event{},
		Next:           "0",
		Problems:       b.problems.list(),
	}
	if oldest := b.oldestReading(readings); !oldest.IsZero() {
		stale := now.Sub(oldest) > levelsStaleAfter
		status.LevelsReadAt, status.LevelsStale = At(oldest), &stale
	}

	names := []string{caller}
	if manager {
		status.DashboardURL = nullIfNotSet(current.block.DashboardURL)
		names = b.allKeys(current, lastWeek)
	}
	for _, name := range names {
		status.Keys = append(status.Keys, KeyStatus{
			Key:        name,
			Mode:       parts.Controls.Mode(name, now),
			ModeInFile: current.mode(name),
			Today:      usageOf(today[name]),
			Week:       usageOf(lastWeek[name]),
			ByProvider: byProvider(today[name], lastWeek[name]),
		})
	}
	b.describe(&status, now)
	return status
}

func (b *Budgets) Levels() []LoginLevels {
	if b == nil {
		return nil
	}
	if levels := b.levels.Load(); levels != nil {
		return *levels
	}
	return nil
}

func (b *Budgets) oldestReading(readings []LoginLevels) (oldest time.Time) {
	for _, reading := range readings {
		if len(reading.Levels) == 0 || !b.loginEnabled(reading) {
			continue
		}
		if oldest.IsZero() || reading.ReadAt.Before(oldest) {
			oldest = reading.ReadAt
		}
	}
	return oldest
}

func (b *Budgets) loginEnabled(reading LoginLevels) bool {
	return b.deps.Enabled == nil || b.deps.Enabled(reading.AuthID)
}

func (b *Budgets) allKeys(current *state, used map[string]map[string]Spend) []string {
	var names, rest []string
	for _, key := range current.block.Keys {
		names = append(names, key.Name)
	}
	if file := b.names.Load(); file != nil {
		for _, name := range file.byHash {
			rest = append(rest, name)
		}
	}
	for name := range used {
		rest = append(rest, name)
	}
	slices.Sort(rest)
	for _, name := range slices.Compact(rest) {
		if _, listed := current.keys[name]; !listed {
			names = append(names, name)
		}
	}
	return names
}

func usageOf(providers map[string]Spend) Usage {
	var sum Spend
	for _, spend := range providers {
		sum.merge(spend)
	}
	return Usage{Calls: sum.Calls, USD: sum.USD, Tokens: UsageTokens{
		Uncached:     sum.Tokens.Uncached,
		CacheRead:    sum.Tokens.CacheRead,
		CacheWrite5m: sum.Tokens.CacheWrite5m,
		CacheWrite1h: sum.Tokens.CacheWrite1h,
		Output:       sum.Tokens.Output,
		Unclassified: sum.Tokens.Unclassified,
	}}
}

func byProvider(today, week map[string]Spend) map[string]ProviderUsage {
	usage := make(map[string]ProviderUsage, len(week))
	for provider, spend := range week {
		usage[provider] = ProviderUsage{TodayUSD: today[provider].USD, WeekUSD: spend.USD}
	}
	return usage
}

func (b *Budgets) providerReports(current *state, readings []LoginLevels, used map[string]map[string]Spend, rates Rates, manager bool, now time.Time) []ProviderStatus {
	logins := map[string][]LoginStatus{}
	for _, providers := range used {
		for provider := range providers {
			if provider != "" {
				logins[provider] = []LoginStatus{}
			}
		}
	}
	for _, reading := range readings {
		if !manager {
			logins[reading.Provider] = nil
			continue
		}
		logins[reading.Provider] = append(logins[reading.Provider], b.loginReport(reading, rates))
	}
	names := make([]string, 0, len(logins))
	for provider := range logins {
		names = append(names, provider)
	}
	slices.Sort(names)
	reports := make([]ProviderStatus, 0, len(names))
	for _, provider := range names {
		report := ProviderStatus{Provider: provider, ErrorCheck: errorCheck(rates, provider), RatesSince: At(current.block.RatesCountFrom(provider)), Week: b.weekLeft(provider, readings, now)}
		if manager {
			report.Logins = logins[provider]
			if report.Logins == nil {
				report.Logins = []LoginStatus{}
			}
		}
		reports = append(reports, report)
	}
	return reports
}

func (b *Budgets) loginReport(reading LoginLevels, rates Rates) LoginStatus {
	report := LoginStatus{
		Login:   reading.Masked,
		Index:   reading.Index,
		Enabled: b.deps.Enabled == nil || b.deps.Enabled(reading.AuthID),
	}
	if reading.FreeResetsKnown {
		report.FreeResets, report.FreeResetExpiresAt = &reading.FreeResets, At(reading.FreeUntil)
	}
	for _, level := range reading.Levels {
		if level.Window == Window7d {
			used := level.Used
			report.UsedPercent, report.ResetsAt = &used, At(level.ResetsAt)
		}
	}
	if usd, known := rates.PerPercent(reading.Index, Window7d); known {
		outside := rates.OutsideUse(reading.Index)
		report.USDPerPercent, report.OutsideUse = &usd, &outside
	}
	if b.deps.SignInNeededSince != nil {
		if since, needed := b.deps.SignInNeededSince(reading.AuthID); needed {
			report.SignInNeededSince = At(since)
		}
	}
	if b.deps.HeldByProvider != nil {
		if reason, since, held := b.deps.HeldByProvider(reading.AuthID); held {
			report.ProviderHold = &ProviderHold{Reason: reason, Since: At(since)}
		}
	}
	return report
}

func nullIfNotSet(text string) **string {
	shown := &text
	if text == "" {
		shown = nil
	}
	return &shown
}

func errorCheck(rates Rates, provider string) *ErrorCheck {
	check := rates.Check(provider)
	if check == (CheckState{}) {
		return nil
	}
	report := &ErrorCheck{
		Good:         check.Good,
		Blocks:       check.Blocks,
		Needed:       check.Needed,
		Margin:       check.Margin,
		FailingSince: At(check.FailingSince),
		OutsideUse:   check.OutsideUse,
	}
	if check.MarginThatPasses > 0 {
		report.MarginThatPasses = &check.MarginThatPasses
	}
	if check.Jump != (RateJump{}) {
		report.RateJump = &check.Jump
	}
	return report
}
