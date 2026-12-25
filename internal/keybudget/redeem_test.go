package keybudget

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type upstreamError struct{ status int }

func (e upstreamError) Error() string   { return http.StatusText(e.status) }
func (e upstreamError) StatusCode() int { return e.status }

func TestANitroKeyThatFindsNothingRedeemsOneReset(t *testing.T) {
	b := newRedeemBench(t)
	b.refused()
	b.wantRedeemed("a nitro key found no login with quota left", "a")
	sent := b.fake.redeems[0]
	if sent.path != "/api/organizations/org-a/reset_rate_limits" || bodyField(sent, "program") != "cedar_ember" || bodyField(sent, "grant_id") != "grant-a" || len(bodyField(sent, "request_id")) != 32 {
		t.Errorf("sent to %s: %s", sent.path, sent.body)
	}
	if sent.header.Get("Content-Type") != "application/json" || sent.header.Get("Anthropic-Beta") != "oauth-2025-04-20" {
		t.Errorf("sent with %v", sent.header)
	}
	b.wantTold("after a redemption that worked", RedeemedAttempted, RedeemedWorked)
	if got := b.clearedLogins(); !slices.Equal(got, []string{"auth-a"}) {
		t.Errorf("cleared %v at once, want the refilled login", got)
	}
	if len(b.published) != 1 {
		t.Fatalf("published %d times, want the fresh level once", len(b.published))
	}
	for _, login := range b.published[0] {
		week, _ := levelOf(login, Window7d)
		if login.Index == "index-a" && (week.Used != 0 || !login.RefilledAt.Equal(testNow) || login.FreeResetsKnown) {
			t.Errorf("published %+v for the refilled login", login)
		}
		if login.Index == "index-b" && week.Used != 97 {
			t.Errorf("published %+v for the other login", login)
		}
	}
	if got, known := b.redeemer.Redemptions(testNow); got != 1 || !known {
		t.Errorf("counts %d redemptions today, known %t, want 1", got, known)
	}
}

func TestOnlyARefusalForLackOfQuotaOnANitroKeyRedeems(t *testing.T) {
	for name, try := range map[string]func(b *redeemBench){
		"free":             func(b *redeemBench) { b.refusedAs("sprint", config.KeyBudgetModeFree, noLoginLeft, "claude") },
		"limited":          func(b *redeemBench) { b.refusedAs("sprint", config.KeyBudgetModeLimited, noLoginLeft, "claude") },
		"spare":            func(b *redeemBench) { b.refusedAs("sprint", config.KeyBudgetModeSpare, noLoginLeft, "claude") },
		"control":          func(b *redeemBench) { b.refusedAs("sprint", config.KeyBudgetModeControl, noLoginLeft, "claude") },
		"another provider": func(b *redeemBench) { b.refusedAs("sprint", config.KeyBudgetModeNitro, noLoginLeft, "codex") },
		"held for another": func(b *redeemBench) {
			b.refusedAs("sprint", "nitro", &auth.BudgetDenied{Reason: auth.BudgetReasonHold}, "claude")
		},
		"its own guarantee": func(b *redeemBench) {
			b.refusedAs("sprint", "nitro", &auth.BudgetDenied{Reason: auth.BudgetReasonPace}, "claude")
		},
		"overloaded": func(b *redeemBench) {
			b.refusedAs("sprint", "nitro", upstreamError{http.StatusServiceUnavailable}, "claude")
		},
		"bad request": func(b *redeemBench) { b.refusedAs("sprint", "nitro", upstreamError{http.StatusBadRequest}, "claude") },
		"no network":  func(b *redeemBench) { b.refusedAs("sprint", "nitro", errors.New("connection refused"), "claude") },
		"budgets that only count": func(b *redeemBench) {
			b.enforce(false)
			b.refused()
		},
		"enforce off": func(b *redeemBench) {
			b.block.Enforce = config.KeyBudgetEnforceOff
			b.budgets.Apply(b.block)
			b.refused()
		},
		"no block": func(b *redeemBench) {
			b.budgets.Apply(nil)
			b.refused()
		},
		"none a day": func(b *redeemBench) {
			b.block.AgentLimits.RedemptionsPerDay = 0
			b.budgets.Apply(b.block)
			b.refused()
		},
		"no levels": func(b *redeemBench) {
			b.redeemer.SetLevels(nil)
			b.refused()
		},
		"a login with quota left": func(b *redeemBench) {
			b.poll(only("b", func(login *LoginLevels) { login.Levels[0].Used = 94 }))
			b.refused()
		},
		"a login nobody can read": func(b *redeemBench) {
			b.poll(only("b", func(login *LoginLevels) { login.Levels = nil }))
			b.refused()
		},
		"levels over an hour old": func(b *redeemBench) {
			b.at(testNow.Add(61 * time.Minute))
			b.refused()
		},
		"levels from the future": func(b *redeemBench) {
			b.at(testNow.Add(-61 * time.Minute))
			b.refused()
		},
		"free resets unknown": func(b *redeemBench) {
			b.poll(func(login *LoginLevels) { login.FreeResetsKnown = false })
			b.refused()
		},
		"no free reset": func(b *redeemBench) {
			b.poll(func(login *LoginLevels) { login.FreeResets = 0 })
			b.refused()
		},
		"only the 5 hours are out": func(b *redeemBench) {
			b.poll(func(login *LoginLevels) {
				login.Levels = []Level{{Window: Window7d, Used: 40, ResetsAt: testNow.Add(100 * time.Hour)}, {Window: Window5h, Used: 100, ResetsAt: testNow.Add(time.Hour)}}
			})
			b.refused()
		},
		"no organization": func(b *redeemBench) {
			for _, login := range b.fake.logins {
				login.organization = ""
			}
			b.refused()
		},
		"an organization that isn't an id": func(b *redeemBench) {
			for _, login := range b.fake.logins {
				login.organization = "../../elsewhere"
			}
			b.refused()
		},
		"every login disabled": func(b *redeemBench) {
			b.disabled["auth-a"], b.disabled["auth-b"] = true, true
			b.refused()
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := newRedeemBench(t)
			try(b)
			b.wantRedeemed(name)
			b.wantTold(name)
		})
	}
}

