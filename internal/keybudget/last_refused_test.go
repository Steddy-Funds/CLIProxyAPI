package keybudget

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func (b *gateBench) asks(t *testing.T, key, model, provider string, now time.Time) {
	t.Helper()
	view, denied := b.gate.Admit(key, model, []string{provider}, now)
	view.End()
	if denied == nil {
		t.Errorf("%s was served %s", key, model)
	}
}

func (b *gateBench) lastRefused(key string, now time.Time) []LastRefused {
	status := Status{Keys: []KeyStatus{{Key: key}}}
	b.gate.Describe(&status, now)
	return status.Keys[0].LastRefused
}

func askedFor(refusals []LastRefused) (models []string) {
	for _, refusal := range refusals {
		models = append(models, refusal.Model)
	}
	return models
}

func refusingBench(t *testing.T, enforce string) *gateBench {
	t.Helper()
	bench := newGateBench(gateKey("prod", "free"), gateKey("swarm", "limited"), gateKey("helper", "limited"), gateKey("long", "spare"))
	bench.block.Enforce = enforce
	bench.restart().read(gateNoon, halfUsed("a", "claude"), halfUsed("b", "codex"))
	if enforce == config.KeyBudgetEnforceOn {
		bench.setPot("claude", 0, gateNoon)
		bench.setPot("codex", 0, gateNoon)
	}
	return bench
}

func TestTwoCallersOfAKeySeeTheRefusalOfTheirOwnModel(t *testing.T) {
	bench := refusingBench(t, config.KeyBudgetEnforceOn)
	models := []string{"claude-opus-5-5", "claude-haiku-5-5"}
	start := make(chan struct{})
	var all sync.WaitGroup
	for caller := range fiftyCallers {
		all.Go(func() {
			<-start
			bench.asks(t, "swarm", models[caller%len(models)], "claude", gateNoon.Add(time.Duration(caller)*time.Millisecond))
			bench.lastRefused("swarm", gateNoon.Add(time.Second))
		})
	}
	close(start)
	all.Wait()

	refusals := bench.lastRefused("swarm", gateNoon.Add(time.Second))
	if newestFirst := []string{models[1], models[0]}; !slices.Equal(askedFor(refusals), newestFirst) {
		t.Fatalf("%+v, want %v", refusals, newestFirst)
	}
	for _, refusal := range refusals {
		if refusal.Provider != "claude" || refusal.Reason != auth.BudgetReasonPace || !refusal.At.Equal(gateNoon) || !refusal.RetryAt.After(gateNoon) {
			t.Errorf("%+v", refusal)
		}
	}
	if others := bench.lastRefused("helper", gateNoon); others == nil || len(others) > 0 {
		t.Errorf("another key's line: %+v", others)
	}
}

func TestTheSameModelOnTwoProvidersHasTwoEntriesAndEachItsLatest(t *testing.T) {
	bench := refusingBench(t, config.KeyBudgetEnforceOn)
	for minute, provider := range []string{"claude", "codex", "claude"} {
		bench.asks(t, "swarm", "house-model", provider, gateNoon.Add(time.Duration(minute)*time.Minute))
	}
	refusals := bench.lastRefused("swarm", gateNoon.Add(3*time.Minute))
	if len(refusals) != 2 || refusals[0].Provider != "claude" || !refusals[0].At.Equal(gateNoon.Add(2*time.Minute)) || refusals[1].Provider != "codex" {
		t.Errorf("%+v", refusals)
	}
}

func TestOnlyWhatTheClientIsRefusedIsALastRefusal(t *testing.T) {
	bench := refusingBench(t, config.KeyBudgetEnforceOn)
	bench.setPot("codex", 100, gateNoon)
	view, denied := bench.gate.Admit("swarm", "claude-opus-5-5", []string{"claude", "codex"}, gateNoon)
	view.End()
	passedOver := view.RefusedProviders["claude"]
	if denied != nil || passedOver == nil {
		t.Fatalf("%+v %v", view, denied)
	}
	if refusals := bench.lastRefused("swarm", gateNoon); len(refusals) > 0 {
		t.Errorf("a route that goes on: %+v", refusals)
	}

	who := bench.gate.policy.standing("swarm")
	both := []string{"claude", "codex"}
	bench.gate.report(who, "claude-opus-5-5", both, errors.New("the upstream failed"), gateNoon)
	bench.gate.report(who, "claude-opus-5-5", both, &auth.Error{HTTPStatus: 429, Message: "used up"}, gateNoon)
	if refusals := bench.lastRefused("swarm", gateNoon); len(refusals) > 0 {
		t.Errorf("a failure the budget has no part in: %+v", refusals)
	}
	bench.gate.report(who, "claude-opus-5-5", both, fmt.Errorf("every step: %w", passedOver), gateNoon)
	if refusals := bench.lastRefused("swarm", gateNoon); !slices.Equal(askedFor(refusals), []string{"claude-opus-5-5"}) {
		t.Errorf("a route that ends in the refusal: %+v", refusals)
	}
}

