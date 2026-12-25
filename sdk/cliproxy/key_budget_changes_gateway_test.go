package cliproxy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/MoeForge/moego/ojson"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/keybudget"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const percentUsedWithAFullPot = 20

func (e *enforcedGateway) change(key, fields string) (int, ojson.Result) {
	e.t.Helper()
	status, _, body := e.answer("/v1/budgets/changes", key, `{"reason":"a made-up reason","thread":"thread:made-up",`+fields+`}`)
	return status, body
}

func (e *enforcedGateway) mustChange(fields string) ojson.Result {
	e.t.Helper()
	status, body := e.change("client-manager", fields)
	if status != http.StatusOK {
		e.t.Fatalf("%s: %d %s", fields, status, body.Raw)
	}
	return body.Get("change")
}

func (e *enforcedGateway) spend(key string, calls int) {
	e.t.Helper()
	for range calls {
		before := e.used(key).Get("today.usd").Float()
		e.mustCall("/v1/messages", "client-"+key, claudeCall, nil)
		eventually(e.t, "the call is charged", func() bool {
			return e.used(key).Get("today.usd").Float() == before+enforcedUSDPerCall
		}, func() string { return e.used(key).Raw })
	}
}

func (e *enforcedGateway) emptyThePot() {
	e.t.Helper()
	eventually(e.t, "the pot is there", func() bool { return e.provider("claude").Get("pot.usd").Float() > 0 }, func() string { return e.status("client-manager").Raw })
	e.spend("agent", int(e.provider("claude").Get("pot.usd").Float()/enforcedUSDPerCall)+1)
	eventually(e.t, "the pot is empty", func() bool { return e.provider("claude").Get("pot.usd").Float() <= 0 }, func() string { return e.provider("claude").Raw })
}

func (e *enforcedGateway) addedByAgents() float64 {
	return e.status("client-manager").Get("agent_bounds.extra_usd_used").Float()
}

func (e *enforcedGateway) untilAdded(usd float64) {
	e.t.Helper()
	const filledSinceItWasEmpty = 2
	eventually(e.t, fmt.Sprintf("$%v are booked on the day", usd), func() bool {
		added := e.addedByAgents()
		return added <= usd && added > usd-filledSinceItWasEmpty
	}, func() string { return e.status("client-manager").Get("agent_bounds").Raw })
}

func (e *enforcedGateway) restart(how syscall.Signal) {
	e.t.Helper()
	e.checkLog()
	e.end(how)
	e.gateway = e.files.start(e.t)
	e.untilItWatchesAndKnows(percentUsedWithAFullPot)
	eventually(e.t, "budgets are enforced again", func() bool { return e.provider("claude").Get("pot").IsObject() }, func() string { return e.status("client-manager").Raw })
}

func (e *enforcedGateway) untilTheGateHasRefreshed() {
	e.t.Helper()
	const refreshes = 4
	potAtEachRefresh := map[string]bool{}
	eventually(e.t, "the gate refreshes", func() bool {
		potAtEachRefresh[e.provider("claude").Get("pot.usd").Raw] = true
		return len(potAtEachRefresh) > refreshes
	}, func() string { return e.provider("claude").Raw })
}

func (e *enforcedGateway) told(key string) (events []string) {
	_, body := e.call(http.MethodGet, "/v1/budgets/events?limit=500", key, "", nil)
	for _, event := range ojson.Parse(body).Get("events").Array() {
		events = append(events, event.Get("id").String()+" "+event.Get("kind").String()+" "+event.Get("reason").String())
	}
	return events
}

func (e *enforcedGateway) eventuallyTold(what, kindAndReason string) {
	e.t.Helper()
	eventually(e.t, what, func() bool {
		return slices.ContainsFunc(e.told("client-manager"), func(event string) bool { return strings.HasSuffix(event, " "+kindAndReason) })
	}, func() string { return strings.Join(e.told("client-manager"), "\n") })
}

