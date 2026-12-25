package keybudget

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

type diskStore struct {
	mu               sync.Mutex
	disk, queued     map[string][]byte
	failSave         error
	failLoad         error
	beforeSave       func(key string)
	beforeLoad       func(key string)
	failsAfterSaving error
}

func newDiskStore() *diskStore {
	return &diskStore{disk: map[string][]byte{}, queued: map[string][]byte{}}
}

func (s *diskStore) Load(key string, into any) (bool, error) {
	if s.beforeLoad != nil {
		s.beforeLoad(key)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failLoad != nil {
		return false, s.failLoad
	}
	data, ok := s.queued[key]
	if !ok {
		data, ok = s.disk[key]
	}
	if !ok {
		return false, nil
	}
	return true, json.Unmarshal(data, into)
}

func (s *diskStore) Save(key string, value any, _ time.Duration) {
	data, errMarshal := json.Marshal(value)
	if errMarshal != nil {
		panic(errMarshal)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queued[key] = data
}

func (s *diskStore) SaveNow(ctx context.Context, key string, value any, _ time.Duration) error {
	if errContext := ctx.Err(); errContext != nil {
		return errContext
	}
	if s.beforeSave != nil {
		s.beforeSave(key)
	}
	data, errMarshal := json.Marshal(value)
	if errMarshal != nil {
		return errMarshal
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failSave != nil {
		return s.failSave
	}
	delete(s.queued, key)
	s.disk[key] = data
	return s.failsAfterSaving
}

func (s *diskStore) batch() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, data := range s.queued {
		s.disk[key] = data
	}
	clear(s.queued)
}

func (s *diskStore) kill() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.queued)
}

type eventLog struct {
	mu     sync.Mutex
	events []Event
}

func (l *eventLog) Add(event Event) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, event)
}

func (l *eventLog) reasons(kind string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var reasons []string
	for _, event := range l.events {
		if event.Kind == kind {
			reasons = append(reasons, event.Reason)
		}
	}
	return reasons
}

var newYork = time.FixedZone("New York in winter", -5*60*60)

var noon = time.Date(2026, 12, 25, 12, 0, 0, 0, newYork).UTC()

func budgetBlock() *config.KeyBudgetsConfig {
	cfg := config.DefaultKeyBudgetsConfig()
	guarantee := map[string]config.KeyBudgetGuarantee{"claude": {USDPerDay: 30, USDPerWeek: 150}}
	cfg.Keys = []config.KeyBudgetKey{
		{Name: "production", Mode: config.KeyBudgetModeFree, Guarantee: guarantee},
		{Name: "owner", Mode: config.KeyBudgetModeFree, Guarantee: guarantee, SubagentsAs: "swarm"},
		{Name: "probe", Mode: config.KeyBudgetModeFree},
		{Name: "swarm", Mode: config.KeyBudgetModeLimited},
		{Name: "pods", Mode: config.KeyBudgetModeLimited},
		{Name: "vip", Mode: config.KeyBudgetModeLimited, Guarantee: guarantee},
		{Name: "turbo", Mode: config.KeyBudgetModeNitro},
		{Name: "long", Mode: config.KeyBudgetModeSpare},
		{Name: "manager", Mode: config.KeyBudgetModeControl},
	}
	return &cfg
}

type bench struct {
	t           *testing.T
	store       *diskStore
	events      *eventLog
	redemptions int
	c           *Control
	ids         int
}

func newBench(t *testing.T) *bench {
	b := &bench{t: t, store: newDiskStore(), events: &eventLog{}}
	b.restart(noon)
	return b
}

func (b *bench) restart(now time.Time) {
	b.c = NewControl(Neighbours{Store: b.store, Feed: b.events}, ControlDeps{Redemptions: func(time.Time) (int, bool) { return b.redemptions, true }})
	b.c.Apply(budgetBlock(), now)
	b.c.Tick(now)
}

func at(now time.Time) func() time.Time { return func() time.Time { return now } }

func ptr[T any](value T) *T { return &value }

func mode(key, to string, minutes int) ChangeRequest {
	return ChangeRequest{Op: OpMode, Key: key, Mode: to, Minutes: ptr(minutes)}
}
func limitsOff(minutes int) ChangeRequest {
	return ChangeRequest{Op: OpLimits, State: "off", Minutes: ptr(minutes)}
}
func extra(usd float64, minutes int) ChangeRequest {
	return ChangeRequest{Op: OpExtra, USD: ptr(usd), Minutes: ptr(minutes)}
}

func (b *bench) ask(request ChangeRequest, now time.Time) (Change, *APIError) {
	if request.ID == "" {
		b.ids++
		request.ID = fmt.Sprintf("id-%d", b.ids)
	}
	request.Reason, request.Thread = "work that can't wait", "thread:budget"
	return b.c.Change(context.Background(), "manager", request, at(now))
}

func (b *bench) must(request ChangeRequest, now time.Time) Change {
	b.t.Helper()
	change, refusal := b.ask(request, now)
	if refusal != nil {
		b.t.Fatalf("%+v refused: %+v", request, *refusal)
	}
	return change
}

