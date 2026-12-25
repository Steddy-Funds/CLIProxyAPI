package keybudget

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

const fiftyCallers = 50

var gateNoon = time.Date(2026, 12, 25, 17, 0, 0, 0, time.UTC)

func halfUsed(id, provider string) gateLogin {
	return gateLogin{id: id, provider: provider, used: 50, resets: gateNoon.Add(4 * 24 * time.Hour), rate: 10}
}

func servedTogether(bench *gateBench, key string, provider func(caller int) string) []auth.View {
	var mu sync.Mutex
	var served []auth.View
	var all sync.WaitGroup
	start := make(chan struct{})
	for caller := range fiftyCallers {
		all.Go(func() {
			<-start
			if view, denied := bench.gate.Admit(key, "made-up", []string{provider(caller)}, gateNoon); denied == nil {
				mu.Lock()
				served = append(served, view)
				mu.Unlock()
			}
		})
	}
	close(start)
	all.Wait()
	return served
}

func onlyClaude(int) string { return "claude" }

func TestSpareCallsAtOnceStopAtTheKeepLine(t *testing.T) {
	bench := newGateBench(gateKey("prod", "free", "claude", 10.0, 0.0), gateKey("swarm", "limited"), gateKey("long", "spare"))
	const keepUSD, callUSD = 40, 2
	bench.ledger.recent["long"] = callUSD
	bench.controls.spare = func(provider string, now time.Time) bool {
		return bench.gate.Pot(provider, now).USD > keepUSD
	}
	bench.read(gateNoon, halfUsed("a", "claude"))
	bench.setPot("claude", keepUSD+5*callUSD, gateNoon)
	served := servedTogether(bench, "long", onlyClaude)
	if len(served) != 5 {
		t.Errorf("%d of %d calls were served, and 5 fit above the keep line", len(served), fiftyCallers)
	}
	for _, view := range served {
		view.End()
	}
	if usd := bench.gate.Pot("claude", gateNoon).USD; !near2(usd, keepUSD+5*callUSD, 1e-6) {
		t.Errorf("the pot has %v after every call ended", usd)
	}
}

func TestCallsAtOnceShareTheLastDollars(t *testing.T) {
	for name, test := range map[string]struct {
		potUSD, extraUSD float64
		provider         func(int) string
		most             int
	}{
		"of the pot":                  {potUSD: 6, provider: onlyClaude, most: 3},
		"of the extras":               {extraUSD: 6, provider: onlyClaude, most: 3},
		"of the extras of two logins": {extraUSD: 6, provider: func(i int) string { return []string{"claude", "codex"}[i%2] }, most: 3},
	} {
		t.Run(name, func(t *testing.T) {
			bench := newGateBench(gateKey("prod", "free"), gateKey("swarm", "limited"))
			bench.ledger.recent["swarm"] = 2
			bench.controls.extra = test.extraUSD
			bench.read(gateNoon, halfUsed("a", "claude"), halfUsed("b", "codex"))
			bench.setPot("claude", test.potUSD, gateNoon)
			bench.setPot("codex", 0, gateNoon)
			if served := servedTogether(bench, "swarm", test.provider); len(served) != test.most {
				t.Errorf("%d calls were served on dollars for %d", len(served), test.most)
			}
		})
	}
}

func TestThePotCountsMeteredDollarsAndAGuaranteeListedOnes(t *testing.T) {
	bench := newGateBench(gateKey("prod", "free", "claude", 30.0, 0.0), gateKey("swarm", "limited"), gateKey("team", "limited", "claude", 10.0, 0.0))
	bench.ledger.cacheReadsCountHalf = true
	bench.read(gateNoon, halfUsed("a", "claude"))
	bench.setPot("claude", 50, gateNoon)
	spent := func(key string, usd float64) float64 {
		before := bench.gate.Pot("claude", gateNoon)
		bench.ledger.spend(key, "claude", usd, gateNoon)
		bench.gate.write("claude", gateNoon)
		return before.USD - bench.gate.Pot("claude", gateNoon).USD
	}
	if paid := spent("swarm", 8); !near2(paid, 4, 1e-6) {
		t.Errorf("8 listed dollars, half of them metered, cost the pot %v", paid)
	}
	if last := bench.gate.Pot("claude", gateNoon).LimitedUSDLastHour; !near2(last, 4, 1e-6) {
		t.Errorf("the last hour shows %v", last)
	}
	if paid := spent("team", 10); paid != 0 {
		t.Errorf("a key inside its guarantee cost the pot %v", paid)
	}
	if paid := spent("team", 6); !near2(paid, 3, 1e-6) {
		t.Errorf("6 listed dollars past the guarantee cost the pot %v", paid)
	}
	spent("prod", 12)
	guarantees := bench.gate.read("claude", gateNoon).guarantees
	if left := guarantees[0].leftToday(); left != 18 {
		t.Errorf("12 listed dollars leave %v of a guarantee of 30", left)
	}
}