func TestTheManagersChangesOpenALimitedKeyWithinTheDaysBounds(t *testing.T) {
	t.Parallel()
	e := startEnforcedGateway(t, "on", "limited", percentUsedWithAFullPot)
	e.emptyThePot()
	e.refusal("pace")

	const anExtra = `"id":"extra-1","op":"extra","usd":30,"minutes":60`
	for _, reader := range []string{"client-agent", "client-product", "client-long"} {
		if status, body := e.change(reader, anExtra); status != http.StatusForbidden || body.Get("error.code").String() != "not_manager" {
			t.Errorf("%s: %d %s", reader, status, body.Raw)
		}
	}
	for fields, want := range map[string]struct {
		status int
		code   string
	}{
		`"id":"b1","op":"extra","usd":100.01,"minutes":60`:                 {http.StatusUnprocessableEntity, "over_daily_usd"},
		`"id":"b2","op":"extra","usd":30,"minutes":121`:                    {http.StatusUnprocessableEntity, "too_long"},
		`"id":"b3","op":"limits","state":"off","minutes":121`:              {http.StatusUnprocessableEntity, "too_long"},
		`"id":"b4","op":"mode","key":"agent","mode":"free","minutes":60`:   {http.StatusUnprocessableEntity, "mode_not_allowed"},
		`"id":"b5","op":"mode","key":"long","mode":"limited","minutes":60`: {http.StatusUnprocessableEntity, "mode_not_allowed"},
		`"id":"b6","op":"mode","key":"product","mode":"spare","minutes":1`: {http.StatusForbidden, "not_changeable"},
		`"id":"b7","op":"mode","key":"manager","mode":"free","minutes":1`:  {http.StatusForbidden, "not_changeable"},
		`"id":"b8","op":"guarantee","key":"product","usd":1,"minutes":1`:   {http.StatusForbidden, "not_changeable"},
		`"id":"b9","op":"enforce","state":"off","minutes":1`:               {http.StatusForbidden, "not_changeable"},
		`"id":"b10","op":"limits","state":"off"`:                           {http.StatusBadRequest, "bad_request"},
		`"id":"b11","op":"extra","usd":30,"minutes":60,"caller":"manager"`: {http.StatusBadRequest, "bad_request"},
	} {
		if status, body := e.change("client-manager", fields); status != want.status || body.Get("error.code").String() != want.code {
			t.Errorf("%s: %d %s, want %d %s", fields, status, body.Raw, want.status, want.code)
		}
	}
	if changes := e.status("client-manager").Get("changes").Raw; changes != "[]" {
		t.Errorf("a refused change is in force: %s", changes)
	}
	e.refusal("pace")

	made := e.mustChange(anExtra)
	e.spend("agent", 2)
	e.untilAdded(2 * enforcedUSDPerCall)
	e.refusal("pace")
	e.eventuallyTold("the extra ended by its dollars", "change_ended dollars")
	if again := e.mustChange(anExtra); again.Raw != made.Raw {
		t.Errorf("a repeat answers %s, the first time %s", again.Raw, made.Raw)
	}
	e.refusal("pace")

	added, told := e.addedByAgents(), e.told("client-manager")
	e.restart(syscall.SIGTERM)
	if got := e.addedByAgents(); got != added {
		t.Errorf("$%v were added today before the restart and $%v after", added, got)
	}
	eventually(t, "the events are back", func() bool { return len(e.told("client-manager")) >= len(told) })
	if got := e.told("client-manager"); !slices.Equal(got[:len(told)], told) {
		t.Errorf("events before the restart:\n%s\nand after:\n%s", strings.Join(told, "\n"), strings.Join(got, "\n"))
	}
	if again := e.mustChange(anExtra); again.Raw != made.Raw {
		t.Errorf("a repeat after a restart answers %s, the first time %s", again.Raw, made.Raw)
	}
	if status, body := e.change("client-manager", `"id":"b12","op":"extra","usd":60,"minutes":60`); status != http.StatusUnprocessableEntity {
		t.Errorf("more than the day has left: %d %s", status, body.Raw)
	}
	e.refusal("pace")

	e.mustChange(`"id":"off-1","op":"limits","state":"off","minutes":60`)
	added = e.addedByAgents()
	e.restart(syscall.SIGKILL)
	if got := e.addedByAgents(); got != added {
		t.Errorf("$%v were added today before the kill and $%v after", added, got)
	}
	if limits := e.status("client-manager").Get("limits"); limits.Get("on").Bool() || limits.Get("set_by_thread").String() != "thread:made-up" {
		t.Errorf("the change is lost in a kill: %s", limits.Raw)
	}
	callsUntilTheDayIsUsedUp := int((100-added)/enforcedUSDPerCall) + 1
	e.spend("agent", callsUntilTheDayIsUsedUp)
	eventually(t, "the limits are back on by themselves", func() bool { return e.status("client-manager").Get("limits.on").Bool() }, func() string { return e.status("client-manager").Raw })
	e.refusal("pace")
	if status, body := e.change("client-manager", `"id":"off-2","op":"limits","state":"off","minutes":1`); status != http.StatusUnprocessableEntity || body.Get("error.code").String() != "over_daily_usd" {
		t.Errorf("the day's dollars are used up: %d %s", status, body.Raw)
	}
	e.mustCall("/v1/messages", "client-product", claudeCall, nil)
	if own := e.told("client-product"); slices.ContainsFunc(own, func(event string) bool { return strings.Contains(event, "change ") }) {
		t.Errorf("a reader sees the changes of others: %v", own)
	}
	e.checkLog()
}