func (b *bench) refused(request ChangeRequest, now time.Time, code string) *APIError {
	b.t.Helper()
	change, refusal := b.ask(request, now)
	if refusal == nil {
		b.t.Fatalf("%+v was made: %+v", request, change)
	}
	if refusal.Code != code {
		b.t.Fatalf("%+v: got %s (%s), want %s", request, refusal.Code, refusal.Message, code)
	}
	return refusal
}

func TestOnlyAControlKeyOfTheFileMakesChanges(t *testing.T) {
	b := newBench(t)
	for _, caller := range []string{"production", "owner", "probe", "swarm", "vip", "turbo", "long", OtherKey, "", "unlisted", "Manager"} {
		request := limitsOff(60)
		request.ID, request.Reason, request.Thread = "x", "r", "manager"
		if _, refusal := b.c.Change(t.Context(), caller, request, at(noon)); refusal == nil || refusal.Code != CodeNotManager {
			t.Errorf("%q: %+v", caller, refusal)
		}
		if refusal := b.c.Malformed(caller, "manager", "bad"); refusal.Code != CodeNotManager {
			t.Errorf("%q malformed: %+v", caller, refusal)
		}
	}
	if !b.c.LimitsOn(noon) {
		t.Fatal("limits went off")
	}

	cfg := budgetBlock()
	cfg.Keys = append(cfg.Keys, config.KeyBudgetKey{Name: OtherKey, Mode: config.KeyBudgetModeControl})
	b.c.Apply(cfg, noon)
	if b.c.Role(OtherKey) != RoleReader || b.c.Role("manager") != RoleManager {
		t.Error("a file that lists the name of all unknown keys made them managers")
	}
	cfg = budgetBlock()
	cfg.Keys[len(cfg.Keys)-1].Mode = config.KeyBudgetModeFree
	b.c.Apply(cfg, noon)
	b.refused(limitsOff(60), noon, CodeNotManager)
	b.c.Apply(nil, noon)
	b.refused(limitsOff(60), noon, CodeNotReady)
}

func TestEachBoundJustInsideAndJustPast(t *testing.T) {
	type bound struct{ bound, asked float64 }
	for _, test := range []struct {
		name    string
		spent   float64
		redeems int
		request ChangeRequest
		code    string
		past    *bound
	}{
		{name: "12 hours", request: mode("swarm", "nitro", 720)},
		{name: "a minute more", request: mode("swarm", "nitro", 721), code: CodeTooLong, past: &bound{720, 721}},
		{name: "limits off too long", request: limitsOff(721), code: CodeTooLong, past: &bound{720, 721}},
		{name: "extra too long", request: extra(1, 721), code: CodeTooLong, past: &bound{720, 721}},
		{name: "no time to overflow", request: limitsOff(math.MaxInt), code: CodeTooLong, past: &bound{720, float64(math.MaxInt)}},
		{name: "the day's dollars", request: extra(300, 60)},
		{name: "a cent more", request: extra(300.01, 60), code: CodeOverDailyUSD, past: &bound{300, 300.01}},
		{name: "what is left", spent: 299, request: extra(1, 60)},
		{name: "more than is left", spent: 299, request: extra(2, 60), code: CodeOverDailyUSD, past: &bound{300, 301}},
		{name: "limits off with a dollar left", spent: 299, request: limitsOff(60)},
		{name: "limits off with none", spent: 300, request: limitsOff(60), code: CodeOverDailyUSD, past: &bound{300, 300}},
		{name: "nitro with none", spent: 300, request: mode("swarm", "nitro", 60), code: CodeOverDailyUSD, past: &bound{300, 300}},
		{name: "spare costs none", spent: 300, request: mode("swarm", "spare", 60)},
		{name: "nitro after the day's redemption", redeems: 1, request: mode("swarm", "nitro", 60), code: CodeOverDailyRedemptions, past: &bound{1, 2}},
		{name: "limits off after it", redeems: 1, request: limitsOff(60)},
		{name: "limited stays limited", request: mode("swarm", "limited", 60)},
		{name: "limited to free", request: mode("swarm", "free", 60), code: CodeModeNotAllowed},
		{name: "limited to off", request: mode("swarm", "off", 60), code: CodeModeNotAllowed},
		{name: "limited to control", request: mode("swarm", "control", 60), code: CodeModeNotAllowed},
		{name: "spare off", request: mode("long", "off", 60)},
		{name: "spare to spare", request: mode("long", "spare", 60)},
		{name: "spare to nitro", request: mode("long", "nitro", 60), code: CodeModeNotAllowed},
		{name: "spare to limited", request: mode("long", "limited", 60), code: CodeModeNotAllowed},
		{name: "spare to free", request: mode("long", "free", 60), code: CodeModeNotAllowed},
		{name: "the first key", request: mode("production", "limited", 60), code: CodeNotChangeable},
		{name: "a guaranteed key", request: mode("owner", "nitro", 60), code: CodeNotChangeable},
		{name: "a guaranteed limited key", request: mode("vip", "spare", 60), code: CodeNotChangeable},
		{name: "a free key", request: mode("probe", "spare", 60), code: CodeNotChangeable},
		{name: "a nitro key of the file", request: mode("turbo", "limited", 60), code: CodeNotChangeable},
		{name: "itself", request: mode("manager", "nitro", 60), code: CodeNotChangeable},
		{name: "an unknown key", request: mode("sk-pasted-by-mistake", "nitro", 60), code: CodeNotChangeable},
		{name: "a guarantee", request: ChangeRequest{Op: "guarantee", Key: "swarm", USD: ptr(5.0)}, code: CodeNotChangeable},
		{name: "enforce", request: ChangeRequest{Op: "enforce", State: "off"}, code: CodeNotChangeable},
		{name: "the cushion", request: ChangeRequest{Op: "cushion"}, code: CodeNotChangeable},
		{name: "unknown op", request: ChangeRequest{Op: "raise"}, code: CodeBadRequest},
		{name: "unknown mode", request: mode("swarm", "turbo", 60), code: CodeBadRequest},
		{name: "no minutes", request: ChangeRequest{Op: OpLimits, State: "off"}, code: CodeBadRequest},
		{name: "0 minutes", request: limitsOff(0), code: CodeBadRequest},
		{name: "negative minutes", request: limitsOff(-5), code: CodeBadRequest},
		{name: "negative dollars", request: extra(-5, 60), code: CodeBadRequest},
		{name: "no dollars", request: ChangeRequest{Op: OpExtra, Minutes: ptr(60)}, code: CodeBadRequest},
		{name: "dollars on limits", request: ChangeRequest{Op: OpLimits, State: "off", USD: ptr(5.0), Minutes: ptr(60)}, code: CodeBadRequest},
		{name: "default needs no minutes", request: ChangeRequest{Op: OpMode, Key: "swarm", Mode: "default"}},
		{name: "default on a guaranteed key", request: ChangeRequest{Op: OpMode, Key: "owner", Mode: "default"}, code: CodeNotChangeable},
		{name: "limits on needs no minutes", request: ChangeRequest{Op: OpLimits, State: "on"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			b := newBench(t)
			b.redemptions = test.redeems
			b.c.Overspent("swarm", "claude", test.spent, noon)
			if test.code == "" {
				b.must(test.request, noon)
				return
			}
			refusal := b.refused(test.request, noon, test.code)
			if strings.Contains(refusal.Message, "sk-pasted") {
				t.Errorf("the message repeats what was sent: %s", refusal.Message)
			}
			switch {
			case test.past == nil && (refusal.Bound != nil || refusal.Asked != nil):
				t.Errorf("a bound where none was passed: %+v", refusal)
			case test.past != nil && (refusal.Bound == nil || refusal.Asked == nil || *refusal.Bound != test.past.bound || *refusal.Asked != test.past.asked):
				t.Errorf("bound and asked: %+v, want %+v", refusal, *test.past)
			}
			if !b.c.LimitsOn(noon) || b.c.ExtraUSD(noon) != 0 || b.c.Mode("swarm", noon) != "limited" || b.c.Mode("long", noon) != "spare" {
				t.Error("a refused change is in force")
			}
		})
	}
}