func TestALoginThatIsSwitchedOffLeavesTheHoldAtTheNextRequest(t *testing.T) {
	bench := newGateBench(gateKey("prod", "free", "claude", 30.0, 0.0), gateKey("me", "free", "claude", 20.0, 0.0), gateKey("swarm", "limited"), gateKey("visitor", "free"))
	far, near, refillable := halfUsed("far", "claude"), halfUsed("near", "claude"), halfUsed("refillable", "claude")
	near.resets, refillable.free = far.resets.Add(-24*time.Hour), 1
	logins := []gateLogin{far, near, refillable}
	bench.read(gateNoon, logins...)
	holds := func() (ids []string) {
		for _, login := range bench.gate.read("claude", gateNoon).logins {
			if login.week.heldAll() > 0 {
				ids = append(ids, login.authID)
			}
		}
		return ids
	}
	firstKeyIsServed := func() {
		t.Helper()
		if view, reason := bench.serves("prod", "claude", gateNoon); reason != "" || len(view.Withheld)+len(view.RefusedProviders) > 0 {
			t.Errorf("the first key meets a rule: %q %+v", reason, view)
		}
	}
	paceOfAll := bench.gate.Pot("claude", gateNoon).PaceUSDPerHour
	for _, step := range []struct {
		id    string
		off   bool
		holds string
	}{
		{"far", true, "near"}, {"refillable", true, "near"}, {"near", true, ""},
		{"near", false, "near"}, {"refillable", false, "near"}, {"far", false, "far"},
	} {
		bench.disable(step.id, step.off)
		firstKeyIsServed()
		if got := strings.Join(holds(), " "); got != step.holds {
			t.Errorf("%s switched off: %v. The hold is on %q, want %q", step.id, step.off, got, step.holds)
		}
	}
	if pace := bench.gate.Pot("claude", gateNoon).PaceUSDPerHour; pace != paceOfAll {
		t.Errorf("with every login back the pace is %v, not %v", pace, paceOfAll)
	}

	bench.disable("far", true)
	bench.disable("near", true)
	bench.disable("refillable", true)
	if _, reason := bench.serves("swarm", "claude", gateNoon); reason != "" {
		t.Errorf("with every login off the budget refuses with %q in place of today's error", reason)
	}
}

func TestGuaranteesAboveThePoolAreFilledInOrderAndShown(t *testing.T) {
	bench := newGateBench(gateKey("prod", "free", "claude", 100.0, 0.0), gateKey("me", "free", "claude", 100.0, 0.0), gateKey("swarm", "limited"))
	full := func(id string) gateLogin {
		return gateLogin{id: id, provider: "claude", resets: gateNoon.Add(7 * 24 * time.Hour), rate: 10}
	}
	bench.read(gateNoon, full("a"), full("b"))
	problem := func() bool {
		var status Status
		bench.gate.Describe(&status, gateNoon)
		for _, p := range status.Problems {
			if p.Code == "guarantees_over_pool" {
				return true
			}
		}
		return false
	}
	bench.gate.Refresh(gateNoon)
	if problem() {
		t.Error("a pool that covers every guarantee is shown as a problem")
	}
	bench.disable("b", true)
	bench.gate.Refresh(gateNoon)
	if !problem() {
		t.Error("a pool too small for the guarantees isn't shown")
	}
	unrated := full("b")
	unrated.rate = 0
	bench.disable("b", false)
	bench.read(gateNoon, full("a"), unrated)
	bench.gate.Refresh(gateNoon)
	if problem() {
		t.Error("a pool nobody can size is still shown as too small")
	}
	bench.read(gateNoon, full("a"), full("b"))
	bench.disable("b", true)
	b := bench.gate.read("claude", gateNoon)
	if !problem() {
		t.Error("a pool too small for the guarantees isn't shown")
	}
	if b.short[0] >= b.short[1] {
		t.Errorf("short by %v: the first key goes first", b.short)
	}
	if _, reason := bench.serves("swarm", "claude", gateNoon); reason != auth.BudgetReasonHold {
		t.Errorf("the limits are gone: %q", reason)
	}
	bench.disable("b", false)
	bench.gate.Refresh(gateNoon)
	if problem() {
		t.Error("the problem stays after the login is back")
	}
}

func TestAnEmptyLoginThatIsStillOwedRefusesWithAHoldUntilItsReset(t *testing.T) {
	bench := newGateBench(gateKey("prod", "free", "claude", 10.0, 0.0), gateKey("swarm", "limited"), gateKey("visitor", "free"))
	empty := halfUsed("a", "claude")
	empty.used = 100
	bench.read(gateNoon, empty)
	if _, denied := bench.gate.Admit("swarm", "made-up", []string{"claude"}, gateNoon); denied == nil || denied.Reason != auth.BudgetReasonHold || !denied.RetryAt.Equal(empty.resets) {
		t.Errorf("a limited key: %+v", denied)
	}
	view, _ := bench.gate.Admit("visitor", "made-up", []string{"claude"}, gateNoon)
	if held := view.Withheld["a"]; held == nil || held.Reason != auth.BudgetReasonHold || !held.RetryAt.Equal(empty.resets) {
		t.Errorf("a key without a guarantee: %+v", held)
	}
}

