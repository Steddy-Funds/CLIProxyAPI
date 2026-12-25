package keybudget

import (
	"context"
	"crypto/sha256"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type capBench struct {
	t        *testing.T
	cap      *ChildCap
	children *ChildKeys
	ledger   *gateLedger
}

func newCapBench(t *testing.T, capUSD *float64) *capBench {
	b := &capBench{t: t, children: NewChildKeys(), ledger: &gateLedger{recent: map[string]float64{}}}
	b.children.SetParents([]string{"agents"})
	b.put(capUSD)
	b.cap = NewChildCap(b.children, b.ledger, func(reached func()) { reached() })
	return b
}

func (b *capBench) put(capUSD *float64) {
	b.t.Helper()
	child := Child{ID: "child-1", Parent: "agents", CapUSD: capUSD, ExpiresAt: testNow.Add(time.Hour)}
	if _, err := b.children.Put(child, sha256.Sum256([]byte("child-1")), testNow); err != nil {
		b.t.Fatal(err)
	}
}

func (b *capBench) spend(usd float64) { b.children.Book("child-1", ChildUse{USD: usd}, testNow) }

func (b *capBench) admit(providers ...string) (end func(), denied *auth.ChildKeyDenied) {
	return b.cap.AdmitChild(b.t.Context(), "child-1", "agents", providers, testNow)
}

func (b *capBench) wantServed(when string) (end func()) {
	b.t.Helper()
	end, denied := b.admit("claude")
	if denied != nil {
		b.t.Fatalf("%s: %v", when, denied)
	}
	return end
}

func (b *capBench) wantRefused(when string) {
	b.t.Helper()
	if _, denied := b.admit("claude"); denied == nil || denied.ErrorCode() != "child_key_spent" {
		b.t.Fatalf("%s: %v", when, denied)
	}
}

func (b *capBench) refused() int64 { return b.children.byID["child-1"].refused }

func TestAChildIsRefusedAtItsCap(t *testing.T) {
	b := newCapBench(t, new(2.0))
	b.wantServed("a new child")()
	b.spend(1.9999)
	b.wantServed("just below the cap")()
	b.spend(0.0001)
	b.wantRefused("at the cap")
	b.put(new(3.0))
	b.wantServed("a raised cap")()
	b.put(new(1.0))
	b.wantRefused("a cap lowered below what is used")
	b.put(nil)
	b.wantServed("no cap")()
	b.put(new(0.0))
	b.wantRefused("a cap of nothing")
	if got := b.refused(); got != 3 {
		t.Errorf("%d refusals counted, want 3", got)
	}
}

func TestAChildWhoseCentsDontAddUpInBinaryIsRefusedAtItsCap(t *testing.T) {
	b := newCapBench(t, new(0.3))
	for range 3 {
		b.spend(0.1)
	}
	b.wantRefused("three times ten cents")
	b = newCapBench(t, new(0.8))
	for range 8 {
		b.spend(0.1)
	}
	b.wantRefused("eight times ten cents")
}

func TestCallsUnderWayCountWithWhatACallOfTheParentCosts(t *testing.T) {
	b := newCapBench(t, new(10.0))
	b.ledger.recent["agents"] = 4
	var ends []func()
	for range 3 {
		ends = append(ends, b.wantServed("below the cap with the calls under way"))
	}
	b.wantRefused("$12 are under way")
	ends[0]()
	b.wantServed("one of them ended and cost nothing")
}

func TestACallOfUnknownCostCountsAQuarter(t *testing.T) {
	b := newCapBench(t, new(0.5))
	b.wantServed("the first")
	b.wantServed("the second")
	b.wantRefused("$0.50 are under way")
}

func TestOfTenCallsAtOnceOnlyWhatFitsGetsThrough(t *testing.T) {
	for _, room := range []struct {
		capUSD, usedUSD, callUSD float64
		want                     int64
	}{{10, 9, 1, 1}, {10, 9.5, 1, 1}, {10, 7, 1, 3}, {10, 10, 1, 0}, {0, 0, 1, 0}, {10, 0, 0.1, 10}} {
		b := newCapBench(t, &room.capUSD)
		b.ledger.recent["agents"] = room.callUSD
		b.spend(room.usedUSD)
		var served atomic.Int64
		var calls sync.WaitGroup
		for range 10 {
			calls.Go(func() {
				if _, denied := b.admit("claude"); denied == nil {
					served.Add(1)
				}
			})
		}
		calls.Wait()
		if served.Load() != room.want || b.refused() != 10-room.want {
			t.Errorf("$%v of $%v used, $%v a call: %d served and %d refused, want %d served", room.usedUSD, room.capUSD, room.callUSD, served.Load(), b.refused(), room.want)
		}
	}
}

func TestTheNextCallWaitsUntilTheLastOneIsBooked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newCapBench(t, new(2.0))
		var reached func()
		b.cap = NewChildCap(b.children, b.ledger, func(done func()) { reached = done })
		b.wantServed("a new child")()
		go func() {
			time.Sleep(longestWaitForABooking / 2)
			b.spend(5)
			reached()
		}()
		b.wantRefused("the last call cost more than the cap")
	})
}