func TestReasonThreadAndIDAreRequired(t *testing.T) {
	b := newBench(t)
	good := limitsOff(60)
	good.ID, good.Reason, good.Thread = "a", "r", "t"
	for name, spoil := range map[string]func(*ChangeRequest){
		"id": func(r *ChangeRequest) { r.ID = "" }, "id with a space": func(r *ChangeRequest) { r.ID = "a b" },
		"reason": func(r *ChangeRequest) { r.Reason = " " }, "thread": func(r *ChangeRequest) { r.Thread = "" },
		"line break": func(r *ChangeRequest) { r.Reason = "a\nb" }, "long": func(r *ChangeRequest) { r.Reason = strings.Repeat("a", 501) },
	} {
		request := good
		spoil(&request)
		if _, refusal := b.c.Change(t.Context(), "manager", request, at(noon)); refusal == nil || refusal.Code != CodeBadRequest {
			t.Errorf("%s: %+v", name, refusal)
		}
	}
	if _, refusal := b.c.Change(t.Context(), "manager", good, at(noon)); refusal != nil {
		t.Errorf("good: %+v", *refusal)
	}
}

func TestTheDaysDollarsEndWhatAllowedThem(t *testing.T) {
	b := newBench(t)
	b.must(limitsOff(720), noon)
	b.must(mode("pods", "nitro", 720), noon)
	b.must(mode("long", "off", 720), noon)
	b.must(extra(100, 720), noon)
	b.c.Overspent("swarm", "claude", 200, noon)
	b.c.Overspent("pods", "codex", 99, noon)
	if b.c.LimitsOn(noon) || b.c.Mode("pods", noon) != "nitro" || b.c.ExtraUSD(noon) != 1 {
		t.Fatalf("a dollar before the bound: %v %s %v", b.c.LimitsOn(noon), b.c.Mode("pods", noon), b.c.ExtraUSD(noon))
	}
	b.c.Overspent("swarm", "claude", 1, noon)
	if !b.c.LimitsOn(noon) || b.c.Mode("pods", noon) != "limited" || b.c.ExtraUSD(noon) != 0 {
		t.Error("something still lifts the pace at the bound")
	}
	if b.c.Mode("long", noon) != ModeOff {
		t.Error("a change that costs nothing ended with the dollars")
	}
	b.c.Tick(noon)
	if ended := b.events.reasons(EventChangeEnded); !slices.Equal(ended, []string{"dollars", "dollars", "dollars"}) {
		t.Errorf("ended: %v", ended)
	}
	next := noon.Add(12*time.Hour + time.Minute)
	b.c.Tick(next)
	if !b.c.LimitsOn(next) || b.c.ExtraUSD(next) != 0 {
		t.Error("an ended change came back with the new day")
	}
	b.must(extra(300, 60), next)
}