func TestALoginsEmailNeverLeavesTheGate(t *testing.T) {
	const email = "someone.private@example.com"
	var logged bytes.Buffer
	logger := log.StandardLogger()
	output, level := logger.Out, logger.Level
	log.SetOutput(&logged)
	log.SetLevel(log.TraceLevel)
	defer func() { log.SetOutput(output); log.SetLevel(level) }()

	bench := newGateBench(gateKey("prod", "free", "claude", 900.0, 0.0), gateKey("me", "free", "claude", 900.0, 0.0), gateKey("swarm", "limited"), gateKey("visitor", "free"), gateKey("long", "spare"))
	login := halfUsed("claude-"+email+".json", "claude")
	bench.read(gateNoon, login)
	bench.gate.mu.Lock()
	bench.gate.levels[0].Index = "7"
	bench.gate.mu.Unlock()
	bench.rates.perWeek["7"] = 10

	var shown bytes.Buffer
	for _, key := range []string{"me", "swarm", "visitor", "long"} {
		view, denied := bench.gate.Admit(key, "made-up", []string{"claude"}, gateNoon)
		for _, held := range view.Withheld {
			denied = held
		}
		if denied == nil {
			t.Fatalf("%s isn't refused", key)
		}
		answer := httptest.NewRecorder()
		auth.WriteGatewayRefusal(answer, httptest.NewRequest(http.MethodPost, "/v1/messages", nil), denied)
		frame, _ := auth.GatewayRefusalFrame(denied)
		shown.WriteString(denied.Error())
		shown.Write(answer.Body.Bytes())
		shown.Write(frame)
		log.WithError(denied).Warn("refused")
	}
	bench.rates.panics = true
	bench.gate.SetLevels(bench.gate.levels)
	bench.gate.Refresh(gateNoon)
	bench.rates.panics = false
	bench.gate.Refresh(gateNoon)
	bench.brokenBy = errors.New("no login " + email)
	bench.gate.Refresh(gateNoon)
	bench.gate.HoldsInForce("claude", gateNoon)
	if _, reason := bench.serves("me", "claude", gateNoon); reason != "" {
		t.Errorf("a panic refuses: %q", reason)
	}
	bench.brokenBy = nil
	bench.gate.SaveBeforeShutdown(gateNoon)
	status := Status{Keys: []KeyStatus{{Key: "me"}, {Key: "swarm"}}, Providers: []ProviderStatus{{Provider: "claude", Logins: []LoginStatus{{Index: "7", Login: "s…@example.com"}}}}}
	bench.gate.Describe(&status, gateNoon)
	for _, value := range []any{status, bench.feed.events} {
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		shown.Write(raw)
	}
	for key, raw := range bench.store.kept {
		shown.WriteString(key)
		shown.Write(raw)
	}
	for where, text := range map[string]string{"what is shown or stored": shown.String(), "the log": logged.String()} {
		if text == "" || strings.Contains(text, "private") {
			t.Errorf("%s: %s", where, text)
		}
	}
}

func TestBrokenPartsServeEveryKeyButSpare(t *testing.T) {
	stale := gateNoon.Add(-61 * time.Minute)
	for name, breakIt := range map[string]func(*gateBench){
		"the levels are stale":         func(b *gateBench) { b.read(stale, halfUsed("a", "claude")) },
		"there are no levels":          func(b *gateBench) { b.read(gateNoon) },
		"the rate is unknown":          func(b *gateBench) { b.rates.perWeek = map[string]float64{} },
		"the ledger panics":            func(b *gateBench) { b.ledger.panics = true },
		"the rates panic":              func(b *gateBench) { b.rates.panics = true },
		"the provider isn't ready yet": func(b *gateBench) { b.block.Enforce = config.KeyBudgetEnforceWhenReady },
		"enforce is off":               func(b *gateBench) { b.block.Enforce = config.KeyBudgetEnforceOff },
	} {
		t.Run(name, func(t *testing.T) {
			bench := newGateBench(gateKey("prod", "free", "claude", 900.0, 0.0), gateKey("me", "free", "claude", 900.0, 0.0), gateKey("swarm", "limited"), gateKey("long", "spare"))
			bench.controls.spare = func(provider string, now time.Time) bool { return bench.gate.Pot(provider, now).Known }
			bench.read(gateNoon, halfUsed("a", "claude"))
			if _, reason := bench.serves("swarm", "claude", gateNoon); reason == "" {
				t.Fatal("before the fault nothing is refused, so this proves nothing")
			}
			breakIt(bench)
			bench.gate.SetConfig(&bench.block)
			for _, key := range []string{"prod", "me", "swarm", "someone else", ""} {
				if view, reason := bench.serves(key, "claude", gateNoon); reason != "" || len(view.Withheld)+len(view.RefusedProviders) > 0 {
					t.Errorf("key %q: %q %v", key, reason, view.Withheld)
				}
			}
			if _, reason := bench.serves("long", "claude", gateNoon); reason != auth.BudgetReasonSpare {
				t.Errorf("a spare key: %q", reason)
			}
			if bench.gate.HoldsInForce("claude", gateNoon) {
				t.Error("the flat reserve isn't back")
			}
		})
	}
}