func TestAnUpstreamsOwnRefusalForQuotaRedeems(t *testing.T) {
	b := newRedeemBench(t)
	b.refusedAs("sprint", "nitro", upstreamError{http.StatusTooManyRequests}, "codex", "claude")
	b.wantRedeemed("a 429 of the provider", "a")
}

func TestTheFreshReadDecides(t *testing.T) {
	hours := func(n float64) time.Time { return testNow.Add(time.Duration(n * float64(time.Hour))) }
	for name, c := range map[string]struct {
		change func(a, b *fakeLogin)
		want   []string
	}{
		"the farthest reset has quota again": {func(a, _ *fakeLogin) { a.used = 94 }, nil},
		"one was just refilled by hand":      {func(a, _ *fakeLogin) { a.used = 0 }, nil},
		"the last to reset has quota again":  {func(_, b *fakeLogin) { b.used = 94 }, nil},
		"both have quota again":              {func(a, b *fakeLogin) { a.used, b.used = 94, 20 }, nil},
		"its grant is gone":                  {func(a, _ *fakeLogin) { a.grant = "" }, []string{"b"}},
		"48 hours left are too few":          {func(a, b *fakeLogin) { a.resets, b.resets = hours(48), hours(47) }, nil},
		"over 48 hours left":                 {func(a, b *fakeLogin) { a.resets, b.resets = hours(48.1), hours(47) }, []string{"a"}},
		"the grant is lost before the reset": {func(a, b *fakeLogin) { a.resets, a.grantEnds, b.grant = hours(20), hours(19), "" }, []string{"a"}},
		"the grant outlives the reset":       {func(a, b *fakeLogin) { a.resets, a.grantEnds, b.grant = hours(20), hours(21), "" }, nil},
		"the grant is over":                  {func(a, b *fakeLogin) { a.grantEnds, b.grant = hours(-1), "" }, nil},
		"the answer is no JSON":              {func(a, b *fakeLogin) { a.usage, b.usage = "<html>", "{" }, nil},
		"the answer has no week":             {func(a, b *fakeLogin) { a.usage, b.usage = `{}`, `{"seven_day":null}` }, nil},
	} {
		t.Run(name, func(t *testing.T) {
			bench := newRedeemBench(t)
			c.change(bench.fake.logins["a"], bench.fake.logins["b"])
			bench.refused()
			bench.wantRedeemed(name, c.want...)
		})
	}
	for _, unreadable := range []string{"ab", "a", "b"} {
		t.Run("the usage can't be read of "+unreadable, func(t *testing.T) {
			bench := newRedeemBench(t)
			bench.fake.readsAs = func(w http.ResponseWriter, login string) bool {
				if strings.Contains(unreadable, login) {
					w.WriteHeader(http.StatusTooManyRequests)
				}
				return strings.Contains(unreadable, login)
			}
			bench.refused()
			bench.wantRedeemed("the usage can't be read")
		})
	}
	t.Run("a login without a free reset has quota again", func(t *testing.T) {
		bench := newRedeemBench(t)
		bench.poll(only("b", func(login *LoginLevels) { login.FreeResets = 0 }))
		bench.fake.logins["b"].used = 10
		bench.refused()
		bench.wantRedeemed("b serves")
	})
	t.Run("a week at 94% is no empty week, also when the 5 hours are out", func(t *testing.T) {
		bench := newRedeemBench(t)
		a := bench.fake.logins["a"]
		a.used = 94
		a.usage = strings.TrimSuffix(a.usageBody(), "}") + `,"five_hour":{"utilization":100,"resets_at":"` + hours(2).Format(time.RFC3339) + `"}}`
		bench.fake.logins["b"].grant = ""
		bench.refused()
		bench.wantRedeemed("a is back within hours")
	})
	t.Run("a login that is out by its 5 hours has them again", func(t *testing.T) {
		bench := newRedeemBench(t)
		bench.poll(only("b", func(login *LoginLevels) {
			login.Levels = []Level{{Window: Window7d, Used: 40, ResetsAt: hours(72)}, {Window: Window5h, Used: 100, ResetsAt: hours(2)}}
		}))
		five := `{"seven_day":{"utilization":40,"resets_at":"` + hours(72).Format(time.RFC3339) + `"},"five_hour":{"utilization":%d,"resets_at":"` + hours(2).Format(time.RFC3339) + `"}}`
		bench.fake.logins["b"].usage = fmt.Sprintf(five, 3)
		bench.refused()
		bench.wantRedeemed("b serves")
		bench.fake.logins["b"].usage = fmt.Sprintf(five, 100)
		bench.at(testNow.Add(looksAgainAfter))
		bench.refused()
		bench.wantRedeemed("b is out for its 5 hours", "a")
	})
}

func TestALoginSeenRefilledServesAtOnce(t *testing.T) {
	b := newRedeemBench(t)
	b.fake.logins["a"].used = 0
	b.refused()
	b.wantRedeemed("a was refilled by hand")
	if got := b.clearedLogins(); !slices.Equal(got, []string{"auth-a"}) || len(b.published) != 1 || b.published[0][0].Levels[0].Used != 0 {
		t.Fatalf("cleared %v, published %v", got, b.published)
	}
	b.at(testNow.Add(5 * time.Minute))
	b.poll(only("a", func(login *LoginLevels) { login.RefilledAt = b.clock() }))
	if got := b.clearedLogins(); len(got) != 1 {
		t.Errorf("the poll that saw the same refill cleared it again: %v", got)
	}
}