func TestExtrasAreUsedFirstEndingFirstAndCountOnce(t *testing.T) {
	b := newBench(t)
	b.must(extra(100, 240), noon)
	b.must(extra(50, 60), noon)
	b.refused(extra(151, 60), noon, CodeOverDailyUSD)
	b.c.Overspent("swarm", "claude", 60, noon)
	if got := b.c.ExtraUSD(noon); got != 90 {
		t.Errorf("left: %v", got)
	}
	b.c.Tick(noon)
	if ended := b.events.reasons(EventChangeEnded); !slices.Equal(ended, []string{"dollars"}) {
		t.Errorf("ended: %v", ended)
	}
	if got := b.c.ExtraUSD(noon.Add(4 * time.Hour)); got != 0 {
		t.Errorf("after its time: %v", got)
	}
	const bound, used, granted = 300, 60, 90
	b.refused(extra(bound-used-granted+0.5, 60), noon, CodeOverDailyUSD)
	b.must(extra(bound-used, 60), noon.Add(4*time.Hour))
}

func TestNitroAndLimitsOffDontUseExtras(t *testing.T) {
	b := newBench(t)
	b.must(extra(100, 240), noon)
	b.must(mode("pods", "nitro", 60), noon)
	b.c.Overspent("pods", "claude", 20, noon)
	if got := b.c.ExtraUSD(noon); got != 100 {
		t.Errorf("nitro used the extra: %v", got)
	}
	b.must(limitsOff(60), noon)
	b.c.Overspent("swarm", "claude", 20, noon)
	if got := b.c.ExtraUSD(noon); got != 100 {
		t.Errorf("limits off used the extra: %v", got)
	}
	const usedByLimitedKeys = 40
	b.c.Overspent("turbo", "claude", 1000, noon)
	b.c.Overspent("production", "claude", 1000, noon)
	b.c.Overspent("swarm", "claude", math.NaN(), noon)
	b.c.Overspent("swarm", "claude", -1000, noon)
	if status := b.describe("manager", noon); status.AgentBounds.ExtraUSDUsed != usedByLimitedKeys {
		t.Errorf("counted keys that the file leaves without a limit, or no amount at all: %v", status.AgentBounds.ExtraUSDUsed)
	}
	b.c.Overspent("vip", "claude", math.Inf(1), noon)
	if b.c.ExtraUSD(noon) != 0 || !b.c.LimitsOn(noon) {
		t.Error("an endless spend passed the bound")
	}
}

func TestChangesEndByTimeAndAreReplaced(t *testing.T) {
	b := newBench(t)
	b.must(mode("swarm", "nitro", 60), noon)
	b.must(mode("swarm", "spare", 30), noon)
	if got := b.c.Mode("swarm", noon); got != "spare" {
		t.Errorf("mode: %s", got)
	}
	half := noon.Add(30 * time.Minute)
	if got := b.c.Mode("swarm", half.Add(-time.Second)); got != "spare" {
		t.Errorf("just before the end: %s", got)
	}
	if got := b.c.Mode("swarm", half); got != "limited" {
		t.Errorf("at the end, before any tick: %s", got)
	}
	b.c.Tick(half.Add(time.Minute))
	b.must(limitsOff(60), half)
	b.must(ChangeRequest{Op: OpLimits, State: "on"}, half)
	if !b.c.LimitsOn(half) {
		t.Error("limits stayed off")
	}
	b.must(mode("long", "off", 60), half)
	b.must(ChangeRequest{Op: OpMode, Key: "long", Mode: "default"}, half)
	if got := b.c.Mode("long", half); got != "spare" {
		t.Errorf("default: %s", got)
	}
	if ended := b.events.reasons(EventChangeEnded); !slices.Equal(ended, []string{"cleared", "time", "cleared", "cleared"}) {
		t.Errorf("ended: %v", ended)
	}
}

func TestARepeatDoesNothingNew(t *testing.T) {
	b := newBench(t)
	request := extra(100, 60)
	request.ID = "same"
	first := b.must(request, noon)
	b.c.Overspent("swarm", "claude", 30, noon)
	again := func(when time.Time) {
		t.Helper()
		second := b.must(request, when)
		if !second.Until.Equal(*first.Until) || second.Value != first.Value || second.ID != first.ID {
			t.Errorf("the repeat answered %+v, not %+v", second, first)
		}
	}
	again(noon.Add(time.Minute))
	if got := b.c.ExtraUSD(noon.Add(time.Minute)); got != 70 {
		t.Errorf("left after a repeat: %v", got)
	}
	other := extra(200, 60)
	other.ID = "same"
	b.refused(other, noon, CodeIDReused)

	b.store.kill()
	b.restart(noon.Add(time.Minute))
	again(noon.Add(2 * time.Minute))
	b.store.batch()
	late := noon.Add(5 * time.Hour)
	b.c.Tick(late)
	b.store.batch()
	b.restart(late)
	again(late)
	b.refused(other, late, CodeIDReused)
	if got := b.c.ExtraUSD(late); got != 0 {
		t.Errorf("a repeat brought the extra back: %v", got)
	}
}