func TestACallWaitsForABookingOnlySoLong(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newCapBench(t, new(0.5))
		b.cap = NewChildCap(b.children, b.ledger, func(func()) {})
		b.wantServed("a new child")()
		started := time.Now()
		b.wantServed("a booking that never comes")()
		if waited := time.Since(started); waited != time.Second {
			t.Errorf("waited %s", waited)
		}
		b.wantRefused("what was never booked still counts")

		ctx, leave := context.WithCancel(t.Context())
		leave()
		started = time.Now()
		b.cap.AdmitChild(ctx, "child-1", "agents", nil, testNow)
		if waited := time.Since(started); waited != 0 {
			t.Errorf("a caller that left waited %s", waited)
		}
	})
}

func TestAChildKeepsNoRecordOfCallsThatEnded(t *testing.T) {
	b := newCapBench(t, nil)
	first, second := b.wantServed("one"), b.wantServed("two")
	first()
	second()
	if len(b.cap.underWay) != 0 {
		t.Errorf("%d children are still remembered", len(b.cap.underWay))
	}
}

func TestOneChildsCallsAreNotAnothers(t *testing.T) {
	b := newCapBench(t, new(0.25))
	other := Child{ID: "child-2", Parent: "agents", CapUSD: new(0.25), ExpiresAt: testNow.Add(time.Hour)}
	if _, err := b.children.Put(other, sha256.Sum256([]byte("child-2")), testNow); err != nil {
		t.Fatal(err)
	}
	b.wantServed("the first child")
	b.wantRefused("its second call")
	if _, denied := b.cap.AdmitChild(t.Context(), "child-2", "agents", []string{"claude"}, testNow); denied != nil {
		t.Errorf("the other child: %v", denied)
	}
}

type costByProvider struct {
	Ledger
	usd map[string]float64
}

func (l costByProvider) Recent(_, provider string, _ time.Time) float64 { return l.usd[provider] }

func TestACallThatMayRunOnSeveralProvidersCountsAsTheDearest(t *testing.T) {
	for _, providers := range [][]string{{"claude", "codex"}, {"codex", "claude"}} {
		b := newCapBench(t, new(5.0))
		b.cap = NewChildCap(b.children, costByProvider{usd: map[string]float64{"claude": 1, "codex": 5}}, func(reached func()) { reached() })
		if _, denied := b.admit(providers...); denied != nil {
			t.Fatal(denied)
		}
		b.wantRefused("a call that may cost all of the cap is under way")
	}
}