func TestWhatChangesDuringTheLookCounts(t *testing.T) {
	for name, change := range map[string]func(b *redeemBench){
		"the key is no longer nitro": func(b *redeemBench) { b.setMode("sprint", config.KeyBudgetModeLimited) },
		"budgets stop enforcing":     func(b *redeemBench) { b.enforce(false) },
		"the hours were raised": func(b *redeemBench) {
			block := *b.block
			block.Nitro.MinHoursToReset = 150
			b.budgets.Apply(&block)
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := newRedeemBench(t)
			b.fake.readsAs = func(http.ResponseWriter, string) bool {
				change(b)
				return false
			}
			b.refused()
			b.wantRedeemed(name)
		})
	}
	t.Run("the grant ran out", func(t *testing.T) {
		b := newRedeemBench(t)
		b.fake.logins["a"].grantEnds, b.fake.logins["b"].grant = testNow.Add(5*time.Second), ""
		b.fake.readsAs = func(http.ResponseWriter, string) bool {
			b.at(testNow.Add(10 * time.Second))
			return false
		}
		b.refused()
		b.wantRedeemed("the grant ran out")
	})
}

func TestAGrantIsUsedOnlyWhenItsEveryFieldAllowsIt(t *testing.T) {
	usage := func(block string) string {
		return `{"seven_day":{"utilization":100,"resets_at":"2026-12-30T00:00:00Z"},"cedar_ember":` + block + `}`
	}
	for block, want := range map[string]string{
		`{"eligible":true,"next_grant_id":"g1","grants":[{"id":"g0"},{"id":"g1","resets_left":1,"usable_now":true,"clears":["seven_day"]}]}`:      "g1",
		`{"eligible":false,"next_grant_id":"g1","grants":[{"id":"g1","resets_left":1,"usable_now":true,"clears":["seven_day"]}]}`:                 "",
		`{"eligible":true,"next_grant_id":"G/1","grants":[{"id":"G/1","resets_left":1,"usable_now":true,"clears":["seven_day"]}]}`:                "",
		`{"eligible":true,"next_grant_id":"g2","grants":[{"id":"g1","resets_left":1,"usable_now":true,"clears":["seven_day"]}]}`:                  "",
		`{"eligible":true,"next_grant_id":"g1","grants":[{"id":"g1","resets_left":0,"usable_now":true,"clears":["seven_day"]}]}`:                  "",
		`{"eligible":true,"next_grant_id":"g1","grants":[{"id":"g1","resets_left":1,"usable_now":false,"clears":["seven_day"]}]}`:                 "",
		`{"eligible":true,"next_grant_id":"g1","grants":[{"id":"g1","resets_left":1,"clears":["seven_day"]}]}`:                                    "",
		`{"eligible":true,"next_grant_id":"g1","grants":[{"id":"g1","resets_left":1,"usable_now":true,"paused":true,"clears":["seven_day"]}]}`:    "",
		`{"eligible":true,"next_grant_id":"g1","grants":[{"id":"g1","resets_left":1,"usable_now":true,"clears":["five_hour"]}]}`:                  "",
		`{"eligible":true,"next_grant_id":"g1","grants":[{"id":"g1","resets_left":1,"usable_now":true,"clears":["seven_day"],"ends_at":"soon"}]}`: "",
		`null`: "",
	} {
		reading, err := readClaudeUsage([]byte(usage(block)), testNow)
		if err != nil || reading.grant != want {
			t.Errorf("grant %q, %v, want %q for %s", reading.grant, err, want, block)
		}
	}
}

func TestADisabledLoginIsNeverRedeemed(t *testing.T) {
	b := newRedeemBench(t)
	b.disabled["auth-a"] = true
	b.refused()
	b.wantRedeemed("the farthest reset is a disabled login's", "b")

	switched := newRedeemBench(t)
	switched.fake.readsAs = func(http.ResponseWriter, string) bool {
		switched.mu.Lock()
		defer switched.mu.Unlock()
		switched.disabled["auth-a"] = true
		return false
	}
	switched.refused()
	switched.wantRedeemed("a login disabled during the look")
}

func TestEachAnswerCountsOnceAndIsNeverSentAgain(t *testing.T) {
	cut := func(w http.ResponseWriter, _ *http.Request, _ *fakeLogin) {
		connection, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = connection.Close()
		}
	}
	for name, c := range map[string]struct {
		answers func(http.ResponseWriter, *http.Request, *fakeLogin)
		end     string
	}{
		"not limited":          {answering(200, `{"result":"not_limited"}`), RedeemedFailed},
		"already used":         {answering(200, `{"result":"already_used"}`), RedeemedFailed},
		"ineligible":           {answering(200, `{"result":"ineligible"}`), RedeemedFailed},
		"cooldown":             {answering(200, `{"result":"cooldown"}`), RedeemedFailed},
		"too many requests":    {answering(429, `{}`), RedeemedFailed},
		"signed out":           {answering(401, `{}`), RedeemedFailed},
		"forbidden":            {answering(403, `{}`), RedeemedFailed},
		"unavailable":          {answering(200, `{"result":"unavailable"}`), ""},
		"a new word":           {answering(200, `{"result":"queued"}`), ""},
		"no result":            {answering(200, `{}`), ""},
		"no JSON":              {answering(200, `<html>reset</html>`), ""},
		"empty":                {answering(200, ``), ""},
		"a server error":       {answering(500, `{"result":"reset"}`), ""},
		"a bad gateway":        {answering(502, `bad gateway`), ""},
		"cut after the send":   {cut, ""},
		"told to repeat it":    {func(w http.ResponseWriter, r *http.Request, _ *fakeLogin) { http.Redirect(w, r, r.URL.Path, 307) }, ""},
		"told to repeat it, 2": {func(w http.ResponseWriter, r *http.Request, _ *fakeLogin) { http.Redirect(w, r, r.URL.Path, 308) }, ""},
		"sent elsewhere":       {func(w http.ResponseWriter, r *http.Request, _ *fakeLogin) { http.Redirect(w, r, "/elsewhere", 303) }, ""},
		"no answer in time":    {func(_ http.ResponseWriter, r *http.Request, _ *fakeLogin) { <-r.Context().Done() }, ""},
	} {
		t.Run(name, func(t *testing.T) {
			b := newRedeemBench(t)
			b.redeemer.claude.redeemTimeout = 200 * time.Millisecond
			b.fake.answers = c.answers
			b.refused()
			b.wantRedeemed("the first refusal", "a")
			end := []string{RedeemedAttempted}
			if c.end != "" {
				end = append(end, c.end)
			}
			b.wantTold("after the answer", end...)
			for i := 1; i <= 8; i++ {
				b.at(testNow.Add(time.Duration(i) * 15 * time.Minute))
				b.poll()
				b.refused()
			}
			b.wantRedeemed("two more hours of refusals", "a")
			b.wantTold("after the next poll", RedeemedAttempted, RedeemedFailed)
			b.restart()
			b.poll()
			b.refused()
			b.wantRedeemed("after a restart", "a")
			if len(b.clearedLogins()) != 0 {
				t.Error("a login that wasn't refilled was cleared")
			}
		})
	}
}