func TestANitroKeysRefusalIsListedAndItsEmptyLoginsAreRefilled(t *testing.T) {
	refill := newRedeemBench(t)
	refill.at(gateNoon)
	refill.poll()
	bench := newGateBench(gateKey("sprint", config.KeyBudgetModeNitro))
	bench.read(gateNoon, halfUsed("a", "claude"))
	bench.gate.RefillWith(refill.redeemer)
	who := bench.gate.policy.standing("sprint")
	ends := func(asked string, err error) {
		bench.gate.report(who, asked, []string{"claude"}, err, gateNoon)
		refill.redeemer.tasks.Wait()
	}

	held := refusalOf(who, "claude", auth.BudgetReasonHold, gateNoon.Add(time.Hour), gateNoon)
	ends("claude-opus-5-5", held)
	refill.wantRedeemed("the budget refused")
	listed := func(when string) {
		t.Helper()
		if refusals := bench.lastRefused("sprint", gateNoon); len(refusals) != 1 || refusals[0].Model != "claude-opus-5-5" || refusals[0].Reason != auth.BudgetReasonHold {
			t.Errorf("%s: %+v", when, refusals)
		}
	}
	listed("the budget refused")

	ends("claude-haiku-5-5", noLoginLeft)
	refill.wantRedeemed("no login had quota left", "a")
	listed("no login had quota left")
}

type usedUpUntil struct {
	provider string
	opens    time.Time
}

func (usedUpUntil) Error() string { return "every login has used up its limit" }

func (u usedUpUntil) UsedUp() (string, time.Time, bool) {
	return u.provider, u.opens, !u.opens.IsZero()
}

func TestACallThatFoundEveryLoginUsedUpIsListedAsEmpty(t *testing.T) {
	opens := gateNoon.Add(30 * time.Hour)
	for _, enforce := range []string{config.KeyBudgetEnforceOff, config.KeyBudgetEnforceOn} {
		for _, key := range []string{"prod", "helper", "nobody-listed"} {
			bench := refusingBench(t, enforce)
			if enforce == config.KeyBudgetEnforceOn {
				bench.setPot("codex", 100, gateNoon)
			}
			fails := func(asked string, err error) {
				t.Helper()
				view, denied := bench.gate.Admit(key, asked, []string{"codex"}, gateNoon)
				if denied != nil {
					t.Fatalf("enforce %s, %s: %v", enforce, key, denied)
				}
				view.ReportFailure(fmt.Errorf("the call: %w", err), gateNoon)
			}
			fails("needs-a-sign-in", usedUpUntil{provider: "codex"})
			fails("upstream-is-down", errors.New("the upstream failed"))
			fails("gpt-6.2-sol", usedUpUntil{"codex", opens})
			refusals := bench.lastRefused(key, gateNoon)
			want := LastRefused{Provider: "codex", Model: "gpt-6.2-sol", Reason: auth.BudgetReasonEmpty, At: *At(gateNoon), RetryAt: *At(opens)}
			if !slices.Equal(refusals, []LastRefused{want}) {
				t.Errorf("enforce %s, %s: %+v", enforce, key, refusals)
			}
		}
	}
}

func TestTheLatestOfABudgetRefusalAndAnEmptyOneStays(t *testing.T) {
	bench := refusingBench(t, config.KeyBudgetEnforceOn)
	who := bench.gate.policy.standing("swarm")
	reason := func(at time.Time) string {
		refusals := bench.lastRefused("swarm", at)
		if len(refusals) != 1 {
			t.Fatalf("%+v", refusals)
		}
		return refusals[0].Reason
	}
	bench.asks(t, "swarm", "gpt-6.2-sol", "codex", gateNoon)
	later := gateNoon.Add(time.Minute)
	bench.gate.report(who, "gpt-6.2-sol", []string{"codex"}, usedUpUntil{"codex", gateNoon.Add(time.Hour)}, later)
	if got := reason(later); got != auth.BudgetReasonEmpty {
		t.Errorf("used up after a budget refusal: %s", got)
	}
	latest := later.Add(time.Minute)
	bench.asks(t, "swarm", "gpt-6.2-sol", "codex", latest)
	if got := reason(latest); got != auth.BudgetReasonPace {
		t.Errorf("a budget refusal after it: %s", got)
	}
}

