package keybudget

import (
	"context"
	"errors"
	"fmt"
	"math"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/MoeForge/moego/json"
)

func returnsSoon(t *testing.T, what string, call func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); call() }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s never returned", what)
	}
}

func survives(call func()) {
	defer func() { _ = recover() }()
	call()
}

func TestARepeatDoesNothingNewLongAfterAKill(t *testing.T) {
	b := newBench(t)
	off := limitsOff(60)
	off.ID = "off"
	b.must(off, noon)
	b.must(ChangeRequest{Op: OpLimits, State: "on"}, noon)
	b.store.kill()
	b.restart(noon)
	later := noon.Add(61 * time.Minute)
	b.c.Tick(later)
	b.store.batch()
	b.must(off, later.Add(time.Minute))
	if !b.c.LimitsOn(later.Add(time.Minute)) {
		t.Error("the repeat lifted the limits again")
	}
}

func TestNoEndIsToldThatAKillTakesBack(t *testing.T) {
	store := newDiskStore()
	feed := NewEventFeed(store, func() time.Time { return noon })
	b := &bench{t: t, store: store}
	restart := func() {
		b.c = NewControl(Neighbours{Store: store, Feed: feed}, ControlDeps{})
		b.c.Apply(budgetBlock(), noon)
		b.c.Tick(noon)
	}
	restart()
	b.must(limitsOff(720), noon)
	b.c.Overspent("swarm", "claude", 290, noon)
	store.batch()
	b.c.Overspent("swarm", "claude", 10, noon)
	told := func() bool {
		if errFlush := feed.Flush(t.Context(), noon); errFlush != nil {
			t.Fatal(errFlush)
		}
		page, errPage := feed.Page("", 100, everything, noon)
		if errPage != nil {
			t.Fatal(errPage)
		}
		for _, event := range page.Events {
			if event.Kind == EventChangeEnded {
				return true
			}
		}
		return false
	}
	toldBeforeTheKill := told()
	store.kill()
	restart()
	if toldBeforeTheKill && !b.c.LimitsOn(noon) {
		t.Error("the feed tells an end, and the change is in force again")
	}
	b.c.Overspent("swarm", "claude", 10, noon)
	b.c.Tick(noon)
	store.kill()
	restart()
	if !told() || !b.c.LimitsOn(noon) {
		t.Error("the end isn't told after a tick, or a kill takes it back")
	}
}

func TestAClockFarAheadForAMomentRenewsNothing(t *testing.T) {
	b := newBench(t)
	b.c.Overspent("swarm", "claude", 300, noon)
	b.c.Tick(noon.AddDate(0, 0, 40))
	b.c.Tick(noon)
	b.refused(extra(1, 60), noon, CodeOverDailyUSD)
}

func TestRedemptionsThatFailBlockNobody(t *testing.T) {
	b := newBench(t)
	for _, fails := range []func(time.Time) (int, bool){
		func(time.Time) (int, bool) { panic("redemptions") },
		func(time.Time) (int, bool) { return 0, false },
	} {
		b.c.deps.Redemptions = fails
		survives(func() { b.refused(mode("swarm", "nitro", 60), noon, CodeNotReady) })
		survives(func() {
			if b.describe("manager", noon).AgentBounds != nil {
				t.Error("the status claims to know the day's redemptions")
			}
		})
	}
	returnsSoon(t, "Mode after a panic", func() { b.c.Mode("production", noon) })

	b = newBench(t)
	b.c.deps.Redemptions = func(time.Time) (int, bool) {
		returnsSoon(t, "Overspent beside the count", func() { b.c.Overspent("swarm", "claude", 1, noon) })
		return 0, true
	}
	b.must(mode("swarm", "nitro", 60), noon)
	b.describe("manager", noon)
}

func TestLevelsThatPanicDontStopTheGateway(t *testing.T) {
	b := newSpareBench(t)
	b.fill(open, noon)
	b.c.deps.Levels = func() []LoginLevels { panic("levels") }
	defer func() {
		if recovered := recover(); recovered != nil {
			t.Errorf("reached the gateway: %v", recovered)
		}
	}()
	b.c.Tick(noon.Add(time.Second))
	b.c.Forecast(9, noon.Add(time.Second))
	if b.c.Spare("claude", noon.Add(time.Second)) {
		t.Error("served")
	}
	b.c.deps.Enabled = func(string) bool { panic("enabled") }
	b.c.deps.Levels = func() []LoginLevels {
		return []LoginLevels{{Provider: "claude", ReadAt: noon, FreeResets: 1, FreeUntil: noon.Add(time.Hour)}}
	}
	b.c.Forecast(9, noon)
}