func TestALostAnswerThatWorkedIsSeen(t *testing.T) {
	lost := func(b *redeemBench) func(http.ResponseWriter, *http.Request, *fakeLogin) {
		return func(w http.ResponseWriter, _ *http.Request, login *fakeLogin) {
			b.fake.refill(login)
			w.WriteHeader(http.StatusBadGateway)
		}
	}
	t.Run("by the look right after", func(t *testing.T) {
		b := newRedeemBench(t)
		b.fake.answers = lost(b)
		b.refused()
		b.wantRedeemed("a lost answer", "a")
		b.wantTold("a lost answer", RedeemedAttempted, RedeemedWorked)
	})
	t.Run("by the next poll", func(t *testing.T) {
		b := newRedeemBench(t)
		b.fake.answers = lost(b)
		b.fake.readsAs = func(w http.ResponseWriter, _ string) bool {
			if len(b.redeemed()) > 0 {
				w.WriteHeader(http.StatusBadGateway)
			}
			return len(b.redeemed()) > 0
		}
		b.refused()
		b.wantTold("while nobody knows", RedeemedAttempted)
		b.at(testNow.Add(5 * time.Minute))
		b.poll(only("a", func(login *LoginLevels) { login.RefilledAt = testNow.Add(5 * time.Minute) }))
		b.wantRedeemed("after the poll", "a")
		b.wantTold("after the poll", RedeemedAttempted, RedeemedWorked)
		if got := b.clearedLogins(); !slices.Equal(got, []string{"auth-a"}) {
			t.Errorf("cleared %v", got)
		}
	})
}

func TestTheAnswerToARedirectIsntTheRedemptions(t *testing.T) {
	b := newRedeemBench(t)
	b.fake.answers = func(w http.ResponseWriter, r *http.Request, login *fakeLogin) {
		b.fake.mu.Lock()
		login.usage = `{"result":"reset"}`
		b.fake.mu.Unlock()
		http.Redirect(w, r, "/elsewhere", http.StatusSeeOther)
	}
	b.refused()
	b.wantRedeemed("sent elsewhere", "a")
	b.wantTold("sent elsewhere", RedeemedAttempted)
	if got := b.clearedLogins(); len(got) != 0 {
		t.Errorf("cleared %v", got)
	}
}

func TestAStoreThatDoesntAnswerMeansNoRedemption(t *testing.T) {
	b := newRedeemBench(t)
	b.refused()
	b.wantRedeemed("the store answers", "a")
	b.fake.logins["a"].used = 100
	b.fake.logins["b"].resets = testNow.Add(200 * time.Hour)

	answers := make(chan struct{})
	b.stop()
	b.kv.getErr = func(key string) error {
		if strings.Contains(key, redeemKey("")) {
			<-answers
		}
		return nil
	}
	b.restart()
	b.redeemer.patience = 10 * time.Millisecond
	for hours := range 3 {
		b.at(testNow.Add(time.Duration(24+hours) * time.Hour))
		b.poll()
		b.refused()
	}
	b.wantRedeemed("the store is silent", "a")

	close(answers)
	b.redeemer.loading <- <-b.redeemer.loading
	b.at(testNow.Add(time.Hour))
	b.poll()
	b.refused()
	b.wantRedeemed("the store tells of the one that day", "a")
	b.at(testNow.Add(27 * time.Hour))
	b.poll()
	b.refused()
	b.wantRedeemed("the next day", "a", "b")
}

func TestAStoreThatPanicsMeansNoRedemption(t *testing.T) {
	b := newRedeemBench(t)
	b.stop()
	b.kv.getErr = func(key string) error {
		if strings.Contains(key, redeemKey("")) {
			panic("the store broke")
		}
		return nil
	}
	b.restart()
	b.poll()
	b.refused()
	b.wantRedeemed("the store broke")
}

func TestNoPollLeavesTheEndUnknown(t *testing.T) {
	b := newRedeemBench(t)
	b.fake.answers = answering(502, "")
	b.refused()
	stale := func(login *LoginLevels) { login.ReadAt = testNow.Add(-time.Minute) }
	b.at(testNow.Add(119 * time.Minute))
	b.poll(stale)
	b.redeemer.SetLevels(nil)
	b.wantTold("before two hours", RedeemedAttempted)
	b.at(testNow.Add(2 * time.Hour))
	b.poll(stale)
	b.wantTold("after two hours", RedeemedAttempted, RedeemedUnknown)
	b.wantRedeemed("an unknown end", "a")
}

