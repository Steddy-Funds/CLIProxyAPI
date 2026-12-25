package keybudget

import (
	"context"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

func (b *Budgets) HandleUsage(ctx context.Context, record usage.Record) {
	if b == nil || b.state.Load() == nil {
		return
	}
	defer b.recovered("a usage record wasn't counted")
	key := auth.BudgetKeyFromContext(ctx)
	if key == "" {
		key = b.names.Load().Of(record.APIKey)
	}
	provider := record.Provider
	if record.AuthID != "" && b.deps.ProviderOf != nil {
		if own := b.deps.ProviderOf(record.AuthID); own != "" {
			provider = own
		}
	}
	tokens, prompt := tokensOf(record)
	entry := EntryKey{
		Hour:     hourOf(b.now()),
		Key:      key,
		Provider: strings.ToLower(strings.TrimSpace(provider)),
		Login:    record.AuthIndex,
		Model:    strings.TrimSpace(record.Model),
		Band:     Band(prompt),
		Tier:     tierOf(record),
	}
	b.ledger.Add(entry, tokens)
	if child := auth.ChildFromContext(ctx); child != "" {
		usd, priced := b.ledger.ListPrice(entry, tokens)
		use := ChildUse{Tokens: tokens, USD: usd}
		if !priced && tokens.used() {
			use.UnpricedModel = entry.Model
		}
		b.children.Book(child, use, b.now())
	}
}

func tokensOf(record usage.Record) (tokens Tokens, prompt int64) {
	detail := usage.EnsureTokenBreakdownForProvider(record.Detail, record.Provider, record.ExecutorType)
	used := detail.TokenBreakdown
	longWrites := min(used.Input.CacheWriteTokens, max(0, valueOf(detail.CacheCreation1hTokens)+valueOf(detail.CacheCreation12hTokens)))
	tokens = Tokens{
		Calls:        1,
		Uncached:     used.Input.UncachedTokens,
		CacheRead:    used.Input.CacheReadTokens,
		CacheWrite5m: used.Input.CacheWriteTokens - longWrites,
		CacheWrite1h: longWrites,
		Output:       used.Output.TotalTokens,
		Unclassified: used.UnclassifiedTokens,
		WebSearches:  max(0, valueOf(detail.WebSearchRequests)),
	}
	if record.Failed {
		tokens.Failed = 1
	}
	return tokens, used.Input.TotalTokens
}

func tierOf(record usage.Record) string {
	if strings.EqualFold(strings.TrimSpace(record.Detail.Speed), TierFast) {
		return TierFast
	}
	tier := record.ResponseServiceTier
	if tier == "" {
		tier = record.EffectiveServiceTier
	}
	if strings.EqualFold(strings.TrimSpace(tier), TierPriority) {
		return TierPriority
	}
	return ""
}

func valueOf(number *int64) int64 {
	if number == nil {
		return 0
	}
	return *number
}