func TestSpareDoesntWaitForAReadOfTheDisk(t *testing.T) {
	b := newSpareBench(t)
	asked := false
	b.store.beforeLoad = func(key string) {
		if key == spareKey {
			asked = true
			returnsSoon(t, "Spare during a read", func() { b.c.Spare("claude", noon) })
		}
	}
	b.start(noon)
	if !asked {
		t.Error("nothing was read")
	}
}

func TestAKeyOrAnEmailInTheTextIsHidden(t *testing.T) {
	store := newDiskStore()
	feed := NewEventFeed(store, func() time.Time { return noon })
	c := NewControl(Neighbours{Store: store, Feed: feed}, ControlDeps{})
	c.Apply(budgetBlock(), noon)
	c.Tick(noon)
	const key, email = "sk-marker-pasted-by-mistake", "marker-person@example.com"
	request := limitsOff(60)
	request.ID, request.Reason, request.Thread = "1", "for "+email+" with "+key, "thread:"+key
	change, refusal := c.Change(t.Context(), "manager", request, at(noon))
	if refusal != nil {
		t.Fatalf("refused: %+v", *refusal)
	}
	if again, refusal := c.Change(t.Context(), "manager", request, at(noon)); refusal != nil || again.Reason != change.Reason {
		t.Errorf("the repeat: %+v %+v", again, refusal)
	}
	c.Malformed("swarm", email, "bad")
	request.ID = key
	if _, refusal := c.Change(t.Context(), "manager", request, at(noon)); refusal == nil || refusal.Code != CodeBadRequest {
		t.Errorf("an id that is a key: %+v", refusal)
	}
	if errFlush := feed.Flush(t.Context(), noon); errFlush != nil {
		t.Fatal(errFlush)
	}
	store.batch()
	status := &Status{You: Caller{Key: "swarm", Role: RoleReader}}
	c.Describe(status, noon)
	shown, errMarshal := json.Marshal(status)
	if errMarshal != nil {
		t.Fatal(errMarshal)
	}
	all := string(shown) + fmt.Sprint(change)
	for name, value := range store.disk {
		all += name + string(value)
	}
	for _, secret := range []string{key, email} {
		if strings.Contains(all, secret) {
			t.Errorf("%s is kept or shown", secret)
		}
	}

	const thread = "thread:delegated-task:command%3Amcp%3A00000000-0000-4000-8000-000000000000%3Adelegate-task%3Aask-something-long-1"
	plain := limitsOff(60)
	plain.ID, plain.Reason, plain.Thread = "2", "a…@example.com is at 97%, a task-force needs it", thread
	if change, refusal := c.Change(t.Context(), "manager", plain, at(noon)); refusal != nil || change.Thread != thread || change.Reason != plain.Reason {
		t.Errorf("ordinary text was changed: %+v %+v", change, refusal)
	}
}

func TestSpareIsClosedWhileTheChangesCantBeRead(t *testing.T) {
	b := newSpareBench(t)
	b.fill(open, noon)
	request := mode("long", "off", 720)
	request.ID, request.Reason, request.Thread = "1", "r", "t"
	if _, refusal := b.c.Change(context.Background(), "manager", request, at(noon)); refusal != nil {
		t.Fatalf("refused: %+v", *refusal)
	}
	b.store.disk[controlKey] = []byte(`{"v":2}`)
	b.start(noon)
	if b.c.Spare("claude", noon) {
		t.Error("open, though a change may have turned the key off")
	}
}

func TestAClosingIsShownOnlyOnceItIsSaved(t *testing.T) {
	b := newSpareBench(t)
	b.fill(open, noon)
	b.store.failSave = errors.New("disk full")
	b.fill(0, noon.Add(2*time.Minute))
	shownBeforeTheKill := b.status(noon.Add(2 * time.Minute)).LastClosedAt
	b.store.kill()
	b.store.failSave = nil
	b.start(noon.Add(10 * time.Minute))
	after := b.status(noon.Add(10 * time.Minute)).LastClosedAt
	if shownBeforeTheKill != nil && !after.Equal(*shownBeforeTheKill) {
		t.Errorf("closed at %v, and after a kill at %v", shownBeforeTheKill, after)
	}
}

