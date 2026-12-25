package keybudget

import (
	"math"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

const openRouterList = `{"data":[
{"id":"anthropic/claude-opus-5.5","pricing":{"prompt":"0.000004","completion":"0.00002","web_search":"0.01","input_cache_read":"0.0000002","input_cache_write":"0.000005","input_cache_write_1h":"0.000008"}},
{"id":"anthropic/claude-opus-5.5:batch","pricing":{"prompt":"0.000002","completion":"0.00001"}},
{"id":"~anthropic/claude-opus-latest","pricing":{"prompt":"0.000001","completion":"0.000001"}},
{"id":"openrouter/auto","pricing":{"prompt":"-1","completion":"-1"}},
{"id":"openai/gpt-5.5","pricing":{"prompt":"0.000005","completion":"0.00003","input_cache_read":"0.0000005","overrides":[{"min_prompt_tokens":272000,"prompt":"0.00001","completion":"0.000045","input_cache_read":"0.000001"}]}},
{"id":"vendor/free-cache","pricing":{"prompt":"0.000001","completion":"0.000002","input_cache_read":"0"}},
{"id":"vendor/by-hour","pricing":{"prompt":"0.0000001","completion":"0.0000002","overrides":[{"start_hour":1,"prompt":"0.00009"}]}},
{"id":"vendor/odd-step","pricing":{"prompt":"0.000001","completion":"0.000002","overrides":[{"min_prompt_tokens":128000,"prompt":"0.000002"}]}},
{"id":"vendor/no-cache-price","pricing":{"prompt":"0.00003","completion":"0.00018","overrides":[{"min_prompt_tokens":272000,"prompt":"0.00006","completion":"0.00027"}]}}
]}`

func testPrices(t testing.TB, overrides map[string]config.ModelPrice) *Prices {
	t.Helper()
	table, err := PriceTableFromOpenRouter([]byte(openRouterList), time.Unix(1_800_000_000, 0))
	if err != nil {
		t.Fatal(err)
	}
	listed, err := json.Marshal(table)
	if err != nil {
		t.Fatal(err)
	}
	prices, err := pricesFrom(listed, overrides, everyCacheReadCounts)
	if err != nil {
		t.Fatal(err)
	}
	return prices
}

func closeTo(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestListLeavesOutVariantsAliasesAndRouters(t *testing.T) {
	table, err := PriceTableFromOpenRouter([]byte(openRouterList), time.Unix(1_800_000_000, 0))
	if err != nil {
		t.Fatal(err)
	}
	if len(table.Models) != 6 {
		t.Errorf("models: %v", table.Models)
	}
	if steps := table.Models["vendor/by-hour"]; len(steps) != 1 || steps[0].Input != 0.1 {
		t.Errorf("a price by time of day was taken: %v", steps)
	}
	if steps := table.Models["vendor/odd-step"]; len(steps) != 2 || steps[1].Band != Band(100_001) {
		t.Errorf("128k didn't go to the nearest band: %v", steps)
	}
	for _, bad := range []string{`{`, `{"data":[]}`, `{"data":[{"id":"a","pricing":{"prompt":"x","completion":"1"}}]}`} {
		if _, err = PriceTableFromOpenRouter([]byte(bad), time.Now()); err == nil {
			t.Errorf("%s was taken", bad)
		}
	}
}

func TestCostIsDollarsPerMillionTokensOfEachClass(t *testing.T) {
	prices := testPrices(t, nil)
	const million = 1_000_000
	for name, test := range map[string]struct {
		tokens Tokens
		want   float64
	}{
		"uncached":                       {Tokens{Uncached: million}, 4},
		"unclassified costs as uncached": {Tokens{Unclassified: million}, 4},
		"cache read":                     {Tokens{CacheRead: million}, 0.2},
		"cache write 5m":                 {Tokens{CacheWrite5m: million}, 5},
		"cache write 1h":                 {Tokens{CacheWrite1h: million}, 8},
		"output":                         {Tokens{Output: million}, 20},
		"web searches":                   {Tokens{WebSearches: 3}, 0.03},
	} {
		if got := prices.Cost("claude", "claude-opus-5-5", 0, "", test.tokens).USD; !closeTo(got, test.want) {
			t.Errorf("%s: %v, want %v", name, got, test.want)
		}
	}
}

func TestPromptOfAThresholdsSizeIsStillInTheBandBelow(t *testing.T) {
	for prompt, want := range map[int64]uint8{0: 0, 100_000: 0, 100_001: 1, 200_000: 1, 200_001: 2, 272_000: 2, 272_001: 3} {
		if got := Band(prompt); got != want {
			t.Errorf("Band(%d) = %d, want %d", prompt, got, want)
		}
	}
	prices := testPrices(t, nil)
	tokens := Tokens{Uncached: 1_000_000, Output: 1_000_000}
	if below, above := prices.Cost("codex", "gpt-5.5", Band(272_000), "", tokens).USD, prices.Cost("codex", "gpt-5.5", Band(272_001), "", tokens).USD; !closeTo(below, 35) || !closeTo(above, 55) {
		t.Errorf("below %v, above %v", below, above)
	}
}

func TestAPromptBandWithoutACachePriceChargesItsOwnInputPrice(t *testing.T) {
	table, err := PriceTableFromOpenRouter([]byte(openRouterList), time.Unix(1_800_000_000, 0))
	if err != nil {
		t.Fatal(err)
	}
	steps := table.Models["vendor/no-cache-price"]
	if len(steps) != 2 {
		t.Fatalf("steps: %v", steps)
	}
	for i, input := range []float64{30, 60} {
		if step := steps[i]; step.Input != input || step.CacheRead != input || step.CacheWrite5m != input || step.CacheWrite1h != input {
			t.Errorf("step %d: %+v, want %v for each class of the prompt", i, step, input)
		}
	}
	if free := table.Models["vendor/free-cache"][0]; free.CacheRead != 0 || free.CacheWrite5m != 1 {
		t.Errorf("cache reads listed as free: %+v", free)
	}
	long := table.Models["vendor/odd-step"][1]
	if long.CacheRead != 2 || long.Output != 2 {
		t.Errorf("an output price the band leaves out: %+v", long)
	}
}

func TestFastModeDoublesOnlyTheModelsThatChargeForIt(t *testing.T) {
	prices, err := NewPrices(nil, everyCacheReadCounts)
	if err != nil {
		t.Fatal(err)
	}
	tokens := Tokens{Uncached: 1000, Output: 1000}
	for model, factor := range map[string]float64{"claude-opus-5-5": 2, "claude-fable-5-2": 2, "claude-opus-5-6": 1, "claude-sonnet-5-6": 1} {
		listed := prices.Cost("claude", model, 0, "", tokens).USD
		if fast := prices.Cost("claude", model, 0, TierFast, tokens).USD; listed <= 0 || !closeTo(fast, factor*listed) {
			t.Errorf("%s: %v fast, %v listed", model, fast, listed)
		}
	}
	searches := Tokens{WebSearches: 1}
	if prices.Cost("claude", "claude-opus-5-5", 0, TierFast, searches).USD != prices.Cost("claude", "claude-opus-5-5", 0, "", searches).USD {
		t.Error("fast mode doubled a web search")
	}
	if prices.Cost("codex", "gpt-5.5", 0, TierPriority, tokens).USD != prices.Cost("codex", "gpt-5.5", 0, "", tokens).USD {
		t.Error("priority has a price the list doesn't give")
	}
}

func TestNamesOfOneModel(t *testing.T) {
	prices := testPrices(t, nil)
	for _, model := range []string{
		"claude-opus-5-5", "claude-opus-5.5", "Claude-Opus-5-5", "anthropic/claude-opus-5.5", "claude-opus-5-5-high",
		"claude-opus-5-5-20260101", "claude-opus-5-5-2026-01-01", "claude-opus-5-5(high)", "claude-opus-5-5-thinking", "gpt-5.5-xhigh",
	} {
		if !prices.Known("claude", model) {
			t.Errorf("%s has no price", model)
		}
	}
	for _, model := range []string{"claude-opus-5-5-mini", "claude-opus-5", "gpt-5.5-pro", ""} {
		if prices.Known("claude", model) {
			t.Errorf("%q has the price of another model", model)
		}
	}
}

func TestUnknownModelCostsTheDearestOfItsProvider(t *testing.T) {
	prices, err := NewPrices(nil, everyCacheReadCounts)
	if err != nil {
		t.Fatal(err)
	}
	tokens := Tokens{Uncached: 1_000_000, Output: 1_000_000}
	unknown := prices.Cost("claude", "claude-made-up-9", 0, "", tokens).USD
	for _, model := range registry.GetStaticModelDefinitionsByChannel("claude") {
		if cost := prices.Cost("claude", model.ID, 0, "", tokens).USD; cost > unknown {
			t.Errorf("%s costs %v, the unknown model %v", model.ID, cost, unknown)
		}
	}
	if prices.Known("claude", "claude-made-up-9") || unknown <= 0 {
		t.Errorf("unknown model: %v", unknown)
	}
	if elsewhere := prices.Cost("some-plugin", "made-up", 0, "", tokens).USD; elsewhere < unknown {
		t.Errorf("an unknown provider costs %v, less than claude's %v", elsewhere, unknown)
	}
}

func TestBlocksPriceReplacesTheListsInEveryBand(t *testing.T) {
	number := func(n float64) *float64 { return &n }
	prices := testPrices(t, map[string]config.ModelPrice{
		"gpt-5.5":  {Input: number(1)},
		"new-one":  {Input: number(2), Output: number(3)},
		"free-one": {Input: number(0), Output: number(0), CacheRead: number(0), CacheWrite5m: number(0), CacheWrite1h: number(0), WebSearch: number(0)},
	})
	tokens := Tokens{Uncached: 1_000_000, Output: 1_000_000}
	if got := prices.Cost("codex", "gpt-5.5", 3, "", tokens).USD; !closeTo(got, 1+45) {
		t.Errorf("one rate given: %v", got)
	}
	if got := prices.Cost("codex", "new-one", 0, "", tokens).USD; !closeTo(got, 5) || !prices.Known("codex", "new-one") {
		t.Errorf("a model only the block has: %v", got)
	}
	if got := prices.Cost("codex", "free-one", 0, "", tokens).USD; got != 0 || !prices.Known("codex", "free-one") {
		t.Errorf("a price of zero: %v", got)
	}
}

func TestShippedPricesCoverTheCatalogs(t *testing.T) {
	prices, err := NewPrices(nil, everyCacheReadCounts)
	if err != nil {
		t.Fatal(err)
	}
	if prices.ReadAt().IsZero() {
		t.Error("the prices have no date")
	}
	for _, provider := range []string{"claude", "codex"} {
		for _, model := range registry.GetStaticModelDefinitionsByChannel(provider) {
			if !prices.Known(provider, model.ID) {
				t.Logf("%s %s has no price of its own", provider, model.ID)
			}
		}
	}
	for provider, model := range map[string]string{"claude": "claude-opus-5-6", "codex": "gpt-5.5", "gemini": "gemini-3.1-pro-preview", "kimi": "kimi-k2.5", "xai": "grok-4.3"} {
		if !prices.Known(provider, model) {
			t.Errorf("%s has no price", model)
		}
	}
}

func TestUnreadablePriceTableStillAnswers(t *testing.T) {
	for _, listed := range []string{"", "{", `{"version":9,"models":{"a":[]}}`} {
		prices, err := pricesFrom([]byte(listed), nil, everyCacheReadCounts)
		if err == nil {
			t.Errorf("%q was taken", listed)
		}
		if cost := prices.Cost("claude", "claude-opus-5-5", 9, TierFast, Tokens{Output: 1}).USD; cost != 0 {
			t.Errorf("cost %v without a table", cost)
		}
	}
}