func TestARestartBetweenTheStoredAttemptAndTheCallSendsNothing(t *testing.T) {
	b := newRedeemBench(t)
	login := b.levels()[0]
	if _, err := b.redeemer.storeAttempt(context.Background(), "sprint", login, claudeReading{used: 100, resetsAt: testNow.Add(120 * time.Hour), grant: "grant-a"}); err != nil {
		t.Fatal(err)
	}
	b.restart()
	b.poll()
	b.refused()
	b.wantRedeemed("the attempt was stored, and the call never left")
	if got, known := b.redeemer.Redemptions(testNow); got != 1 || !known {
		t.Errorf("counts %d, known %t, want the stored attempt", got, known)
	}
	b.at(testNow.Add(3 * time.Minute))
	b.poll()
	b.wantTold("after the next poll", RedeemedAttempted, RedeemedFailed)
}

func TestARestartAfterTheCallLearnsItsEndFromThePoll(t *testing.T) {
	b := newRedeemBench(t)
	b.fake.answers = func(w http.ResponseWriter, _ *http.Request, _ *fakeLogin) { w.WriteHeader(http.StatusBadGateway) }
	b.refused()
	b.restart()
	b.fake.refill(b.fake.logins["a"])
	b.at(testNow.Add(time.Minute))
	b.poll()
	b.wantTold("after the restart", RedeemedAttempted, RedeemedWorked)
	b.wantRedeemed("after the restart", "a")
	b.at(testNow.Add(2 * time.Minute))
	b.poll()
	if got := b.clearedLogins(); !slices.Equal(got, []string{"auth-a"}) {
		t.Errorf("cleared %v, want the refilled login once", got)
	}
}

func TestAnEndThatWasntWrittenIsToldOnce(t *testing.T) {
	b := newRedeemBench(t)
	b.fake.answers = func(w http.ResponseWriter, r *http.Request, login *fakeLogin) {
		b.failWrites(errors.New("the store is silent"))
		b.fake.resets(w, r, login)
	}
	b.refused()
	b.at(testNow.Add(5 * time.Minute))
	b.poll()
	b.wantRedeemed("the store broke during the call", "a")
	b.wantTold("while its end isn't written", RedeemedAttempted)
	if got := b.clearedLogins(); !slices.Equal(got, []string{"auth-a"}) {
		t.Errorf("cleared %v, want the refilled login once", got)
	}
	b.restart()
	b.failWrites(nil)
	b.fake.logins["a"].used = 90
	b.at(testNow.Add(3 * time.Hour))
	b.poll()
	b.at(testNow.Add(4 * time.Hour))
	b.poll()
	b.wantTold("once it is written", RedeemedAttempted, RedeemedWorked)
	if got := b.endsTold(); got != 1 {
		t.Errorf("%d ends told, want one", got)
	}
}

func TestAPollFromTheSameSecondDoesntHideARefill(t *testing.T) {
	b := newRedeemBench(t)
	before := b.levels()
	b.at(testNow.Add(400 * time.Millisecond))
	b.refused()
	b.wantRedeemed("a nitro key found nothing", "a")
	b.at(testNow.Add(600 * time.Millisecond))
	b.redeemer.SetLevels(before)
	b.redeemer.tasks.Wait()
	if latest := b.published[len(b.published)-1]; latest[0].Levels[0].Used != 0 || latest[1].Levels[0].Used != 97 {
		t.Errorf("after a poll that began before the redemption: %+v", latest)
	}
}

func TestAnOlderPollDoesntHideARefill(t *testing.T) {
	b := newRedeemBench(t)
	before := b.levels()
	b.at(testNow.Add(2 * time.Second))
	b.refused()
	b.wantRedeemed("a nitro key found nothing", "a")
	b.redeemer.SetLevels(before)
	b.redeemer.tasks.Wait()
	latest := b.published[len(b.published)-1]
	if latest[0].Levels[0].Used != 0 || latest[1].Levels[0].Used != 97 {
		t.Errorf("after a poll from before the redemption: %+v", latest)
	}
	b.poll(only("a", func(login *LoginLevels) { login.ReadAt, login.Levels = time.Time{}, nil }))
	if latest = b.published[len(b.published)-1]; len(latest[0].Levels) != 0 {
		t.Errorf("a login nobody could read shows %+v", latest[0])
	}
	b.poll()
	b.at(testNow.Add(-time.Hour))
	b.poll()
	if latest = b.published[len(b.published)-1]; !latest[0].ReadAt.Equal(b.clock()) {
		t.Errorf("a clock set back keeps a reading from %v", latest[0].ReadAt)
	}
}

func TestATestCantCallARealAddress(t *testing.T) {
	calls := 0
	login := RedeemableLogin{Organization: "org-1", Do: func(context.Context, *http.Request) (*http.Response, error) {
		calls++
		return nil, errors.New("this never leaves")
	}}
	real := newClaudeResets("https://api.example.com")
	if _, err := real.read(context.Background(), login, testNow); !errors.Is(err, errNotInATest) {
		t.Errorf("a read: %v", err)
	}
	if end := real.redeem(context.Background(), login, "grant-1", "request-1"); end != "" || calls != 0 {
		t.Errorf("a redemption ended %q after %d calls", end, calls)
	}
}