func TestLimitsThatAreOffForAMomentAtAStartKeepTheSpell(t *testing.T) {
	b := newSpareBench(t)
	b.fill(open, noon)
	b.enforcing = false
	b.start(noon.Add(time.Minute))
	if b.c.Spare("claude", noon.Add(time.Minute)) {
		t.Error("served while the limits are off")
	}
	b.enforcing = true
	b.tick(noon.Add(2 * time.Minute))
	if !b.c.Spare("claude", noon.Add(2*time.Minute)) || !b.status(noon.Add(2*time.Minute)).Since.Equal(noon) {
		t.Errorf("the spell ended: %+v", b.status(noon.Add(2*time.Minute)))
	}
}

func TestKeysWithoutANameDontSeeEachOther(t *testing.T) {
	if SeenBy(Caller{Key: OtherKey, Role: RoleReader})(Event{Kind: EventChangeRefused, Key: OtherKey}) {
		t.Error("one unnamed key reads what another did")
	}
}

func TestNoChangeSharesAnEventIDWithAnEnd(t *testing.T) {
	made := changeMade(changeRecord{Change: Change{ID: "ended-5"}})
	ended := changeEnded(changeRecord{Change: Change{ID: "5"}})
	if made.ID == ended.ID {
		t.Errorf("both are %s", made.ID)
	}
}

func TestAnEndDuringTheSaveOfAnotherChangeWaitsForItsOwn(t *testing.T) {
	b := newBench(t)
	b.must(limitsOff(720), noon)
	b.store.beforeSave = func(string) {
		b.store.beforeSave = nil
		b.c.Overspent("swarm", "claude", 300, noon)
	}
	b.must(mode("long", "off", 60), noon)
	if told := b.events.reasons(EventChangeEnded); len(told) != 0 {
		t.Errorf("told %v, and the disk doesn't hold it", told)
	}
	b.c.Tick(noon)
	b.c.Tick(noon)
	if told := b.events.reasons(EventChangeEnded); len(told) != 1 {
		t.Errorf("told %v, not once", told)
	}
}

func TestAClosingThatCantBeSavedStillEndsTheSpell(t *testing.T) {
	b := newSpareBench(t)
	b.fill(open, noon)
	b.store.failSave = errors.New("disk full")
	b.fill(keep, noon.Add(time.Minute))
	b.store.failSave = nil
	b.fill(open-1, noon.Add(2*time.Minute))
	later := noon.Add(3 * time.Minute)
	if b.c.Spare("claude", later) {
		t.Error("open again below three hours")
	}
	if status := b.status(later); status.LastClosedAt == nil || !status.LastClosedAt.Equal(noon.Add(time.Minute)) {
		t.Errorf("status: %+v", status)
	}
}

func TestAClockSetBackForAMomentRenewsNothing(t *testing.T) {
	for _, days := range []int{1, 2, 3, 40} {
		b := newBench(t)
		b.c.Overspent("swarm", "claude", 200, noon)
		wrong := noon.AddDate(0, 0, -days)
		b.c.Tick(wrong)
		b.c.Overspent("swarm", "claude", 60, wrong)
		b.c.Tick(wrong.Add(-48 * time.Hour))
		b.store.batch()
		b.restart(noon.Add(time.Minute))
		b.refused(extra(101, 60), noon.Add(time.Minute), CodeOverDailyUSD)
		if used := b.describe("manager", noon.Add(time.Minute)).AgentBounds.ExtraUSDUsed; used != 200 {
			t.Errorf("%d days back and again right: $%v used", days, used)
		}
		b.c.Tick(noon.Add(24 * time.Hour))
		b.must(extra(300, 60), noon.Add(24*time.Hour))
	}
}

func TestWhatIsLeftCanBeGranted(t *testing.T) {
	for _, used := range []float64{1.234, 1.236, 0.005, 299.994} {
		b := newBench(t)
		b.c.Overspent("swarm", "claude", used, noon)
		left := roundUSD(300 - used)
		refusal := b.refused(extra(left+0.01, 60), noon, CodeOverDailyUSD)
		if !strings.HasPrefix(refusal.Message, dollars(left)+" of today's") {
			t.Errorf("$%v used: %s", used, refusal.Message)
		}
		b.must(extra(left, 60), noon)
	}
	b := newBench(t)
	b.c.Overspent("swarm", "claude", 299.999, noon)
	b.refused(extra(0.004, 60), noon, CodeOverDailyUSD)
}