func TestTwoAtOnceCantBothTakeTheLastDollar(t *testing.T) {
	b := newBench(t)
	b.c.Overspent("swarm", "claude", 200, noon)
	var made, same sync.Map
	var group sync.WaitGroup
	for i := range 50 {
		group.Go(func() {
			request := extra(60, 60)
			request.ID, request.Reason, request.Thread = fmt.Sprintf("at-once-%d", i), "r", "t"
			if _, refusal := b.c.Change(context.Background(), "manager", request, at(noon)); refusal == nil {
				made.Store(i, true)
			} else if refusal.Code != CodeOverDailyUSD {
				t.Errorf("refused with %s", refusal.Code)
			}
		})
		group.Go(func() {
			request := mode("pods", "nitro", 60)
			request.ID, request.Reason, request.Thread = "one", "r", "t"
			change, refusal := b.c.Change(context.Background(), "manager", request, at(noon))
			if refusal != nil {
				t.Errorf("repeat refused: %+v", *refusal)
			}
			same.Store(change.Until.String(), true)
		})
		group.Go(func() { b.c.Mode("swarm", noon); b.c.ExtraUSD(noon); b.c.Tick(noon); b.describe("swarm", noon) })
	}
	group.Wait()
	count := func(m *sync.Map) (n int) {
		m.Range(func(any, any) bool { n++; return true })
		return n
	}
	if count(&made) != 1 || count(&same) != 1 || b.c.ExtraUSD(noon) != 60 {
		t.Errorf("%d extras made, %d answers, %v granted", count(&made), count(&same), b.c.ExtraUSD(noon))
	}
	if made := b.events.reasons(EventChange); len(made) != 2 {
		t.Errorf("%d changes in the feed", len(made))
	}
}

func TestAChangeThatCantBeSavedIsNotMade(t *testing.T) {
	b := newBench(t)
	b.store.failSave = errors.New("disk full")
	for _, request := range []ChangeRequest{limitsOff(60), mode("swarm", "nitro", 60), extra(10, 60)} {
		b.refused(request, noon, CodeNotReady)
	}
	if !b.c.LimitsOn(noon) || b.c.Mode("swarm", noon) != "limited" || b.c.ExtraUSD(noon) != 0 {
		t.Error("granted from memory")
	}
	b.store.failSave = nil
	b.store.batch()
	b.restart(noon)
	if !b.c.LimitsOn(noon) || b.c.ExtraUSD(noon) != 0 {
		t.Error("granted after a restart")
	}
}

func TestWhatCantBeReadGrantsNothing(t *testing.T) {
	b := newBench(t)
	b.must(limitsOff(720), noon)
	b.must(extra(100, 720), noon)
	b.c.Overspent("swarm", "claude", 250, noon)
	b.store.batch()
	b.store.failLoad = errors.New("unreadable")
	b.restart(noon)
	b.refused(extra(1, 60), noon, CodeNotReady)
	if !b.c.LimitsOn(noon) || b.c.ExtraUSD(noon) != 0 || b.c.Mode("swarm", noon) != "limited" || b.c.Mode("probe", noon) != "free" {
		t.Error("not the file's modes")
	}
	if status := b.describe("manager", noon); status.Limits != nil || status.AgentBounds != nil || status.Changes != nil {
		t.Error("the status claims to know")
	}
	b.c.Overspent("swarm", "claude", 20, noon)
	b.store.failLoad = nil
	b.c.Tick(noon)
	if b.c.LimitsOn(noon) || b.c.ExtraUSD(noon) != 30 {
		t.Errorf("once readable: limits on %v, extra %v", b.c.LimitsOn(noon), b.c.ExtraUSD(noon))
	}

	b.store.batch()
	b.store.disk[controlKey] = []byte(`{"v":2}`)
	b.restart(noon)
	b.refused(extra(1, 60), noon, CodeNotReady)
}

func TestARestartKeepsChangesAndTheDay(t *testing.T) {
	b := newBench(t)
	b.must(limitsOff(720), noon)
	b.must(mode("long", "off", 720), noon)
	b.c.Overspent("swarm", "claude", 280, noon)
	b.store.batch()
	const lostWithTheLastBatch = 5
	b.c.Overspent("swarm", "claude", lostWithTheLastBatch, noon)
	b.store.kill()
	later := noon.Add(time.Hour)
	b.restart(later)
	if b.c.LimitsOn(later) || b.c.Mode("long", later) != ModeOff {
		t.Error("a change is lost")
	}
	b.refused(extra(21, 60), later, CodeOverDailyUSD)
	b.c.Overspent("swarm", "claude", 20, later)
	b.store.batch()
	b.restart(later)
	if !b.c.LimitsOn(later) {
		t.Error("the day's dollars are renewed by a restart")
	}
	b.refused(limitsOff(60), later, CodeOverDailyUSD)
}

