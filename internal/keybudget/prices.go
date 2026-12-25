package keybudget

import (
	"cmp"
	_ "embed"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

//go:embed prices.json
var listedPrices []byte

const priceTableVersion = 1

const (
	TierFast     = "fast"
	TierPriority = "priority"
)

var tierFactors = map[[2]string]float64{
	{"claude-opus-5-5", TierFast}:  2,
	{"claude-fable-5-2", TierFast}: 2,
}

var bandEdges = [...]int64{100_000, 200_000, 272_000}

const bands = len(bandEdges) + 1

func Band(promptTokens int64) uint8 {
	for i, edge := range bandEdges {
		if promptTokens <= edge {
			return uint8(i)
		}
	}
	return uint8(len(bandEdges))
}

type Rate struct {
	Input        float64 `json:"in"`
	Output       float64 `json:"out"`
	CacheRead    float64 `json:"read"`
	CacheWrite5m float64 `json:"write_5m"`
	CacheWrite1h float64 `json:"write_1h"`
	WebSearch    float64 `json:"search,omitempty"`
}

type StepRate struct {
	Band uint8 `json:"band"`
	Rate
}

type PriceTable struct {
	Version int                   `json:"version"`
	Source  string                `json:"source"`
	ReadAt  time.Time             `json:"read_at"`
	Models  map[string][]StepRate `json:"models"`
}

type modelRates [bands]Rate

type Prices struct {
	readAt          time.Time
	cacheReadWeight float64
	models          map[string]modelRates
	overrides       map[string]config.ModelPrice
	dearest         sync.Map
	resolved        sync.Map
}

type resolvedPrice struct {
	rates modelRates
	name  string
	known bool
}

type Cost struct{ USD, MeterUSD float64 }

func NewPrices(overrides map[string]config.ModelPrice, cacheReadWeight float64) (*Prices, error) {
	return pricesFrom(listedPrices, overrides, cacheReadWeight)
}

func pricesFrom(listed []byte, overrides map[string]config.ModelPrice, cacheReadWeight float64) (*Prices, error) {
	prices := &Prices{cacheReadWeight: cacheReadWeight, models: map[string]modelRates{}, overrides: make(map[string]config.ModelPrice, len(overrides))}
	for model, price := range overrides {
		prices.overrides[modelName(model)] = price
	}
	var table PriceTable
	if err := json.Unmarshal(listed, &table); err != nil {
		return prices, fmt.Errorf("read price table: %w", err)
	}
	if table.Version != priceTableVersion || len(table.Models) == 0 {
		return prices, errors.New("price table is empty or of another version")
	}
	prices.readAt = table.ReadAt
	for id, steps := range table.Models {
		var rates modelRates
		for _, step := range steps {
			for band := int(step.Band); band < bands; band++ {
				rates[band] = step.Rate
			}
		}
		prices.models[modelName(id)] = rates
	}
	return prices, nil
}

func (p *Prices) ReadAt() time.Time { return p.readAt }

func (p *Prices) Known(provider, model string) bool { return p.resolve(provider, model).known }

func (p *Prices) Cost(provider, model string, band uint8, tier string, tokens Tokens) Cost {
	price := p.resolve(provider, model)
	rate := price.rates[min(int(band), bands-1)]
	cacheReads := float64(tokens.CacheRead) * rate.CacheRead / 1e6
	others := (float64(tokens.Uncached+tokens.Unclassified)*rate.Input +
		float64(tokens.CacheWrite5m)*rate.CacheWrite5m +
		float64(tokens.CacheWrite1h)*rate.CacheWrite1h +
		float64(tokens.Output)*rate.Output) / 1e6
	if factor, ok := tierFactors[[2]string{price.name, tier}]; ok {
		cacheReads *= factor
		others *= factor
	}
	others += float64(tokens.WebSearches) * rate.WebSearch
	return Cost{USD: others + cacheReads, MeterUSD: others + cacheReads*p.cacheReadWeight}
}

func (p *Prices) resolve(provider, model string) resolvedPrice {
	key := [2]string{provider, model}
	if cached, ok := p.resolved.Load(key); ok {
		return cached.(resolvedPrice)
	}
	price := p.lookup(model)
	override, overridden := p.override(model)
	if !price.known {
		price.rates = p.dearestOf(provider)
	}
	if overridden {
		for band := range price.rates {
			applyOverride(&price.rates[band], override)
		}
		price.known = price.known || override.Input != nil && override.Output != nil
	}
	p.resolved.Store(key, price)
	return price
}

func (p *Prices) lookup(model string) resolvedPrice {
	name := modelName(model)
	for candidate := range modelNames(model) {
		if rates, ok := p.models[candidate]; ok {
			return resolvedPrice{rates: rates, name: candidate, known: true}
		}
	}
	return resolvedPrice{name: name}
}

func (p *Prices) override(model string) (config.ModelPrice, bool) {
	for candidate := range modelNames(model) {
		if price, ok := p.overrides[candidate]; ok {
			return price, true
		}
	}
	return config.ModelPrice{}, false
}

func applyOverride(rate *Rate, price config.ModelPrice) {
	for _, field := range []struct {
		to   *float64
		from *float64
	}{
		{&rate.Input, price.Input},
		{&rate.Output, price.Output},
		{&rate.CacheRead, price.CacheRead},
		{&rate.CacheWrite5m, price.CacheWrite5m},
		{&rate.CacheWrite1h, price.CacheWrite1h},
		{&rate.WebSearch, price.WebSearch},
	} {
		if field.from != nil {
			*field.to = *field.from
		}
	}
}

var catalogs = []string{"claude", "codex", "gemini", "vertex", "aistudio", "antigravity", "kimi", "xai", "meta", "copilot"}

func (p *Prices) dearestOf(provider string) modelRates {
	if cached, ok := p.dearest.Load(provider); ok {
		return cached.(modelRates)
	}
	rates, ok := p.dearestIn(provider)
	if !ok {
		for _, catalog := range catalogs {
			if other, okOther := p.dearestIn(catalog); okOther && dearer(other, rates) {
				rates = other
			}
		}
	}
	p.dearest.Store(provider, rates)
	return rates
}

func (p *Prices) dearestIn(provider string) (rates modelRates, ok bool) {
	for _, model := range registry.GetStaticModelDefinitionsByChannel(provider) {
		if model == nil {
			continue
		}
		if price := p.lookup(model.ID); price.known && (!ok || dearer(price.rates, rates)) {
			rates, ok = price.rates, true
		}
	}
	return rates, ok
}

func dearer(a, b modelRates) bool {
	return a[0].Input+a[0].Output > b[0].Input+b[0].Output
}

func modelName(model string) string {
	model = strings.ToLower(strings.TrimSpace(model))
	model = model[strings.LastIndexByte(model, '/')+1:]
	if open := strings.IndexByte(model, '('); open > 0 {
		model = model[:open]
	}
	return strings.ReplaceAll(model, ".", "-")
}

var sameModelSuffixes = []string{
	"-minimal", "-low", "-medium", "-high", "-xhigh", "-none", "-tiered",
	"-thinking", "-non-reasoning", "-reasoning", "-latest", "-preview", "-1m", "-256k",
}

func modelNames(model string) func(yield func(string) bool) {
	return func(yield func(string) bool) {
		name := modelName(model)
		for {
			if !yield(name) || !yield(name+"-preview") {
				return
			}
			shorter := withoutDate(name)
			if shorter == name {
				i := slices.IndexFunc(sameModelSuffixes, func(suffix string) bool { return strings.HasSuffix(name, suffix) })
				if i < 0 {
					return
				}
				shorter = strings.TrimSuffix(name, sameModelSuffixes[i])
			}
			if shorter == "" {
				return
			}
			name = shorter
		}
	}
}

func withoutDate(name string) string {
	for _, digits := range [][]int{{8}, {4, 2, 2}, {4}} {
		rest, ok := name, true
		for i := len(digits) - 1; i >= 0 && ok; i-- {
			cut := len(rest) - digits[i] - 1
			ok = cut > 0 && rest[cut] == '-' && strings.Trim(rest[cut+1:], "0123456789") == ""
			if ok {
				rest = rest[:cut]
			}
		}
		if ok {
			return rest
		}
	}
	return name
}

type openRouterPricing struct {
	Prompt            string `json:"prompt"`
	Completion        string `json:"completion"`
	InputCacheRead    string `json:"input_cache_read"`
	InputCacheWrite   string `json:"input_cache_write"`
	InputCacheWrite1h string `json:"input_cache_write_1h"`
	WebSearch         string `json:"web_search"`
}

func PriceTableFromOpenRouter(list []byte, readAt time.Time) (PriceTable, error) {
	table := PriceTable{
		Version: priceTableVersion,
		Source:  "https://openrouter.ai/api/v1/models",
		ReadAt:  readAt.UTC().Truncate(time.Second),
		Models:  map[string][]StepRate{},
	}
	var decoded struct {
		Data []struct {
			ID      string `json:"id"`
			Pricing struct {
				openRouterPricing
				Overrides []struct {
					openRouterPricing
					MinPromptTokens int64 `json:"min_prompt_tokens"`
				} `json:"overrides"`
			} `json:"pricing"`
		} `json:"data"`
	}
	if err := json.Unmarshal(list, &decoded); err != nil {
		return table, fmt.Errorf("read model list: %w", err)
	}
	for _, model := range decoded.Data {
		if strings.HasPrefix(model.ID, "~") || strings.Contains(model.ID, ":") {
			continue
		}
		base, ok, err := model.Pricing.rate()
		if err != nil {
			return table, fmt.Errorf("model %s: %w", model.ID, err)
		}
		if !ok {
			continue
		}
		steps := []StepRate{{Rate: base}}
		for _, override := range model.Pricing.Overrides {
			appliesByTimeOfDay := override.MinPromptTokens <= 0
			if appliesByTimeOfDay {
				continue
			}
			rate, okRate, errRate := override.over(model.Pricing.openRouterPricing).rate()
			if errRate != nil || !okRate {
				return table, fmt.Errorf("model %s has a bad override", model.ID)
			}
			band := nearestBand(override.MinPromptTokens)
			steps = slices.DeleteFunc(steps, func(step StepRate) bool { return step.Band == band })
			steps = append(steps, StepRate{Band: band, Rate: rate})
		}
		slices.SortFunc(steps, func(a, b StepRate) int { return int(a.Band) - int(b.Band) })
		table.Models[model.ID] = steps
	}
	if len(table.Models) == 0 {
		return table, errors.New("the model list has no prices")
	}
	return table, nil
}

func nearestBand(threshold int64) uint8 {
	best, distance := 0, threshold
	for i, edge := range bandEdges {
		if away := max(edge-threshold, threshold-edge); away < distance {
			best, distance = i+1, away
		}
	}
	return uint8(best)
}

func (p openRouterPricing) over(base openRouterPricing) openRouterPricing {
	return openRouterPricing{
		Prompt:            cmp.Or(p.Prompt, base.Prompt),
		Completion:        cmp.Or(p.Completion, base.Completion),
		InputCacheRead:    cmp.Or(p.InputCacheRead, base.InputCacheRead),
		InputCacheWrite:   cmp.Or(p.InputCacheWrite, base.InputCacheWrite),
		InputCacheWrite1h: cmp.Or(p.InputCacheWrite1h, base.InputCacheWrite1h),
		WebSearch:         cmp.Or(p.WebSearch, base.WebSearch),
	}
}

func (p openRouterPricing) rate() (rate Rate, ok bool, err error) {
	perToken := func(listed ...string) float64 {
		text := cmp.Or(listed...)
		if text == "" {
			return 0
		}
		value, errParse := strconv.ParseFloat(text, 64)
		if errParse != nil || math.IsNaN(value) || math.IsInf(value, 0) {
			err = fmt.Errorf("price %q is no number", text)
			return 0
		}
		return value
	}
	perMillion := func(listed ...string) float64 { return math.Round(perToken(listed...)*1e6*1e9) / 1e9 }
	rate = Rate{
		Input:        perMillion(p.Prompt),
		Output:       perMillion(p.Completion),
		CacheRead:    perMillion(p.InputCacheRead, p.Prompt),
		CacheWrite5m: perMillion(p.InputCacheWrite, p.Prompt),
		CacheWrite1h: perMillion(p.InputCacheWrite1h, p.InputCacheWrite, p.Prompt),
		WebSearch:    perToken(p.WebSearch),
	}
	return rate, err == nil && rate.Input >= 0 && rate.Output >= 0, err
}