func TestAStoreThatFailsMeansNoRedemption(t *testing.T) {
	silent := errors.New("the store is silent")
	t.Run("on the write", func(t *testing.T) {
		b := newRedeemBench(t)
		b.kv.mu.Lock()
		b.kv.setErr = silent
		b.kv.mu.Unlock()
		b.refused()
		b.wantRedeemed("a failing write")
		b.wantTold("a failing write")
	})
	t.Run("on the read", func(t *testing.T) {
		b := newRedeemBench(t)
		b.stop()
		b.kv.getErr = func(key string) error {
			if strings.Contains(key, "redeem:") {
				return silent
			}
			return nil
		}
		b.restart()
		b.poll()
		b.refused()
		b.wantRedeemed("a failing read")
		if got, known := b.redeemer.Redemptions(testNow); known {
			t.Errorf("counts %d redemptions nobody could read", got)
		}
	})
	t.Run("from another version", func(t *testing.T) {
		b := newRedeemBench(t)
		b.stop()
		if err := b.store().SaveNow(context.Background(), redeemKey("2026-12-20"), savedRedemptions{V: recordsVersion + 1}, time.Hour); err != nil {
			t.Fatal(err)
		}
		b.restart()
		b.poll()
		b.refused()
		b.wantRedeemed("records nobody here can read")
		if got, known := b.redeemer.Redemptions(testNow); known {
			t.Errorf("counts %d redemptions of another version", got)
		}
	})
	t.Run("without one", func(t *testing.T) {
		b := newRedeemBench(t)
		b.withoutStore = true
		b.restart()
		b.poll()
		b.refused()
		b.wantRedeemed("no store")
	})
}

func TestAStoreThatCantBeReadIsLoggedOnceAndOnceWhenItsOver(t *testing.T) {
	b := newRedeemBench(t)
	var broken atomic.Bool
	broken.Store(true)
	b.stop()
	b.kv.getErr = func(key string) error {
		if broken.Load() && strings.Contains(key, redeemKey("")) {
			return errors.New("the store is silent")
		}
		return nil
	}
	b.restart()
	logged := func(when string, lost, back int) {
		t.Helper()
		text := b.logs.String()
		if got := strings.Count(text, "earlier redemptions can't be read"); got != lost {
			t.Errorf("%s: the trouble is logged %d times, want %d\n%s", when, got, lost, text)
		}
		if got := strings.Count(text, "earlier redemptions can be read again"); got != back {
			t.Errorf("%s: its end is logged %d times, want %d\n%s", when, got, back, text)
		}
	}
	for range 5 {
		if _, known := b.redeemer.Redemptions(testNow); known {
			t.Fatal("redemptions nobody could read are known")
		}
	}
	logged("after five looks", 1, 0)
	b.poll()
	b.refused()
	b.wantRedeemed("the store is silent")
	logged("after a refusal", 1, 0)

	broken.Store(false)
	for range 5 {
		if got, known := b.redeemer.Redemptions(testNow); got != 0 || !known {
			t.Fatalf("counts %d, known %t once the store answers", got, known)
		}
	}
	logged("once the store answers", 1, 1)
}

func TestTheAttemptIsOnDiskBeforeTheCall(t *testing.T) {
	b := newRedeemBench(t)
	b.fake.answers = func(w http.ResponseWriter, r *http.Request, login *fakeLogin) {
		var saved savedRedemptions
		found, err := storeOn(b.kv).Load("redeem:2026-12-24", &saved)
		if !found || err != nil || len(saved.Attempts) != 1 || saved.Attempts[0].End != "" {
			t.Errorf("stored %+v, %v when the call came", saved, err)
		}
		b.fake.resets(w, r, login)
	}
	b.refused()
	b.wantRedeemed("with the attempt stored", "a")
}

func TestFiftyCallersOfTwoNitroKeysRedeemOnce(t *testing.T) {
	b := newRedeemBench(t)
	gate := NewGate(b.block, Deps{}, b.budgets.Neighbours())
	gate.SetConfig(b.budgets.Block())
	gate.RefillWith(b.redeemer)
	var callers sync.WaitGroup
	start := make(chan struct{})
	for caller := range fiftyCallers {
		callers.Go(func() {
			key := []string{"sprint", "second"}[caller%2]
			<-start
			gate.report(standing{name: key, mode: config.KeyBudgetModeNitro}, "made-up", []string{"claude"}, noLoginLeft, testNow)
		})
	}
	close(start)
	callers.Wait()
	b.redeemer.tasks.Wait()
	b.wantRedeemed("50 callers at once", "a")
}

func TestALongNitroOverSeveralEmptiesRedeemsOnceADay(t *testing.T) {
	b := newRedeemBench(t)
	b.fake.logins["a"].afterReset = 99
	b.fake.logins["a"].resets = testNow.Add(300 * time.Hour)
	b.fake.logins["b"].resets = testNow.Add(200 * time.Hour)
	zone, _ := time.LoadLocation("America/New_York")
	midnight := dayAfter(testNow, zone)
	for at := testNow; at.Before(midnight); at = at.Add(20 * time.Minute) {
		b.at(at)
		b.poll()
		b.refused()
		b.refusedAs("second", "nitro", noLoginLeft, "claude")
	}
	b.wantRedeemed("the rest of the day", "a")
	b.at(midnight.Add(-time.Second))
	b.poll()
	b.refused()
	b.wantRedeemed("the day's last second, past midnight in UTC", "a")
	b.at(midnight.Add(15 * time.Minute))
	b.poll()
	b.refused()
	b.wantRedeemed("the next day in the block's zone", "a", "b")
}