func TestAChangeThatRanOutWhileTheGatewayWasDownEndsAtItsOwnTime(t *testing.T) {
	b := newBench(t)
	b.must(limitsOff(60), noon)
	b.restart(noon.Add(3 * time.Hour))
	last := b.events.events[len(b.events.events)-1]
	if last.Kind != EventChangeEnded || last.Reason != "time" || !last.At.Equal(noon.Add(time.Hour)) {
		t.Errorf("the end: %+v", last)
	}
}

func TestAKillRightAfterAChangeKeepsIt(t *testing.T) {
	b := newBench(t)
	b.must(limitsOff(720), noon)
	b.must(ChangeRequest{Op: OpLimits, State: "on"}, noon)
	b.store.kill()
	b.restart(noon)
	if !b.c.LimitsOn(noon) {
		t.Error("limits are off again")
	}
}

func TestWhatIsBookedWhileAChangeIsSavedIsKeptAndDoesntUndoIt(t *testing.T) {
	b := newBench(t)
	b.store.beforeSave = func(key string) {
		if key == controlKey {
			b.c.Overspent("swarm", "claude", 7, noon)
		}
	}
	b.must(extra(100, 60), noon)
	b.store.beforeSave = nil
	b.store.batch()
	b.restart(noon)
	if status := b.describe("manager", noon); status.AgentBounds.ExtraUSDUsed != 7 || b.c.ExtraUSD(noon) != 100 {
		t.Errorf("used %v, extra %v", status.AgentBounds.ExtraUSDUsed, b.c.ExtraUSD(noon))
	}
}

func TestAClockSetBackGivesNothing(t *testing.T) {
	for name, restart := range map[string]bool{"running": false, "over a restart": true} {
		t.Run(name, func(t *testing.T) {
			b := newBench(t)
			back := func(now time.Time) {
				if restart {
					b.store.batch()
					b.restart(now)
				}
				b.c.Tick(now)
			}
			b.must(limitsOff(720), noon)
			b.c.Overspent("swarm", "claude", 200, noon)
			const left = 2 * time.Hour
			b.c.Tick(noon.Add(12*time.Hour - left))
			early := noon.Add(-30 * time.Hour)
			back(early)
			if b.c.LimitsOn(early.Add(left - time.Minute)) {
				t.Error("the change lost the time it had left")
			}
			if !b.c.LimitsOn(early.Add(left)) {
				t.Error("the change gained time")
			}
			b.refused(extra(101, 60), early, CodeOverDailyUSD)
			b.c.Overspent("swarm", "claude", 100, early)
			b.refused(extra(1, 60), early, CodeOverDailyUSD)
			usedDayAgain := early.Add(24 * time.Hour)
			b.c.Tick(usedDayAgain)
			b.refused(extra(101, 60), usedDayAgain, CodeOverDailyUSD)
			b.must(extra(100, 60), usedDayAgain)
		})
	}
}

func TestAClockThatWasYearsAheadLocksTheChangesUntilTheDayAfterTomorrow(t *testing.T) {
	b := newBench(t)
	ahead := noon.AddDate(3, 0, 0)
	b.c.Tick(ahead)
	b.c.Overspent("swarm", "claude", 300, ahead)
	b.c.Tick(noon)
	b.refused(extra(1, 60), noon, CodeOverDailyUSD)
	b.refused(extra(1, 60), noon.Add(24*time.Hour), CodeOverDailyUSD)
	b.must(extra(1, 60), noon.Add(48*time.Hour))
}

func TestACallThatBeganBeforeMidnightBooksToTheDayItEndsOn(t *testing.T) {
	b := newBench(t)
	midnight := noon.Add(12 * time.Hour)
	b.c.Tick(midnight)
	b.c.Overspent("swarm", "claude", 300, midnight.Add(-time.Hour))
	b.refused(extra(1, 60), midnight, CodeOverDailyUSD)
}

func TestTheDayIsTheBlocksAcrossTheClockChange(t *testing.T) {
	b := newBench(t)
	day, dayLasts := time.Date(2026, 11, 1, 4, 0, 0, 0, time.UTC), 25*time.Hour
	b.restart(day)
	b.c.Overspent("swarm", "claude", 300, day)
	b.refused(extra(1, 60), day.Add(dayLasts-time.Second), CodeOverDailyUSD)
	b.must(extra(1, 60), day.Add(dayLasts))
	if got := b.describe("manager", day).AgentBounds.RenewsAt; !got.Equal(day.Add(dayLasts)) {
		t.Errorf("renews at %v", got)
	}
}