func TestAnAbsurdAmountIsRefusedWithAnAnswerThatCanBeSent(t *testing.T) {
	b := newBench(t)
	for _, usd := range []float64{1e10, 1e307, math.MaxFloat64} {
		if _, errMarshal := json.Marshal(b.refused(extra(usd, 60), noon, CodeBadRequest)); errMarshal != nil {
			t.Errorf("$%v: %v", usd, errMarshal)
		}
	}
}

func TestTheStatusOfSpareKeepsItsTimesAndNamesNoDollarsWhileThePotIsUnknown(t *testing.T) {
	b := newSpareBench(t)
	noDollars := func(when string, now time.Time, open bool, since time.Time) {
		t.Helper()
		status := b.status(now)
		if status == nil || status.Open != open || !At(since).Equal(*status.Since) {
			t.Fatalf("%s: %+v", when, status)
		}
		if status.USDNow != nil || status.USDExpected != nil || status.OpensAtUSD != nil || status.ClosesAtUSD != nil {
			t.Errorf("%s: a number nobody has: %+v", when, status)
		}
	}
	b.fill(open, noon)
	b.pot.state.Known = false
	b.tick(noon.Add(time.Minute))
	noDollars("in an open spell", noon.Add(time.Minute), true, noon)
	b.pot.state.Known = true
	b.fill(0, noon.Add(2*time.Minute))
	if status := b.status(noon.Add(2 * time.Minute)); *status.USDNow != 0 || *status.OpensAtUSD != open || *status.ClosesAtUSD != keep {
		t.Errorf("closed, with a known pot: %+v", status)
	}
	b.enforcing = false
	b.start(noon.Add(3 * time.Minute))
	noDollars("closed, after a restart", noon.Add(3*time.Minute), false, noon)
	if closed := b.status(noon.Add(3 * time.Minute)); !closed.LastClosedAt.Equal(noon.Add(2 * time.Minute)) {
		t.Errorf("last closed at %v", closed.LastClosedAt)
	}
}

func (s *diskStore) hangsAt(prefix string) (reads *atomic.Int32, answer func()) {
	reads, goOn := &atomic.Int32{}, make(chan struct{})
	s.beforeLoad = func(key string) {
		if strings.HasPrefix(key, prefix) {
			reads.Add(1)
			<-goOn
		}
	}
	return reads, sync.OnceFunc(func() { close(goOn); synctest.Wait() })
}

func (b *bench) refusedWithin(limit time.Duration, request ChangeRequest) {
	b.t.Helper()
	asked := time.Now()
	b.refused(request, noon, CodeNotReady)
	if waited := time.Since(asked); waited > limit {
		b.t.Errorf("refused after %v, want %v at most", waited, limit)
	}
}

func TestAStoreThatHangsDoesntHoldUpAChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t)
		b.must(limitsOff(720), noon)
		b.must(extra(100, 720), noon)
		b.c.Overspent("swarm", "claude", 250, noon)
		b.store.batch()
		reads, answer := b.store.hangsAt(controlKey)
		defer answer()
		started := time.Now()
		b.restart(noon)
		if waited := time.Since(started); waited != loadingTimeout {
			t.Errorf("the first look waited %v, want %v", waited, loadingTimeout)
		}
		b.refusedWithin(0, limitsOff(60))
		b.c.Tick(noon)
		if got := reads.Load(); got != 1 {
			t.Errorf("%d reads wait for the store, want 1", got)
		}
		if !b.c.LimitsOn(noon) || b.c.ExtraUSD(noon) != 0 {
			t.Error("a change is in force before it could be read")
		}

		answer()
		b.must(mode("long", "off", 60), noon)
		if b.c.LimitsOn(noon) || b.c.ExtraUSD(noon) != 50 || b.c.Mode("long", noon) != ModeOff {
			t.Errorf("once it answers: limits on %v, extra %v, long is %s", b.c.LimitsOn(noon), b.c.ExtraUSD(noon), b.c.Mode("long", noon))
		}
		b.c.Tick(noon)
		if got := reads.Load(); got != 1 || b.c.ExtraUSD(noon) != 50 {
			t.Errorf("read %d times, extra %v", got, b.c.ExtraUSD(noon))
		}
	})
}