func TestALoginThatEmptiesAfterALookIsFoundByTheNextOne(t *testing.T) {
	b := newRedeemBench(t)
	b.fake.logins["a"].used = 94
	stillEmpty := func(login *LoginLevels) { login.Levels[0].Used = 95 }
	b.poll(stillEmpty)
	b.refused()
	b.wantRedeemed("the fresh read shows quota left")
	reads := func() int {
		b.fake.mu.Lock()
		defer b.fake.mu.Unlock()
		return len(b.fake.reads)
	}
	firstLook := reads()
	if firstLook == 0 {
		t.Fatal("the first look read nothing")
	}
	b.at(testNow.Add(time.Minute))
	b.fake.mu.Lock()
	b.fake.logins["a"].used = 96
	b.fake.mu.Unlock()
	b.poll(stillEmpty)
	for minute := 1; minute < 10; minute++ {
		b.at(testNow.Add(time.Duration(minute) * time.Minute))
		b.refused()
	}
	b.at(testNow.Add(looksAgainAfter - time.Second))
	b.refused()
	if got := reads(); got != firstLook {
		t.Errorf("%d reads within the ten minutes, want none", got-firstLook)
	}
	b.wantRedeemed("within the ten minutes")
	b.at(testNow.Add(looksAgainAfter))
	b.refused()
	b.wantRedeemed("ten minutes after the first look, with a refusal every minute", "a")
}

func TestAClockSetBackFreesNothing(t *testing.T) {
	for _, back := range []time.Duration{time.Hour, 26 * time.Hour, 5 * 24 * time.Hour} {
		b := newRedeemBench(t)
		b.fake.answers = answering(200, `{"result":"cooldown"}`)
		b.refused()
		b.at(testNow.Add(-back))
		b.poll()
		b.refused()
		b.wantRedeemed("a clock set back by "+back.String(), "a")
		b.restart()
		b.poll()
		b.refused()
		b.wantRedeemed("and a restart then", "a")
	}
}

func TestASecondRedemptionWaitsUntilTheFirstIsRead(t *testing.T) {
	b := newRedeemBench(t)
	b.block.AgentLimits.RedemptionsPerDay = 2
	b.budgets.Apply(b.block)
	b.fake.answers = answering(502, "")
	b.refused()
	b.at(testNow.Add(11 * time.Minute))
	stale := only("a", func(login *LoginLevels) { login.ReadAt = testNow.Add(-time.Minute) })
	b.poll(stale)
	b.refused()
	b.wantRedeemed("the first one's end isn't known", "a")
	b.at(testNow.Add(30 * time.Minute))
	b.poll()
	b.fake.answers = nil
	b.refused()
	b.wantRedeemed("the first one failed", "a", "b")
	b.wantTold("two on one day", RedeemedAttempted, RedeemedFailed, RedeemedAttempted, RedeemedWorked)
	b.at(testNow.Add(time.Hour))
	b.fake.logins["b"].used = 99
	b.poll()
	b.refused()
	b.wantRedeemed("both are used", "a", "b")
}

func TestARefillByHandIsClearedOnce(t *testing.T) {
	refilled := func(login *LoginLevels) {
		login.Levels[0].Used, login.RefilledAt = 1, testNow
	}
	t.Run("once per refill", func(t *testing.T) {
		b := newRedeemBench(t)
		b.poll(only("a", refilled))
		b.poll(only("a", refilled))
		if got := b.clearedLogins(); !slices.Equal(got, []string{"auth-a"}) || !b.cleared[0].before.Equal(testNow) {
			t.Errorf("cleared %v", b.cleared)
		}
		b.at(testNow.Add(30 * time.Minute))
		b.poll(only("a", func(login *LoginLevels) { login.Levels[0].Used, login.RefilledAt = 0, b.clock() }))
		if got := b.clearedLogins(); len(got) != 2 {
			t.Errorf("a second refill: cleared %v", got)
		}
		b.wantRedeemed("a refill by hand")
	})
	t.Run("any provider", func(t *testing.T) {
		b := newRedeemBench(t)
		b.poll(only("a", refilled), func(login *LoginLevels) { login.Provider = "codex" })
		if len(b.clearedLogins()) != 1 {
			t.Error("a Codex login refilled by hand wasn't cleared")
		}
	})
	t.Run("our own once, and the next one by hand again", func(t *testing.T) {
		b := newRedeemBench(t)
		b.refused()
		b.wantRedeemed("a nitro key found nothing", "a")
		refilledNow := func(login *LoginLevels) { login.RefilledAt = b.clock() }
		b.at(testNow.Add(5 * time.Minute))
		b.poll(only("a", refilledNow))
		if got := b.clearedLogins(); !slices.Equal(got, []string{"auth-a"}) {
			t.Errorf("our own refill: cleared %v", got)
		}
		b.at(testNow.Add(3 * time.Hour))
		b.poll(only("a", refilledNow))
		if got := b.clearedLogins(); len(got) != 2 {
			t.Errorf("a later refill by hand: cleared %v", got)
		}
	})
	t.Run("our own that no poll calls a refill, then one by hand", func(t *testing.T) {
		b := newRedeemBench(t)
		b.refused()
		b.at(testNow.Add(5 * time.Minute))
		b.poll()
		b.at(testNow.Add(3 * time.Hour))
		b.poll(only("a", func(login *LoginLevels) { login.RefilledAt = b.clock() }))
		if got := b.clearedLogins(); len(got) != 2 {
			t.Errorf("cleared %v, want our own and the one by hand", got)
		}
	})
	t.Run("not when enforce went off during the call", func(t *testing.T) {
		b := newRedeemBench(t)
		b.fake.answers = func(w http.ResponseWriter, r *http.Request, login *fakeLogin) {
			block := *b.block
			block.Enforce = config.KeyBudgetEnforceOff
			b.budgets.Apply(&block)
			b.fake.resets(w, r, login)
		}
		b.refused()
		b.wantRedeemed("it was on when the call left", "a")
		if got := b.clearedLogins(); len(got) != 0 {
			t.Errorf("cleared %v", got)
		}
	})
	t.Run("while its 5 hours are out", func(t *testing.T) {
		b := newRedeemBench(t)
		b.poll(only("a", refilled), only("a", func(login *LoginLevels) {
			login.Levels = append(login.Levels, Level{Window: Window5h, Used: 100, ResetsAt: testNow.Add(3 * time.Hour)})
		}))
		if got := b.clearedLogins(); !slices.Equal(got, []string{"auth-a"}) {
			t.Errorf("cleared %v", got)
		}
	})
	t.Run("once when it wasn't written", func(t *testing.T) {
		b := newRedeemBench(t)
		b.refillErr = errors.New("the file " + tokenMark + "a can't be written")
		b.poll(only("a", refilled))
		b.refillErr = nil
		b.poll(only("a", refilled))
		if len(b.clearedLogins()) != 1 || strings.Contains(b.logs.String(), tokenMark) {
			t.Errorf("cleared %v, and logged %s", b.cleared, b.logs)
		}
	})
	for name, change := range map[string]func(b *redeemBench) func(*LoginLevels){
		"with enforce off": func(b *redeemBench) func(*LoginLevels) {
			b.block.Enforce = config.KeyBudgetEnforceOff
			b.budgets.Apply(b.block)
			return refilled
		},
		"without a block": func(b *redeemBench) func(*LoginLevels) {
			b.budgets.Apply(nil)
			return refilled
		},
		"a disabled login": func(b *redeemBench) func(*LoginLevels) {
			b.disabled["auth-a"] = true
			return refilled
		},
		"a login used up again": func(*redeemBench) func(*LoginLevels) {
			return func(login *LoginLevels) { login.RefilledAt = testNow }
		},
		"a refill long ago": func(*redeemBench) func(*LoginLevels) {
			return func(login *LoginLevels) { login.Levels[0].Used, login.RefilledAt = 1, testNow.Add(-2*time.Hour) }
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := newRedeemBench(t)
			b.poll(only("a", change(b)))
			if got := b.clearedLogins(); len(got) != 0 {
				t.Errorf("cleared %v", got)
			}
		})
	}
}