func TestACallWhoseKeyNameIsLostIsServedWhereAnUnlistedKeyIsNot(t *testing.T) {
	bench := newGateBench(gateKey("prod", "free", "claude", 900.0, 0.0), gateKey("swarm", "limited"))
	bench.read(gateNoon, halfUsed("a", "claude"))
	bench.setPot("claude", 0, gateNoon)
	if withheld := bench.withheld("someone else", "claude", gateNoon); len(withheld) != 1 {
		t.Fatalf("an unlisted key at a hold: %v", withheld)
	}
	if view, reason := bench.serves("", "claude", gateNoon); reason != "" || len(view.Withheld)+len(view.RefusedProviders) > 0 {
		t.Errorf("a call without a name: %q %v", reason, view.Withheld)
	}
}

func TestEnforcingAsksForNoGuarantee(t *testing.T) {
	for name, test := range map[string]struct {
		enforce              string
		noBlock, ready, want bool
	}{
		"no block":                          {noBlock: true, ready: true},
		"off":                               {enforce: config.KeyBudgetEnforceOff, ready: true},
		"on":                                {enforce: config.KeyBudgetEnforceOn, want: true},
		"when ready, before the check":      {enforce: config.KeyBudgetEnforceWhenReady},
		"when ready, once the check passed": {enforce: config.KeyBudgetEnforceWhenReady, ready: true, want: true},
	} {
		t.Run(name, func(t *testing.T) {
			bench := newGateBench(gateKey("swarm", "limited"))
			bench.block.Enforce = test.enforce
			bench.rates.ready = map[string]bool{"claude": test.ready}
			block := &bench.block
			if test.noBlock {
				block = nil
			}
			bench.gate.SetConfig(block)
			bench.read(gateNoon, halfUsed("a", "claude"))
			if got := bench.gate.Enforcing("claude", gateNoon); got != test.want {
				t.Errorf("enforcing: %t, want %t", got, test.want)
			}
			if bench.gate.Enforcing("codex", gateNoon) != (test.enforce == config.KeyBudgetEnforceOn) {
				t.Error("codex follows claude's check")
			}
			if bench.gate.HoldsInForce("claude", gateNoon) {
				t.Error("holds without a guarantee")
			}
			bench.ledger.panics = true
			if later := gateNoon.Add(time.Hour); bench.gate.Enforcing("claude", later) {
				t.Error("enforcing on a book that can't be read")
			}
		})
	}
}

func TestChangesThatPanicServeTheLimitedKeyAndLeaveTheHolds(t *testing.T) {
	bench := newGateBench(gateKey("prod", "free", "claude", 110.0, 0.0), gateKey("swarm", "limited"), gateKey("visitor", "free"), gateKey("long", "spare"))
	bench.read(gateNoon, halfUsed("a", "claude"), halfUsed("b", "claude"))
	bench.setPot("claude", 0, gateNoon)
	if _, reason := bench.serves("swarm", "claude", gateNoon); reason != auth.BudgetReasonPace {
		t.Fatalf("the limited key with an empty pot: %q", reason)
	}
	held := bench.withheld("visitor", "claude", gateNoon)
	if len(held) != 1 {
		t.Fatalf("held for the first key: %v", held)
	}
	bench.controls.panics = true
	view, reason := bench.serves("swarm", "claude", gateNoon)
	if reason != "" || len(view.Withheld) != 1 {
		t.Errorf("the limited key: %q %v", reason, view.Withheld)
	}
	if _, reason := bench.serves("long", "claude", gateNoon); reason != auth.BudgetReasonSpare {
		t.Errorf("the spare key: %q", reason)
	}
	if after := bench.withheld("visitor", "claude", gateNoon); !reflect.DeepEqual(after, held) {
		t.Errorf("held for the first key: %v, before %v", after, held)
	}
	if !bench.gate.HoldsInForce("claude", gateNoon) {
		t.Error("the holds aren't in force any more")
	}
}

func TestALostLedgerHoldsTheFullGuaranteeAndStartsAFullPot(t *testing.T) {
	bench := newGateBench(gateKey("prod", "free", "claude", 30.0, 0.0), gateKey("swarm", "limited"))
	bench.read(gateNoon, halfUsed("a", "claude"))
	bench.ledger.spend("prod", "claude", 30, gateNoon)
	bench.setPot("claude", 0, gateNoon)
	held := bench.heldOn("a", gateNoon)
	bench.ledger.uses, bench.store.kept, bench.store.broken = nil, nil, errors.New("unreadable")
	bench.restart().read(gateNoon, halfUsed("a", "claude"))
	if pot := bench.gate.Pot("claude", gateNoon); !pot.Known || pot.USD != pot.CapUSD {
		t.Errorf("the pot: %+v", pot)
	}
	if after := bench.heldOn("a", gateNoon); after <= held {
		t.Errorf("held %v%% with the ledger and %v%% without", held, after)
	}
}