func TestLastRefusedIsNullOnlyWithoutABlock(t *testing.T) {
	line := func(refusals []LastRefused) string {
		raw, err := json.Marshal(KeyStatus{LastRefused: refusals})
		if err != nil {
			t.Fatal(err)
		}
		var shown struct {
			LastRefused json.RawMessage `json:"last_refused"`
		}
		if err = json.Unmarshal(raw, &shown); err != nil {
			t.Fatal(err)
		}
		return string(shown.LastRefused)
	}
	if got := line(nil); got != "null" {
		t.Errorf("without a block: %s", got)
	}
	off := refusingBench(t, config.KeyBudgetEnforceOff)
	for key, want := range map[string]string{"prod": "[]", "swarm": "[]", "long": "[]"} {
		if got := line(off.lastRefused(key, gateNoon)); got != want {
			t.Errorf("enforce off, %s: %s, want %s", key, got, want)
		}
	}
	off.asks(t, "long", "claude-opus-5-5", "claude", gateNoon)
	want := `[{"provider":"claude","model":"claude-opus-5-5","reason":"spare","at":"2026-12-25T17:00:00Z","retry_at":"2026-12-25T18:00:00Z"}]`
	if got := line(off.lastRefused("long", gateNoon)); got != want {
		t.Errorf("enforce off, a refused spare key: %s", got)
	}
	if got := line(refusingBench(t, config.KeyBudgetEnforceOn).lastRefused("prod", gateNoon)); got != "[]" {
		t.Errorf("enforce on, never refused: %s", got)
	}
}

func TestLastRefusalsEndWithTheHourAndWithARestart(t *testing.T) {
	bench := refusingBench(t, config.KeyBudgetEnforceOn)
	bench.asks(t, "swarm", "first", "claude", gateNoon)
	bench.asks(t, "swarm", "second", "claude", gateNoon.Add(time.Minute))
	almost := gateNoon.Add(time.Hour - time.Second)
	if refusals := bench.lastRefused("swarm", almost); !slices.Equal(askedFor(refusals), []string{"second", "first"}) {
		t.Errorf("within the hour: %+v", refusals)
	}
	if refusals := bench.lastRefused("swarm", gateNoon.Add(time.Hour)); !slices.Equal(askedFor(refusals), []string{"second"}) {
		t.Errorf("an hour after the first: %+v", refusals)
	}
	bench.gate.SaveBeforeShutdown(almost)
	if refusals := bench.restart().lastRefused("swarm", almost); refusals == nil || len(refusals) > 0 {
		t.Errorf("after a restart: %+v", refusals)
	}
}

func TestAClientsModelNameCantGrowTheList(t *testing.T) {
	bench := refusingBench(t, config.KeyBudgetEnforceOn)
	for _, nameless := range []string{"", "  ", "\n\t\x00", "\u200b"} {
		bench.asks(t, "swarm", nameless, "claude", gateNoon)
	}
	if refusals := bench.lastRefused("swarm", gateNoon); len(refusals) > 0 {
		t.Errorf("without a model: %+v", refusals)
	}
	for asked, want := range map[string]string{
		"gpt\n-6\x1b[31m.2\u202e": "gpt-6[31m.2",
		strings.Repeat("é", 4000): strings.Repeat("é", longestAskedModel),
		"broken\xff":              "broken\uFFFD",
	} {
		bench.restart().asks(t, "long", asked, "claude", gateNoon)
		if got := askedFor(bench.lastRefused("long", gateNoon)); !slices.Equal(got, []string{want}) {
			t.Errorf("%.20q is shown as %q", asked, got)
		}
	}

	bench.restart()
	for i := range 3 * mostLastRefused {
		bench.asks(t, "long", fmt.Sprint("model-", i), "claude", gateNoon.Add(time.Duration(i)*time.Second))
	}
	refusals := bench.lastRefused("long", gateNoon.Add(3*mostLastRefused*time.Second))
	if len(refusals) != mostLastRefused || refusals[0].Model != fmt.Sprint("model-", 3*mostLastRefused-1) || refusals[mostLastRefused-1].Model != fmt.Sprint("model-", 2*mostLastRefused) {
		t.Errorf("%d entries: %v", len(refusals), askedFor(refusals))
	}
}

func TestOnlyARefusalWaitsForTheLastRefusals(t *testing.T) {
	bench := refusingBench(t, config.KeyBudgetEnforceOn)
	bench.setPot("codex", 100, gateNoon)
	bench.gate.lastRefused.mu.Lock()
	defer bench.gate.lastRefused.mu.Unlock()
	served := make(chan struct{})
	go func() {
		defer close(served)
		for _, key := range []string{"prod", "swarm"} {
			view, denied := bench.gate.Admit(key, "gpt-6.2-sol", []string{"codex", "claude"}, gateNoon)
			view.End()
			if denied != nil {
				t.Errorf("%s: %v", key, denied)
			}
		}
	}()
	select {
	case <-served:
	case <-time.After(10 * time.Second):
		t.Fatal("a call without a refusal waits for the list")
	}
}