func TestTheStatusNamesTheLoginThatCantBeRedeemed(t *testing.T) {
	b := newRedeemBench(t)
	b.fake.logins["a"].organization = ""
	b.at(testNow.Add(2 * time.Hour))
	b.poll(only("b", func(login *LoginLevels) { login.ReadAt = testNow }))
	status := Status{Providers: []ProviderStatus{{Logins: []LoginStatus{{Index: "index-a"}, {Index: "index-b"}, {Index: "index-c"}}}}}
	b.redeemer.Describe(&status, b.clock())
	encoded, err := json.Marshal(status.Providers[0].Logins)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"redeem_blocked":"no_organization_id"`, `"redeem_blocked":"unread"`, `"redeem_blocked":null`} {
		if strings.Count(string(encoded), want) != 1 {
			t.Errorf("the status lacks %s: %s", want, encoded)
		}
	}
}

func TestATokenReachesNoLogEventOrStore(t *testing.T) {
	for _, answers := range []func(http.ResponseWriter, *http.Request, *fakeLogin){
		nil,
		func(w http.ResponseWriter, r *http.Request, _ *fakeLogin) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, r.Header.Get("Authorization"))
		},
		func(w http.ResponseWriter, r *http.Request, _ *fakeLogin) {
			http.Redirect(w, r, "/"+r.Header.Get("Authorization"), http.StatusSeeOther)
		},
	} {
		b := newRedeemBench(t)
		b.fake.answers = answers
		b.fake.logins["a"].usage = ""
		b.refused()
		b.at(testNow.Add(5 * time.Minute))
		b.poll()
		events, err := json.Marshal(b.feed.events)
		if err != nil {
			t.Fatal(err)
		}
		var saved any
		if _, err = storeOn(b.kv).Load("redeem:2026-12-24", &saved); err != nil {
			t.Fatal(err)
		}
		stored, _ := json.Marshal(saved)
		for where, text := range map[string]string{"log": b.logs.String(), "feed": string(events), "store": string(stored)} {
			if text == "" || strings.Contains(text, "made-up-token") || strings.Contains(text, "org-a") {
				t.Errorf("the %s has %q", where, text)
			}
		}
	}
	b := newRedeemBench(t)
	b.client.Transport = failsWith{errors.New("dial with Bearer " + tokenMark + "a")}
	b.refused()
	if strings.Contains(b.logs.String(), "made-up-token") {
		t.Errorf("logged %s", b.logs)
	}
}

type failsWith struct{ err error }

func (f failsWith) RoundTrip(*http.Request) (*http.Response, error) { return nil, f.err }

func TestAPanicOnTheWayRedeemsNothingAndLeavesTheRestRunning(t *testing.T) {
	b := newRedeemBench(t)
	login := b.redeemer.deps.Login
	b.redeemer.deps.Login = func(string) (RedeemableLogin, bool) { panic("made up") }
	b.refused()
	b.wantRedeemed("a panic")
	b.redeemer.deps.Login = login
	b.at(testNow.Add(11 * time.Minute))
	b.refused()
	b.wantRedeemed("the next refusal", "a")
}

func TestShutdownEndsACallInFlightAndStartsNoOther(t *testing.T) {
	b := newRedeemBench(t)
	arrived := make(chan struct{})
	b.fake.answers = func(_ http.ResponseWriter, r *http.Request, _ *fakeLogin) {
		close(arrived)
		<-r.Context().Done()
	}
	b.redeemer.Refused("sprint", "nitro", []string{"claude"}, noLoginLeft, testNow)
	<-arrived
	if err := b.redeemer.Finish(context.Background()); err != nil {
		t.Fatal(err)
	}
	b.wantTold("at the shutdown", RedeemedAttempted)
	b.at(testNow.Add(time.Hour))
	b.poll()
	b.refused()
	b.wantRedeemed("after the shutdown", "a")
	b.fake.answers = nil
	b.restart()
	b.poll()
	b.refused()
	b.wantRedeemed("after the next start", "a")
	b.wantTold("after the next start", RedeemedAttempted, RedeemedFailed)
}