func TestARestartKeepsThePotAndTheRefusals(t *testing.T) {
	bench := newGateBench(gateKey("prod", "free"), gateKey("swarm", "limited"))
	bench.read(gateNoon, halfUsed("a", "claude"))
	bench.setPot("claude", 0, gateNoon)
	if _, reason := bench.serves("swarm", "claude", gateNoon); reason != auth.BudgetReasonPace {
		t.Fatalf("an empty pot: %q", reason)
	}
	before := bench.gate.Pot("claude", gateNoon)
	bench.gate.SaveBeforeShutdown(gateNoon)
	bench.restart().read(gateNoon, halfUsed("a", "claude"))
	if after := bench.gate.Pot("claude", gateNoon); after != before {
		t.Errorf("before %+v, after %+v", before, after)
	}
	bench.gate.Refresh(gateNoon)
	status := Status{Keys: []KeyStatus{{Key: "swarm"}}}
	bench.gate.Describe(&status, gateNoon)
	if status.Keys[0].Refused.Pace != 1 {
		t.Errorf("refused: %+v", status.Keys[0].Refused)
	}
}

func TestCallsThatCostNothingDontCloseThePot(t *testing.T) {
	bench := newGateBench(gateKey("prod", "free"), gateKey("swarm", "limited"))
	bench.read(gateNoon, halfUsed("a", "claude"))
	const calls = 16
	bench.setPot("claude", calls*unknownCallUSD, gateNoon)
	views := make([]auth.View, calls)
	for i := range views {
		var reason string
		if views[i], reason = bench.serves("swarm", "claude", gateNoon); reason != "" {
			t.Fatalf("call %d: %q", i+1, reason)
		}
	}
	if _, reason := bench.serves("swarm", "claude", gateNoon); reason != auth.BudgetReasonPace {
		t.Errorf("a call the pot has no room for: %q", reason)
	}
	bench.gate.Refresh(gateNoon)
	for _, view := range views {
		view.End()
	}
	if _, reason := bench.serves("swarm", "claude", gateNoon); reason != "" {
		t.Errorf("the pot is as full as before, and a call is refused: %q", reason)
	}
}

func TestAStoreThatIsReadLateGivesBackThePotAndTheRefusals(t *testing.T) {
	bench := newGateBench(gateKey("prod", "free"), gateKey("swarm", "limited"))
	bench.read(gateNoon, halfUsed("a", "claude"))
	bench.rates.ready["claude"] = true
	bench.setPot("claude", 0, gateNoon)
	if _, reason := bench.serves("swarm", "claude", gateNoon); reason != auth.BudgetReasonPace {
		t.Fatalf("an empty pot: %q", reason)
	}
	bench.gate.SaveBeforeShutdown(gateNoon)
	kept := maps.Clone(bench.store.kept)

	bench.store.broken = errors.New("locked")
	bench.rates.ready["claude"] = false
	bench.restart().read(gateNoon, halfUsed("a", "claude"))
	bench.gate.Refresh(gateNoon)
	if pot := bench.gate.Pot("claude", gateNoon); !pot.Known || pot.USD != pot.CapUSD {
		t.Errorf("while it can't be read: %+v", pot)
	}
	bench.gate.SaveBeforeShutdown(gateNoon)
	if !maps.EqualFunc(kept, bench.store.kept, bytes.Equal) {
		t.Errorf("what couldn't be read is written over: %s", bench.store.kept)
	}

	bench.store.broken = nil
	later := gateNoon.Add(loadAgainAfter)
	bench.ledger.spend("swarm", "claude", 5, gateNoon)
	bench.read(later, halfUsed("a", "claude"))
	bench.gate.Refresh(later)
	if pot := bench.gate.Pot("claude", later); pot.USD > 0 || !pot.OpensAt.After(later) {
		t.Errorf("once it is read: %+v", pot)
	}
	status := Status{Keys: []KeyStatus{{Key: "swarm"}}}
	bench.gate.Describe(&status, later)
	if status.Keys[0].Refused.Pace != 1 {
		t.Errorf("refused: %+v", status.Keys[0].Refused)
	}
	bench.gate.mu.Lock()
	defer bench.gate.mu.Unlock()
	if !bench.gate.provider("claude").ready {
		t.Error("a provider that was ready isn't any more")
	}
}