func (e *enforcedGateway) potOnDisk() (usd float64, found bool) {
	e.t.Helper()
	whole, err := os.ReadFile(filepath.Join(e.files.dir, "kv.db"))
	if err != nil {
		e.t.Fatal(err)
	}
	copied := filepath.Join(e.t.TempDir(), "copy.db")
	if err = os.WriteFile(copied, whole, 0o600); err != nil {
		e.t.Fatal(err)
	}
	store, err := kvstore.OpenBoltStore(copied)
	if caughtInTheMiddleOfAWrite := err != nil; caughtInTheMiddleOfAWrite {
		return 0, false
	}
	defer func() { _ = store.Close() }()
	var kept struct {
		Pot struct {
			USD float64 `json:"usd"`
		} `json:"pot"`
	}
	found, err = keybudget.NewKV(func() (kvstore.KVClient, bool, error) { return store, true, nil }).Load("pot:claude", &kept)
	return kept.Pot.USD, found && err == nil
}

func TestAKillInTheMiddleOfUseGivesBackOnlyTheLastSeconds(t *testing.T) {
	t.Parallel()
	const filledMeanwhile = 1
	e := startEnforcedGateway(t, "on", "limited", percentUsedWithAFullPot)
	pot := func() float64 { return e.provider("claude").Get("pot.usd").Float() }
	eventually(t, "the pot is there", func() bool { return pot() > 0 }, func() string { return e.status("client-manager").Raw })
	e.restart(syscall.SIGTERM)

	full := pot()
	e.spend("agent", 2)
	paid := full - 2*enforcedUSDPerCall + filledMeanwhile
	eventually(t, "the pot pays", func() bool { return pot() <= paid }, func() string { return e.provider("claude").Raw })
	eventually(t, "what it paid is on disk", func() bool {
		usd, found := e.potOnDisk()
		return found && usd <= paid
	})
	e.spend("agent", 1)
	e.restart(syscall.SIGKILL)
	if usd := pot(); usd > paid || usd < paid-enforcedUSDPerCall-filledMeanwhile {
		t.Errorf("the pot held $%v, paid for two calls of $%v, and holds $%v after the kill", full, enforcedUSDPerCall, usd)
	}
	e.checkLog()
}

const slowStoreEnv = "KEY_BUDGET_TEST_SLOW_STORE"

type storeSlowToGiveHours struct {
	kvstore.KVClient
	slowWhileThere string
}

func serveFromASlowStore(path string) error {
	store, err := kvstore.OpenBoltStore(path)
	if err != nil {
		return err
	}
	slow := storeSlowToGiveHours{store, path + ".slow"}
	kvstore.RegisterHomeProvider(func() (kvstore.KVClient, bool, error) { return slow, true, nil })
	return nil
}