func TestANewFileEndsWhatItDoesNotAllow(t *testing.T) {
	b := newBench(t)
	b.must(mode("swarm", "nitro", 720), noon)
	b.must(mode("pods", "nitro", 60), noon)
	b.must(limitsOff(60), noon)
	cfg := budgetBlock()
	cfg.Keys[3].Guarantee = map[string]config.KeyBudgetGuarantee{"claude": {USDPerDay: 1, USDPerWeek: 5}}
	b.c.Apply(cfg, noon)
	if b.c.Mode("swarm", noon) != "limited" || b.c.Mode("pods", noon) != "nitro" {
		t.Error("the file's guarantee doesn't protect the key")
	}
	cfg = budgetBlock()
	cfg.AgentLimits.MaxHours = 0.5
	b.c.Apply(cfg, noon)
	if b.c.Mode("pods", noon) != "limited" || !b.c.LimitsOn(noon) {
		t.Error("a change outlives a shorter bound")
	}
	absurd := math.MaxFloat64
	cfg.AgentLimits.MaxHours = absurd
	b.c.Apply(cfg, noon)
	b.must(limitsOff(minutesThatFitATime), noon)
	b.refused(limitsOff(minutesThatFitATime+1), noon, CodeTooLong)
	cfg.AgentLimits.ExtraUSDPerDay = 0
	b.c.Apply(cfg, noon)
	if !b.c.LimitsOn(noon) {
		t.Error("limits stay off without a dollar to spend")
	}
}

func TestNoSequencePassesTheDaysDollarsByMoreThanTheLastCall(t *testing.T) {
	const bound, dearestCall = 300, 8
	midnight := noon.Add(-12 * time.Hour)
	random := rand.New(rand.NewPCG(1, 2))
	for round := range 60 {
		b := newBench(t)
		now, spent := midnight, 0.0
		b.restart(now)
		for step := range 200 {
			now = now.Add(time.Duration(random.IntN(6)) * time.Minute)
			switch random.IntN(8) {
			case 0:
				b.ask(extra(random.Float64()*200, 1+random.IntN(800)), now)
			case 1:
				b.ask(limitsOff(1+random.IntN(800)), now)
			case 2:
				b.ask(mode("swarm", []string{"nitro", "spare", "default", "free"}[random.IntN(4)], 1+random.IntN(800)), now)
			case 3:
				b.store.batch()
				if random.IntN(4) == 0 {
					b.restart(now)
				}
			default:
				cost := random.Float64() * dearestCall
				if b.c.Mode("swarm", now) == "nitro" || !b.c.LimitsOn(now) || b.c.ExtraUSD(now) >= cost {
					spent += cost
					b.c.Overspent("swarm", "claude", cost, now)
				}
			}
			if spent > bound+dearestCall || b.c.ExtraUSD(now) > max(0, bound-spent)+1e-6 {
				t.Fatalf("round %d, step %d: spent %v, extra %v", round, step, spent, b.c.ExtraUSD(now))
			}
		}
	}
}

func (b *bench) describe(caller string, now time.Time) *Status {
	status := &Status{You: Caller{Key: caller, Role: b.c.Role(caller)}, Providers: []ProviderStatus{{Provider: "claude"}}}
	for _, key := range budgetBlock().Keys {
		status.Keys = append(status.Keys, KeyStatus{Key: key.Name})
	}
	b.c.Describe(status, now)
	return status
}

func TestTheStatusOfTheChanges(t *testing.T) {
	b := newBench(t)
	b.redemptions = 1
	fields := func(value any) string {
		data, errMarshal := json.Marshal(value)
		if errMarshal != nil {
			t.Fatal(errMarshal)
		}
		return string(data)
	}
	want := func(name string, value any, text string) {
		t.Helper()
		if got := fields(value); got != text {
			t.Errorf("%s\n got %s\nwant %s", name, got, text)
		}
	}
	status := b.describe("manager", noon)
	want("limits on", status.Limits, `{"on":true,"off_until":null,"set_by_thread":null,"reason":null}`)
	want("bounds", status.AgentBounds, `{"extra_usd_used":0,"extra_usd_max":300,"redemptions_used":1,"redemptions_max":1,"max_minutes":720,"renews_at":"2026-12-26T05:00:00Z"}`)
	want("no changes", status.Changes, `[]`)

	b.redemptions = 0
	b.must(mode("swarm", "nitro", 180), noon)
	b.must(limitsOff(360), noon)
	b.must(extra(99.5, 240), noon)
	b.must(mode("long", "off", 60), noon)
	b.c.Overspent("swarm", "claude", 1.23456, noon)
	status = b.describe("manager", noon)
	const by = `"reason":"work that can't wait","thread":"thread:budget"}`
	nitro := `{"id":"id-1","op":"mode","key":"swarm","value":"nitro","until":"2026-12-25T20:00:00Z",` + by
	off := `{"id":"id-2","op":"limits","value":"off","until":"2026-12-25T23:00:00Z",` + by
	more := `{"id":"id-3","op":"extra","value":99.5,"until":"2026-12-25T21:00:00Z",` + by
	long := `{"id":"id-4","op":"mode","key":"long","value":"off","until":"2026-12-25T18:00:00Z",` + by
	want("changes", status.Changes, "["+nitro+","+off+","+more+","+long+"]")
	want("limits off", status.Limits, `{"on":false,"off_until":"2026-12-25T23:00:00Z","set_by_thread":"thread:budget","reason":"work that can't wait"}`)
	if status.AgentBounds.ExtraUSDUsed != 1.23 {
		t.Errorf("used: %v", status.AgentBounds.ExtraUSDUsed)
	}
	swarm, owner := status.Keys[3], status.Keys[1]
	if swarm.Mode != "nitro" || swarm.ModeInFile != "limited" || !swarm.ModeUntil.Equal(noon.Add(3*time.Hour)) || *swarm.SetByThread != "thread:budget" || *swarm.Reason != "work that can't wait" {
		t.Errorf("swarm: %s", fields(swarm))
	}
	if owner.Mode != "free" || owner.ModeInFile != "free" || owner.ModeUntil != nil || owner.SetByThread != nil || owner.Reason != nil {
		t.Errorf("owner: %s", fields(owner))
	}
	want("a reader's changes", b.describe("swarm", noon).Changes, "["+nitro+","+off+","+more+"]")
}