func TestACallIsUnderWayUntilItsUseIsReported(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newCapBench(t, new(2.0))
		ctx, _ := auth.WithChildCall(t.Context(), "child-1")
		failed, served := auth.OpenUseReport(ctx), auth.OpenUseReport(ctx)
		end, denied := b.cap.AdmitChild(ctx, "child-1", "agents", nil, testNow)
		if denied != nil {
			t.Fatal(denied)
		}
		end()
		failed()
		failed()
		go func() {
			time.Sleep(time.Second / 2)
			b.spend(5)
			served()
		}()
		b.wantRefused("its use was reported after its answer")
	})
}

func TestACallThatNeverReportsIsUnderWayForASecond(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newCapBench(t, new(0.25))
		ctx, _ := auth.WithChildCall(t.Context(), "child-1")
		auth.OpenUseReport(ctx)
		end, _ := b.cap.AdmitChild(ctx, "child-1", "agents", nil, testNow)
		end()
		time.Sleep(time.Second + time.Millisecond)
		synctest.Wait()
		b.wantServed("a second later")
	})
}

func TestTheNextCallWaitsForEveryCallThatEnded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newCapBench(t, new(2.0))
		slowCtx, _ := auth.WithChildCall(t.Context(), "child-1")
		reported := auth.OpenUseReport(slowCtx)
		endSlow, _ := b.cap.AdmitChild(slowCtx, "child-1", "agents", nil, testNow)
		endQuick := b.wantServed("beside it")
		endSlow()
		endQuick()
		go func() {
			time.Sleep(time.Second / 2)
			b.spend(5)
			reported()
		}()
		b.wantRefused("the slow report is in")
	})
}

func TestAChildWhoseKeyEndedIsRefusedAlsoBelowItsCap(t *testing.T) {
	for want, change := range map[string]func(b *capBench, child *Child){
		"child_key_ended":   func(_ *capBench, child *Child) { child.Ended = true },
		"child_key_unknown": func(b *capBench, _ *Child) { b.children.SetParents(nil) },
	} {
		b := newCapBench(t, nil)
		child := Child{ID: "child-1", Parent: "agents", ExpiresAt: testNow.Add(time.Hour)}
		change(b, &child)
		if _, err := b.children.Put(child, sha256.Sum256([]byte("child-1")), testNow); err != nil {
			t.Fatal(err)
		}
		if _, denied := b.admit("claude"); denied == nil || denied.ErrorCode() != want {
			t.Errorf("%v, want %s", denied, want)
		}
		if b.refused() != 0 || len(b.cap.underWay) != 0 {
			t.Errorf("%s: %d refusals counted, %d children with calls under way", want, b.refused(), len(b.cap.underWay))
		}
	}
	b := newCapBench(t, nil)
	if _, denied := b.cap.AdmitChild(t.Context(), "child-1", "agents", nil, testNow.Add(time.Hour)); denied == nil || denied.ErrorCode() != "child_key_ended" {
		t.Errorf("an expired key: %v", denied)
	}
}

func TestOnlyARefusalForRunningCallsNamesThem(t *testing.T) {
	b := newCapBench(t, new(0.8))
	for range 8 {
		b.spend(0.1)
	}
	_, atTheCap := b.admit("claude")
	b = newCapBench(t, new(0.2))
	b.wantServed("the first")
	_, whileItRuns := b.admit("claude")
	for denied, namesThem := range map[*auth.ChildKeyDenied]bool{atTheCap: false, whileItRuns: true} {
		if denied == nil || strings.Contains(denied.Error(), "running calls") != namesThem {
			t.Errorf("%v, want its running calls named: %v", denied, namesThem)
		}
	}
}

func TestAChildWithAnImmenseCapIsServed(t *testing.T) {
	for _, capUSD := range []float64{9_007_199_254_740_991, math.MaxFloat64} {
		b := newCapBench(t, &capUSD)
		b.spend(5)
		b.wantServed("far below the cap")
		b.wantServed("a second one beside it")
	}
}