func (s storeSlowToGiveHours) KVMGet(ctx context.Context, keys ...string) ([][]byte, []bool, error) {
	isSlow := func() bool {
		_, err := os.Stat(s.slowWhileThere)
		return err == nil
	}
	for asksForHours := strings.HasPrefix(keys[0], "kb:v1:hour:"); asksForHours && isSlow(); {
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
	return s.KVClient.KVMGet(ctx, keys...)
}

func (e *enforcedGateway) restartOnASlowStore() (answersAgain func()) {
	e.t.Helper()
	e.checkLog()
	e.end(syscall.SIGTERM)
	stored := filepath.Join(e.files.dir, "slow.db")
	if err := os.Rename(filepath.Join(e.files.dir, "kv.db"), stored); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(stored+".slow", nil, 0o600); err != nil {
		e.t.Fatal(err)
	}
	e.files.env = append(e.files.env, slowStoreEnv+"="+stored)
	e.gateway = e.files.start(e.t)
	e.untilItWatchesAndKnows(percentUsedWithAFullPot)
	eventually(e.t, "budgets are enforced again", func() bool { return e.provider("claude").Get("pot").IsObject() }, func() string { return e.status("client-manager").Raw })
	return func() {
		e.t.Helper()
		if err := os.Remove(stored + ".slow"); err != nil {
			e.t.Fatal(err)
		}
	}
}

func TestASlowStoreLiftsNeitherThePaceNorTheDaysDollars(t *testing.T) {
	t.Parallel()
	e := startEnforcedGateway(t, "on", "limited", percentUsedWithAFullPot)
	pot := func() float64 { return e.provider("claude").Get("pot.usd").Float() }
	eventually(t, "the pot is there", func() bool { return pot() > 0 }, func() string { return e.status("client-manager").Raw })
	paidOnce := pot() - enforcedUSDPerCall/2
	e.spend("agent", 1)
	eventually(t, "the pot pays before the restart", func() bool { return pot() < paidOnce }, func() string { return e.provider("claude").Raw })
	e.mustChange(fmt.Sprintf(`"id":"extra-1","op":"extra","usd":%d,"minutes":60`, enforcedUSDPerCall))

	answersAgain := e.restartOnASlowStore()
	if used := e.used("agent").Get("today.usd").Float(); used != 0 {
		t.Fatalf("the ledger is read already: $%v", used)
	}
	calls := 0
	for left := pot(); left > 0; left -= enforcedUSDPerCall {
		e.spend("agent", 1)
		calls++
	}
	eventually(t, "the pot is empty with the ledger unread", func() bool { return pot() <= 0 }, func() string { return e.provider("claude").Raw })
	pastThePot := e.addedByAgents()
	if pastThePot <= 0 || pastThePot >= enforcedUSDPerCall {
		t.Errorf("$%v are booked on the day for the call that emptied the pot", pastThePot)
	}
	e.spend("agent", 1)
	calls++
	e.eventuallyTold("the extra ended by its dollars", "change_ended dollars")
	e.refusal("pace")

	added := e.addedByAgents()
	answersAgain()
	eventually(t, "the earlier use is back", func() bool {
		return e.used("agent").Get("today.usd").Float() == float64(calls+1)*enforcedUSDPerCall
	}, func() string { return e.used("agent").Raw })
	e.untilTheGateHasRefreshed()
	if again := e.addedByAgents(); again != added {
		t.Errorf("$%v were added before the ledger was read and $%v after", added, again)
	}
	if left := pot(); left <= 0 || left > 1 {
		t.Errorf("the pot holds $%v, want what filled since it was empty", left)
	}
	e.checkLog()
}

func watchedForFourHours(t *testing.T) func(path string) {
	return func(path string) {
		t.Helper()
		store, err := kvstore.OpenBoltStore(path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = store.Close() }()
		kept := keybudget.NewKV(func() (kvstore.KVClient, bool, error) { return store, true, nil })
		spells := map[string]any{"v": 1, "providers": map[string]any{"claude": map[string]any{"counted_since": time.Now().Add(-4 * time.Hour)}}}
		if err = kept.SaveNow(context.Background(), "spare", spells, 0); err != nil {
			t.Fatal(err)
		}
	}
}

func TestASpareKeyRunsOnlyOnWhatTheLimitedKeysLeave(t *testing.T) {
	t.Parallel()
	e := startEnforcedGatewayOn(t, "on", "limited", percentUsedWithAFullPot, watchedForFourHours(t))
	spare := func() ojson.Result { return e.provider("claude").Get("spare") }
	eventually(t, "spare opens on a full pot", func() bool { return spare().Get("open").Bool() }, func() string { return e.provider("claude").Raw })
	since := spare().Get("since").Raw
	keepUSD := spare().Get("closes_at_usd").Float()

	e.mustChange(`"id":"stop","op":"mode","key":"long","mode":"off","minutes":60`)
	e.refusalOf("long", "spare")
	e.mustChange(`"id":"go","op":"mode","key":"long","mode":"default"`)
	e.spend("long", 1)

	e.restart(syscall.SIGTERM)
	eventually(t, "spare is still open", func() bool { return spare().Get("open").Bool() }, func() string { return e.provider("claude").Raw })
	if again := spare().Get("since").Raw; again != since {
		t.Errorf("open since %s, and after a restart since %s", since, again)
	}

	for calls := 0; e.provider("claude").Get("pot.usd").Float() > keepUSD; calls++ {
		if calls > 10 {
			t.Fatalf("the pot doesn't empty: %s", e.provider("claude").Raw)
		}
		before := e.provider("claude").Get("pot.usd").Float()
		e.spend("long", 1)
		eventually(t, "the pot pays for it", func() bool { return e.provider("claude").Get("pot.usd").Float() < before })
	}
	e.refusalOf("long", "spare")
	eventually(t, "spare is closed", func() bool { return !spare().Get("open").Bool() }, func() string { return spare().Raw })
	if closed := spare(); closed.Get("closed_reason").String() != "used" || closed.Get("usd_now").Raw != "0" || closed.Get("last_closed_at").Type != ojson.String {
		t.Errorf("closed as %s", closed.Raw)
	}
	_, body := e.call(http.MethodGet, "/v1/budgets/forecast?hours=9", "client-long", "", nil)
	if forecast := ojson.Parse(body).Get(`providers.#(provider=="claude")`); forecast.Get("spare_now_usd").Raw != "0" || forecast.Get("spare_expected_usd").Float() <= 0 {
		t.Errorf("forecast: %s", body)
	}

	closedAt := spare().Get("last_closed_at").Raw
	e.restart(syscall.SIGTERM)
	if again := spare(); again.Get("open").Bool() || again.Get("last_closed_at").Raw != closedAt || again.Get("since").Raw != since {
		t.Errorf("after a restart: %s", again.Raw)
	}
	e.refusalOf("long", "spare")
	e.checkLog()
}

func TestWithEnforceOffTheChangesTouchOnlyASpareKey(t *testing.T) {
	t.Parallel()
	e := startEnforcedGatewayOn(t, "off", "limited", percentUsedWithAFullPot, watchedForFourHours(t))
	served := func(when string) {
		t.Helper()
		for _, key := range []string{"product", "agent"} {
			if status, body := e.call(http.MethodPost, "/v1/messages", "client-"+key, claudeCall, nil); status != http.StatusOK {
				t.Errorf("%s, %s: %d %s", when, key, status, body)
			}
		}
		e.refusalOf("long", "spare")
	}
	served("before any change")
	for _, fields := range []string{
		`"id":"1","op":"mode","key":"agent","mode":"spare","minutes":60`,
		`"id":"2","op":"limits","state":"off","minutes":60`,
		`"id":"3","op":"extra","usd":5,"minutes":60`,
		`"id":"4","op":"mode","key":"long","mode":"off","minutes":60`,
	} {
		e.mustChange(fields)
		served(fields)
	}
	claude := e.provider("claude")
	if claude.Get("enforcing").Bool() || claude.Get("pot").Type != ojson.Null || claude.Get("spare.open").Bool() || claude.Get("spare.usd_now").Type != ojson.Null {
		t.Errorf("something is enforced: %s", claude.Raw)
	}
	if added := e.addedByAgents(); added != 0 {
		t.Errorf("$%v are booked on the day", added)
	}
	e.checkLog()
}

func serviceWithAStore(t *testing.T) (*Service, *internalconfig.KeyBudgetsConfig) {
	t.Helper()
	if err := kvstore.ConfigureLocal(true, filepath.Join(t.TempDir(), "kv.db")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = kvstore.ShutdownLocal() })
	block := internalconfig.DefaultKeyBudgetsConfig()
	block.Enforce, block.NamesFile = "on", filepath.Join(t.TempDir(), "names.json")
	block.Keys = []internalconfig.KeyBudgetKey{
		{Name: "product", Mode: "free"}, {Name: "agent", Mode: "limited"}, {Name: "manager", Mode: "control"},
	}
	return &Service{coreManager: coreauth.NewManager(nil, nil, nil)}, &block
}