func TestASavedPotNobodyCanReadIsReplaced(t *testing.T) {
	bench := newGateBench(gateKey("prod", "free"), gateKey("swarm", "limited"))
	bench.store.kept = map[string][]byte{"pot:claude": []byte("{")}
	bench.read(gateNoon, halfUsed("a", "claude"))
	bench.gate.Refresh(gateNoon)
	bench.gate.SaveBeforeShutdown(gateNoon)
	if saved := string(bench.store.kept["pot:claude"]); saved == "{" {
		t.Error("the damaged pot stays")
	}
}

func startedWithSavedPot(t *testing.T, usd float64) (bench *gateBench, saved float64) {
	t.Helper()
	bench = newGateBench(gateKey("prod", "free"), gateKey("swarm", "limited"))
	bench.read(gateNoon, halfUsed("a", "claude"))
	bench.gate.Refresh(gateNoon)
	bench.setPot("claude", usd, gateNoon)
	bench.gate.SaveBeforeShutdown(gateNoon)
	bench.ledger.uses = nil
	bench.restart()
	bench.read(gateNoon, halfUsed("a", "claude"))
	bench.gate.Refresh(gateNoon)
	return bench, bench.potUSD()
}

func (b *gateBench) potUSD() float64 { return b.gate.Pot("claude", gateNoon).USD }

func (b *gateBench) wantPot(t *testing.T, when string, want float64) {
	t.Helper()
	if usd := b.potUSD(); !near2(usd, want, 1e-6) {
		t.Errorf("%s the pot holds $%v, want $%v", when, usd, want)
	}
}

func TestUseBeforeTheLedgerIsReadComesOutOfThePot(t *testing.T) {
	bench, saved := startedWithSavedPot(t, 40)
	if !near2(saved, 40, 1e-6) {
		t.Fatalf("starts with $%v", saved)
	}
	for _, left := range []float64{30, 20, 10} {
		bench.ledger.spend("swarm", "claude", 10, gateNoon)
		bench.gate.Refresh(gateNoon)
		bench.wantPot(t, "with the ledger unread", left)
	}

	bench.ledger.mergeEarlierUse("swarm", "claude", 25, gateNoon.Add(-time.Hour))
	bench.gate.Refresh(gateNoon)
	bench.wantPot(t, "once half of the earlier use is read", 10)
	bench.ledger.spend("swarm", "claude", 2, gateNoon)
	bench.gate.Refresh(gateNoon)
	bench.wantPot(t, "between two merges", 8)
	bench.ledger.mergeEarlierUse("swarm", "claude", 25, gateNoon.Add(-2*time.Hour))
	bench.gate.Refresh(gateNoon)
	bench.wantPot(t, "once all of it is read", 8)
	bench.ledger.spend("swarm", "claude", 5, gateNoon)
	bench.gate.Refresh(gateNoon)
	bench.wantPot(t, "after new use", 3)
}

func TestEarlierUseThatIsReadWhileTheGateAddsUpIsChargedToNobody(t *testing.T) {
	bench, _ := startedWithSavedPot(t, 40)
	bench.ledger.beforeNextSum = func() {
		bench.ledger.mergeEarlierUse("swarm", "claude", 25, gateNoon.Add(-time.Hour))
	}
	for range 3 {
		bench.gate.Refresh(gateNoon)
	}
	bench.wantPot(t, "after the merge", 40)
	bench.ledger.spend("swarm", "claude", 5, gateNoon)
	bench.gate.Refresh(gateNoon)
	bench.wantPot(t, "after new use", 35)
}

func TestAStoreThatFailsNeitherRefusesALimitedKeyNorLiftsThePace(t *testing.T) {
	bench := newGateBench(gateKey("prod", "free"), gateKey("swarm", "limited"))
	bench.store.broken = errors.New("no answer")
	bench.read(gateNoon, halfUsed("a", "claude"))
	const callUSD = 5.0
	bench.ledger.recent["swarm"] = callUSD
	call := func(now time.Time) string {
		view, reason := bench.serves("swarm", "claude", now)
		if reason == "" {
			bench.ledger.spend("swarm", "claude", callUSD, now)
			view.End()
		}
		bench.gate.Refresh(now)
		return reason
	}
	if reason := call(gateNoon); reason != "" {
		t.Fatalf("the first call after a start is refused: %s", reason)
	}
	full := bench.gate.Pot("claude", gateNoon).CapUSD
	served, reason := 1, ""
	for ; reason == "" && served < 100; served++ {
		if left := bench.potUSD(); left > 0 && !near2(left, full-float64(served)*callUSD, 1e-6) {
			t.Errorf("$%v left after %d calls, of $%v", left, served, full)
		}
		reason = call(gateNoon)
	}
	served--
	if fit := int(math.Ceil(full / callUSD)); reason != auth.BudgetReasonPace || served != fit {
		t.Errorf("%d calls were served, and then %q; %d fit the pot", served, reason, fit)
	}

	_, denied := bench.gate.Admit("swarm", "made-up", []string{"claude"}, gateNoon)
	if denied == nil || denied.RetryAt.IsZero() {
		t.Fatalf("refused without a time: %+v", denied)
	}
	opens := denied.RetryAt
	for now := gateNoon.Add(10 * time.Minute); now.Before(opens); now = now.Add(10 * time.Minute) {
		bench.read(now, halfUsed("a", "claude"))
		bench.gate.Refresh(now)
	}
	opens = opens.Add(time.Minute)
	bench.read(opens, halfUsed("a", "claude"))
	bench.gate.Refresh(opens)
	if reason = call(opens); reason != "" {
		t.Errorf("the pot has filled since, and a call is refused: %s", reason)
	}

	bench.controls.limitsOff = true
	before := bench.gate.Pot("claude", opens).USD
	bench.ledger.spend("swarm", "claude", before+7, opens)
	bench.gate.Refresh(opens)
	if over := bench.controls.over["swarm"]; !near2(over, 7, 1e-6) {
		t.Errorf("$%v are booked on the day's dollars, want $7", over)
	}
}