func TestWithoutABlockNothingIsInForce(t *testing.T) {
	b := newBench(t)
	b.must(limitsOff(60), noon)
	b.c.Apply(nil, noon)
	if b.c.Enabled() || !b.c.LimitsOn(noon) || b.c.Mode("long", noon) != "free" || b.c.Spare("claude", noon) {
		t.Error("a change applies without a block")
	}
	b.c.Tick(noon)
	b.c.Apply(budgetBlock(), noon)
	if b.c.LimitsOn(noon) {
		t.Error("the change is lost once the block is back")
	}
}

func TestWithoutABlockARefusalIsNeitherToldNorRead(t *testing.T) {
	b := &bench{t: t, store: newDiskStore(), events: &eventLog{}}
	b.store.failLoad = errors.New("asked")
	b.c = NewControl(Neighbours{Store: b.store, Feed: b.events}, ControlDeps{})
	b.refused(limitsOff(60), noon, CodeNotReady)
	if refusal := b.c.Malformed("swarm", "", "no JSON"); refusal.Code != CodeNotReady {
		t.Errorf("malformed: %+v", refusal)
	}
	if told := b.events.reasons(EventChangeRefused); len(told) != 0 || b.c.saidUnreadable {
		t.Errorf("told %v, store read: %v", told, b.c.saidUnreadable)
	}
	b.c.Apply(budgetBlock(), noon)
	b.c.Malformed("swarm", "", "no JSON")
	if told := b.events.reasons(EventChangeRefused); len(told) != 1 || told[0] != CodeNotManager {
		t.Errorf("with a block: %v", told)
	}
}

func TestAChangeIsMadeThoughItsCallerHangsUp(t *testing.T) {
	b := newBench(t)
	hungUp, hangUp := context.WithCancel(t.Context())
	hangUp()
	request := extra(100, 60)
	request.ID, request.Reason, request.Thread = "hung-up", "r", "t"
	if _, refusal := b.c.Change(hungUp, "manager", request, at(noon)); refusal != nil {
		t.Fatalf("refused: %+v", *refusal)
	}
	b.store.kill()
	b.restart(noon)
	if got := b.c.ExtraUSD(noon); got != 100 {
		t.Errorf("left after a kill: %v", got)
	}
}

func TestReadersDontWaitForTheDisk(t *testing.T) {
	b := newBench(t)
	answered := make(chan struct{})
	b.store.beforeSave = func(string) {
		go func() {
			b.c.Mode("swarm", noon)
			b.c.LimitsOn(noon)
			b.c.ExtraUSD(noon)
			b.c.Spare("claude", noon)
			b.describe("manager", noon)
			close(answered)
		}()
		<-answered
	}
	b.must(extra(100, 60), noon)
}

func TestAChangeWaitsForTheOneBeingSaved(t *testing.T) {
	b := newBench(t)
	second := make(chan *APIError, 1)
	b.store.beforeSave = func(string) {
		b.store.beforeSave = nil
		go func() {
			request := extra(200, 60)
			request.ID, request.Reason, request.Thread = "second", "r", "t"
			_, refusal := b.c.Change(context.Background(), "manager", request, at(noon))
			second <- refusal
		}()
		for range 100_000 {
			if len(second) > 0 {
				break
			}
			runtime.Gosched()
		}
	}
	b.must(extra(200, 60), noon)
	if refusal := <-second; refusal == nil || refusal.Code != CodeOverDailyUSD {
		t.Errorf("the second took what the first was being saved for: %+v", refusal)
	}
	if got := b.c.ExtraUSD(noon); got != 200 {
		t.Errorf("granted: %v", got)
	}
}

func TestARefusedChangeThatReachedTheDiskIsTakenBack(t *testing.T) {
	b := newBench(t)
	b.store.failsAfterSaving = errors.New("no answer from the disk")
	b.refused(limitsOff(60), noon, CodeNotReady)
	b.store.failsAfterSaving = nil
	b.store.batch()
	b.restart(noon)
	if !b.c.LimitsOn(noon) {
		t.Error("a change that was refused is in force after a restart")
	}
}

func TestAKeyThatLosesControlWhileItAsksChangesNothing(t *testing.T) {
	b := newBench(t)
	b.store.beforeLoad = func(key string) {
		if strings.HasPrefix(key, changeKey) {
			demoted := budgetBlock()
			demoted.Keys[len(demoted.Keys)-1].Mode = config.KeyBudgetModeFree
			b.c.Apply(demoted, noon)
		}
	}
	b.refused(limitsOff(60), noon, CodeNotManager)
}