func TestTheGateAsksTheChangesFromItsFirstRequestOn(t *testing.T) {
	service, block := serviceWithAStore(t)
	service.newKeyBudgets()
	now := time.Now()
	service.keyBudgetControl.Apply(block, now)
	service.keyBudgetGate.SetConfig(block)
	minutes := 60
	request := keybudget.ChangeRequest{ID: "1", Op: "mode", Key: "agent", Mode: "spare", Minutes: &minutes, Reason: "r", Thread: "t"}
	if _, refusal := service.keyBudgetControl.Change(t.Context(), "manager", request, time.Now); refusal != nil {
		t.Fatal(refusal)
	}
	if _, denied := service.keyBudgetGate.Admit("agent", "claude-opus-5-5", []string{"claude"}, now); denied == nil || denied.Reason != coreauth.BudgetReasonSpare {
		t.Errorf("the gate isn't joined to the changes before the manager can ask it: %+v", denied)
	}
}

func TestAnEventOfAnyEarlierPartIsOnDiskAfterTheShutdown(t *testing.T) {
	service, block := serviceWithAStore(t)
	service.keyBudgets = service.newKeyBudgets()
	service.keyBudgets.Apply(block)
	service.keyBudgetsCounting.Store(true)
	service.flushBeforeKeyBudgetLedger("a part that is added last", func(context.Context) error {
		service.keyBudgetFeed.Add(keybudget.Event{ID: "told-last", Kind: keybudget.EventChange})
		return errors.New("and fails")
	})
	service.flushKeyBudgetsBeforeStoreCloses()

	feed := keybudget.NewEventFeed(keybudget.NewKV(nil), time.Now)
	if err := feed.Flush(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	page, err := feed.Page("", 10, func(keybudget.Event) bool { return true }, time.Now())
	if err != nil || len(page.Events) != 1 || page.Events[0].ID != "told-last" {
		t.Errorf("after the shutdown: %+v %v", page.Events, err)
	}
}

func TestAStuckPartLeavesTheLastEventsTheirTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var flushed []string
		stuck := keyBudgetPart{name: "stuck", flush: func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }}
		last := keyBudgetPart{name: "last", flush: func(ctx context.Context) error {
			flushed = append(flushed, "last")
			return ctx.Err()
		}}
		ctx, cancel := context.WithTimeout(t.Context(), keyBudgetsShutdownTimeout)
		defer cancel()
		flushKeyBudgetParts(ctx, keyBudgetPartsFlushTimeout, []keyBudgetPart{stuck})
		flushKeyBudgetParts(ctx, keyBudgetFeedFlushTimeout, []keyBudgetPart{last})
		if len(flushed) != 1 || ctx.Err() != nil {
			t.Errorf("flushed %v, and the ledger's time is over: %v", flushed, ctx.Err())
		}
	})
}

func TestABlockThatNeverWasValidStartsNothing(t *testing.T) {
	service, block := serviceWithAStore(t)
	service.keyBudgets = service.newKeyBudgets()
	block.Enforce = "sometimes"
	service.applyKeyBudgetsConfig(&internalconfig.Config{KeyBudgets: block})
	if service.keyBudgets.Block() != nil || service.keyBudgetsCounting.Load() {
		t.Error("an invalid block starts the budgets")
	}
}

func TestAGatewayWithoutABlockWritesNoBudgets(t *testing.T) {
	service, _ := serviceWithAStore(t)
	service.keyBudgets = service.newKeyBudgets()
	service.flushKeyBudgetsBeforeStoreCloses()
	var state any
	if found, err := keybudget.NewKV(nil).Load("seq", &state); found || err != nil {
		t.Errorf("the feed is on disk: %v %v", state, err)
	}
}