func (b *gateBench) restartOnAFailingStore(now time.Time) {
	b.ledger.uses, b.store.broken = nil, errors.New("no answer")
	b.restart()
	b.read(now, halfUsed("a", "claude"))
	b.gate.Refresh(now)
}

func (b *gateBench) spendEachHour(usd float64, hours int) (end time.Time) {
	end = gateNoon
	for range hours {
		end = end.Add(time.Hour)
		b.ledger.spend("swarm", "claude", usd, end)
		b.read(end, halfUsed("a", "claude"))
		b.gate.Refresh(end)
	}
	return end
}

func TestAPotThatIsReadLatePaysWhatWasUsedUntilThen(t *testing.T) {
	for used, left := range map[float64]float64{10: 20, 45: 0} {
		t.Run(fmt.Sprintf("$%v of the saved $30", used), func(t *testing.T) {
			bench, _ := startedWithSavedPot(t, 30)
			bench.restartOnAFailingStore(gateNoon)
			bench.ledger.spend("swarm", "claude", used, gateNoon)
			bench.gate.Refresh(gateNoon)

			bench.store.broken = nil
			later := gateNoon.Add(loadAgainAfter)
			bench.gate.Refresh(later)
			pot := bench.gate.Pot("claude", later)
			want := left
			if left > 0 {
				want += pot.PaceUSDPerHour * hours(loadAgainAfter)
			}
			if !near2(pot.USD, want, 1e-6) {
				t.Errorf("the pot holds $%v, want $%v", pot.USD, want)
			}
		})
	}
}

func TestAPotThatIsReadAfterHoursGivesNothingTwice(t *testing.T) {
	const outage = 6
	t.Run("used up, and its refill too", func(t *testing.T) {
		bench, _ := startedWithSavedPot(t, 30)
		bench.restartOnAFailingStore(gateNoon)
		full := bench.gate.Pot("claude", gateNoon)
		bench.ledger.spend("swarm", "claude", full.CapUSD, gateNoon)
		bench.gate.Refresh(gateNoon)
		end := bench.spendEachHour(2*full.PaceUSDPerHour, outage)
		bench.ledger.spend("swarm", "claude", full.PaceUSDPerHour, end)
		bench.store.broken = nil
		end = end.Add(loadAgainAfter)
		bench.gate.Refresh(end)
		if pot := bench.gate.Pot("claude", end); pot.USD > 0 {
			t.Errorf("a pot that was empty holds $%v once the saved one is read", pot.USD)
		}
		if _, reason := bench.serves("swarm", "claude", end); reason != auth.BudgetReasonPace {
			t.Errorf("refused with %q", reason)
		}
	})
	for name, usd := range map[string]float64{"used evenly": 4, "hardly used": 0.01} {
		t.Run(name, func(t *testing.T) {
			potAfter := func(storeFails bool) float64 {
				bench, _ := startedWithSavedPot(t, 30)
				if storeFails {
					bench.restartOnAFailingStore(gateNoon)
				}
				end := bench.spendEachHour(usd, outage).Add(loadAgainAfter)
				bench.store.broken = nil
				bench.gate.Refresh(end)
				return bench.gate.Pot("claude", end).USD
			}
			const paceMovesALittleInSixHours = 1.5
			if late, inTime := potAfter(true), potAfter(false); !near2(late, inTime, paceMovesALittleInSixHours) {
				t.Errorf("$%v when it is read late, $%v when it is read at the start", late, inTime)
			}
		})
	}
	t.Run("nothing is written over it before the levels are known", func(t *testing.T) {
		bench, _ := startedWithSavedPot(t, 30)
		bench.restartOnAFailingStore(gateNoon)
		kept := maps.Clone(bench.store.kept)
		bench.store.broken = nil
		staleLevels := gateNoon.Add(3 * time.Hour)
		bench.gate.Refresh(staleLevels)
		bench.gate.SaveBeforeShutdown(staleLevels)
		if !maps.EqualFunc(kept, bench.store.kept, bytes.Equal) {
			t.Errorf("written: %s", bench.store.kept)
		}
	})
}