func TestAChangeDuringTheFirstReadWaitsForItAndLoadsOnce(t *testing.T) {
	b := newBench(t)
	b.must(extra(100, 720), noon)
	b.c.Overspent("swarm", "claude", 20, noon)
	b.store.batch()
	reading, goOn := make(chan struct{}), make(chan struct{})
	var reads atomic.Int32
	b.store.beforeLoad = func(key string) {
		if key == controlKey && reads.Add(1) == 1 {
			close(reading)
			<-goOn
		}
	}
	b.c = NewControl(Neighbours{Store: b.store, Feed: b.events}, ControlDeps{})
	b.c.Apply(budgetBlock(), noon)
	var both sync.WaitGroup
	both.Go(func() { b.c.Tick(noon) })
	<-reading
	asking := make(chan struct{})
	var refusal *APIError
	both.Go(func() {
		request := limitsOff(60)
		request.ID, request.Reason, request.Thread = "second", "r", "t"
		_, refusal = b.c.Change(context.Background(), "manager", request, func() time.Time { close(asking); return noon })
	})
	<-asking
	for range 1000 {
		runtime.Gosched()
	}
	close(goOn)
	both.Wait()
	if refusal != nil {
		t.Errorf("refused, though the store answered: %+v", *refusal)
	}
	if got := reads.Load(); got != 1 || b.c.ExtraUSD(noon) != 80 {
		t.Errorf("read %d times, extra %v", got, b.c.ExtraUSD(noon))
	}
}

func TestAHangingLookForAnEarlierChangeDoesntHoldUpTheNext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t)
		made := mode("long", "off", 60)
		made.ID = "made"
		b.must(made, noon)
		b.store.batch()
		b.store.disk[changeKey+"aged"] = b.store.disk[changeKey+"made"]
		reads, answer := b.store.hangsAt(changeKey)
		defer answer()

		aged := mode("swarm", "off", 60)
		aged.ID = "aged"
		b.refusedWithin(loadingTimeout, aged)
		b.refusedWithin(0, extra(100, 60))
		if got := reads.Load(); got != 1 {
			t.Errorf("%d reads wait for the store, want 1", got)
		}

		answer()
		b.must(extra(100, 60), noon)
		b.refused(aged, noon, CodeIDReused)
	})
}

func TestARepeatTakesTheLateAnswerForItsOwnID(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t)
		request := mode("long", "off", 60)
		request.ID = "made"
		first := b.must(request, noon)
		b.store.batch()
		delete(b.store.disk, controlKey)
		b.restart(noon)
		reads, answer := b.store.hangsAt(changeKey)
		defer answer()
		b.refusedWithin(loadingTimeout, request)
		answer()
		if again := b.must(request, noon.Add(time.Minute)); !again.Until.Equal(*first.Until) || again.ID != first.ID {
			t.Errorf("the repeat got %+v, want %+v", again, first)
		}
		if got := reads.Load(); got != 1 {
			t.Errorf("read %d times, want 1", got)
		}
		if b.c.Mode("long", noon) == ModeOff {
			t.Error("the repeat made the change again")
		}
	})
}

func TestALateErrorIsReadAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newBench(t)
		b.must(limitsOff(720), noon)
		b.store.batch()
		_, answer := b.store.hangsAt(controlKey)
		defer answer()
		b.restart(noon)
		b.store.failLoad = errors.New("unreadable")
		answer()
		b.store.failLoad = nil
		b.must(extra(100, 60), noon)
		if b.c.LimitsOn(noon) {
			t.Error("the change made earlier is lost")
		}
	})
}

func TestAStoreThatBreaksDownWhileItReadsRefusesAChange(t *testing.T) {
	b := newBench(t)
	b.must(limitsOff(720), noon)
	b.store.batch()
	b.store.beforeLoad = func(key string) {
		if key == controlKey {
			panic("a page is broken")
		}
	}
	b.restart(noon)
	b.refused(extra(100, 60), noon, CodeNotReady)
	b.store.beforeLoad = nil
	b.must(extra(100, 60), noon)
	if b.c.LimitsOn(noon) {
		t.Error("the change made earlier is lost")
	}
}