func TestAClosedPotThatIsReadLateIsStillClosedAndLowSinceItWas(t *testing.T) {
	bench, _ := startedWithSavedPot(t, 0)
	bench.restartOnAFailingStore(gateNoon)
	bench.store.broken = nil
	later := gateNoon.Add(loadAgainAfter)
	bench.gate.Refresh(later)

	pot := bench.gate.Pot("claude", later)
	if pot.USD <= 0 || !pot.LowSince.Equal(gateNoon) {
		t.Errorf("$%v and low since %v, want a minute's pace and %v", pot.USD, pot.LowSince, gateNoon)
	}
	if _, reason := bench.serves("swarm", "claude", later); reason != auth.BudgetReasonPace {
		t.Errorf("refused with %q before the pot has filled to where it opens", reason)
	}
}

func TestAFullPotThatIsReadLateStillPaysTheLastUse(t *testing.T) {
	bench, _ := startedWithSavedPot(t, 1e6)
	bench.restartOnAFailingStore(gateNoon)
	end := bench.spendEachHour(0, 6)
	bench.ledger.spend("swarm", "claude", 25, end)
	bench.gate.Refresh(end)
	bench.store.broken = nil
	end = end.Add(loadAgainAfter)
	bench.gate.Refresh(end)
	pot := bench.gate.Pot("claude", end)
	if want := pot.CapUSD - 25 + pot.PaceUSDPerHour*hours(loadAgainAfter); !near2(pot.USD, want, 0.1) {
		t.Errorf("the pot holds $%v of $%v right after $25 were used, want $%v", pot.USD, pot.CapUSD, want)
	}
}

func TestUseBeforeTheFirstLevelIsChargedOnceTheLevelIsKnown(t *testing.T) {
	const usedEarlier, usedSince = 25.0, 10.0
	for name, ledgerIsRead := range map[string]bool{"ledger unread": false, "ledger read before the level": true} {
		t.Run(name, func(t *testing.T) {
			bench := newGateBench(gateKey("prod", "free"), gateKey("swarm", "limited"))
			bench.read(gateNoon, halfUsed("a", "claude"))
			bench.gate.Refresh(gateNoon)
			bench.ledger.spend("swarm", "claude", usedEarlier, gateNoon)
			bench.gate.Refresh(gateNoon)
			bench.setPot("claude", 40, gateNoon)
			bench.gate.SaveBeforeShutdown(gateNoon)

			bench.ledger.uses = nil
			bench.restart()
			staleLogin := halfUsed("a", "claude")
			bench.read(gateNoon.Add(-2*levelLife), staleLogin)
			bench.gate.Refresh(gateNoon)
			if ledgerIsRead {
				bench.ledger.mergeEarlierUse("swarm", "claude", usedEarlier, gateNoon)
				bench.gate.Refresh(gateNoon)
			}
			bench.ledger.spend("swarm", "claude", usedSince, gateNoon)
			bench.gate.Refresh(gateNoon)
			if pot := bench.gate.Pot("claude", gateNoon); pot.Known {
				t.Fatalf("the level is known already: %+v", pot)
			}
			bench.read(gateNoon, halfUsed("a", "claude"))
			bench.gate.Refresh(gateNoon)
			bench.wantPot(t, "once the level is known", 40-usedSince)
		})
	}
}

func TestAKillAfterARestartKeepsWhatThePotPaid(t *testing.T) {
	bench, _ := startedWithSavedPot(t, 40)
	bench.ledger.spend("swarm", "claude", 25, gateNoon)
	bench.gate.Refresh(gateNoon)

	bench.restart()
	bench.read(gateNoon, halfUsed("a", "claude"))
	bench.gate.Refresh(gateNoon)
	bench.wantPot(t, "after a kill", 15)
}

func TestFreeResetsNobodyCouldReadCountForNothing(t *testing.T) {
	soon, later := halfUsed("soon", "claude"), halfUsed("later", "claude")
	later.resets = soon.resets.Add(24 * time.Hour)
	stands := func(free int, unread bool) (pace float64, held [2]float64) {
		bench := newGateBench(gateKey("prod", "free", "claude", 30.0, 0.0), gateKey("swarm", "limited"))
		withResets := later
		withResets.free, withResets.freeUnread = free, unread
		bench.read(gateNoon, soon, withResets)
		return bench.gate.Pot("claude", gateNoon).PaceUSDPerHour, [2]float64{bench.heldOn("soon", gateNoon), bench.heldOn("later", gateNoon)}
	}
	nonePace, noneHeld := stands(0, false)
	unreadPace, unreadHeld := stands(3, true)
	if unreadPace != nonePace || unreadHeld != noneHeld {
		t.Errorf("unread resets: pace %v, held %v; without resets: pace %v, held %v", unreadPace, unreadHeld, nonePace, noneHeld)
	}
	if pace, held := stands(3, false); pace <= nonePace || held == noneHeld {
		t.Errorf("known resets change nothing: pace %v, held %v", pace, held)
	}
}
