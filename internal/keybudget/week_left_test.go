package keybudget

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func in(hours int) time.Time { return testNow.Add(time.Duration(hours) * time.Hour) }

func weekly(used float64, resetsAt time.Time) Level {
	return Level{Window: Window7d, Used: used, ResetsAt: resetsAt}
}

func fiveHours(used float64, resetsAt time.Time) Level {
	return Level{Window: Window5h, Used: used, ResetsAt: resetsAt}
}

func readOn(provider, id string, levels ...Level) LoginLevels {
	login := LoginLevels{AuthID: id + "-someone@example.com.json", Index: "index-" + id, Provider: provider, Masked: "s…@example.com", ReadAt: testNow}
	if provider == "antigravity" {
		login.GeminiLevels = levels
	} else {
		login.Levels = levels
	}
	return login
}

func claudeLogin(id string, levels ...Level) LoginLevels { return readOn("claude", id, levels...) }

func readAgo(age time.Duration, login LoginLevels) LoginLevels {
	login.ReadAt = testNow.Add(-age)
	return login
}

func depsThatKnowTheirLogins() Deps {
	is := func(id, what string) bool { return strings.HasPrefix(id, what) }
	return Deps{
		Enabled:           func(id string) bool { return !is(id, "off") },
		SignInNeededSince: func(id string) (time.Time, bool) { return testNow, is(id, "signed-out") },
		HeldByProvider:    func(id string) (string, time.Time, bool) { return "terms", testNow, is(id, "held") },
	}
}

func shownWeek(left any, logins, read int, nextReset, usedUpUntil any) string {
	shown := func(value any) any {
		if at, isTime := value.(time.Time); isTime {
			return at.UTC().Format(time.RFC3339)
		}
		return value
	}
	encoded, err := json.Marshal([]any{left, logins, read, shown(nextReset), shown(usedUpUntil)})
	if err != nil {
		panic(err)
	}
	return string(encoded)
}

func weekShownBy(status ojson.Result, provider string) string {
	return status.Get(`providers.#(provider=="` + provider + `").week.[left_percent,logins,read,next_reset_at,used_up_until]`).Raw
}

func TestTheWeekLeftPerPoolOfLogins(t *testing.T) {
	atItsReset := testNow
	for name, test := range map[string]struct {
		logins []LoginLevels
		want   string
	}{
		"the mean of what is left, and the earliest reset": {
			[]LoginLevels{claudeLogin("a", weekly(20, in(90))), claudeLogin("b", weekly(85.2, in(30))), claudeLogin("c", weekly(100, in(60)))},
			shownWeek(31.6, 3, 3, in(30), nil),
		},
		"a login of another provider doesn't count": {
			[]LoginLevels{claudeLogin("a", weekly(20, in(90))), readOn("codex", "b", weekly(100, in(1)))},
			shownWeek(80, 1, 1, in(90), nil),
		},
		"no login was read": {
			[]LoginLevels{claudeLogin("a"), claudeLogin("b")},
			shownWeek(nil, 2, 0, nil, nil),
		},
		"one of three is unread": {
			[]LoginLevels{claudeLogin("a", weekly(40, in(90))), claudeLogin("b"), claudeLogin("c", weekly(60, in(80)))},
			shownWeek(50, 3, 2, in(80), nil),
		},
		"a level of an hour ago still holds": {
			[]LoginLevels{readAgo(time.Hour, claudeLogin("a", weekly(40, in(90))))},
			shownWeek(60, 1, 1, in(90), nil),
		},
		"an older one doesn't": {
			[]LoginLevels{readAgo(time.Hour+time.Second, claudeLogin("a", weekly(40, in(90))))},
			shownWeek(nil, 1, 0, nil, nil),
		},
		"a level before a reset that has just passed says nothing": {
			[]LoginLevels{claudeLogin("a", weekly(100, atItsReset)), claudeLogin("b", weekly(100, testNow.Add(-time.Second))), claudeLogin("c", weekly(30, in(20)))},
			shownWeek(70, 3, 1, in(20), nil),
		},
		"a second before the reset it holds": {
			[]LoginLevels{claudeLogin("a", weekly(30, testNow.Add(time.Second)))},
			shownWeek(70, 1, 1, testNow.Add(time.Second), nil),
		},
		"an untouched week has no reset yet": {
			[]LoginLevels{claudeLogin("a", weekly(0, time.Time{}))},
			shownWeek(100, 1, 1, nil, nil),
		},
		"only the 5-hour window was read": {
			[]LoginLevels{claudeLogin("a", fiveHours(100, in(2)))},
			shownWeek(nil, 1, 0, nil, nil),
		},
		"every week is used up": {
			[]LoginLevels{claudeLogin("a", weekly(100, in(50))), claudeLogin("b", weekly(100, in(40)))},
			shownWeek(0, 2, 2, in(40), in(40)),
		},
		"all are used up by the 5-hour window only": {
			[]LoginLevels{claudeLogin("a", weekly(30, in(50)), fiveHours(100, in(3))), claudeLogin("b", weekly(50, in(40)), fiveHours(100, in(2)))},
			shownWeek(60, 2, 2, in(40), in(2)),
		},
		"a login has room once both its windows do": {
			[]LoginLevels{claudeLogin("a", weekly(100, in(1)), fiveHours(100, in(4))), claudeLogin("b", weekly(100, in(3)), fiveHours(100, in(2)))},
			shownWeek(0, 2, 2, in(1), in(3)),
		},
		"the 5-hour window has just reset": {
			[]LoginLevels{claudeLogin("a", weekly(30, in(50)), fiveHours(100, atItsReset))},
			shownWeek(70, 1, 1, in(50), nil),
		},
		"one still has room": {
			[]LoginLevels{claudeLogin("a", weekly(100, in(50))), claudeLogin("b", weekly(99, in(40)), fiveHours(99, in(1)))},
			shownWeek(0.5, 2, 2, in(40), nil),
		},
		"all that were read are used up and one is unread": {
			[]LoginLevels{claudeLogin("a", weekly(100, in(50))), claudeLogin("b")},
			shownWeek(0, 2, 1, in(50), nil),
		},
		"nobody knows when one of them has room": {
			[]LoginLevels{claudeLogin("a", weekly(100, in(50))), claudeLogin("b", weekly(10, in(40)), fiveHours(100, time.Time{}))},
			shownWeek(45, 2, 2, in(40), nil),
		},
		"a window that holds one model only doesn't count": {
			[]LoginLevels{claudeLogin("a", weekly(30, in(50)), Level{Window: "7d:some-model", Used: 100, ResetsAt: in(9)})},
			shownWeek(70, 1, 1, in(50), nil),
		},
		"logins that can't serve don't count": {
			[]LoginLevels{claudeLogin("off", weekly(0, in(1))), claudeLogin("signed-out", weekly(0, in(1))), claudeLogin("held", weekly(0, in(1))), claudeLogin("a", weekly(100, in(9)))},
			shownWeek(0, 1, 1, in(9), in(9)),
		},
		"none can serve": {
			[]LoginLevels{claudeLogin("signed-out", weekly(10, in(1)))},
			shownWeek(nil, 0, 0, nil, nil),
		},
	} {
		t.Run(name, func(t *testing.T) {
			budgets := budgetsFor(t, depsThatKnowTheirLogins(), nil)
			budgets.SetLevels(test.logins)
			for _, caller := range []string{"product", "swarm", OtherKey, "manager"} {
				if got := weekShownBy(statusOf(t, budgets, caller), "claude"); got != test.want {
					t.Errorf("%s sees %s, want %s", caller, got, test.want)
				}
			}
		})
	}
}

func TestTheWeekIsShownWhateverTheBudgetsEnforce(t *testing.T) {
	for _, enforce := range []string{config.KeyBudgetEnforceOff, config.KeyBudgetEnforceWhenReady, config.KeyBudgetEnforceOn} {
		budgets := budgetsFor(t, Deps{}, nil)
		block := *budgets.state.Load().block
		block.Enforce = enforce
		budgets.Apply(&block)
		budgets.SetLevels([]LoginLevels{claudeLogin("a", weekly(40, in(90)))})
		status := statusOf(t, budgets, "swarm")
		if got, want := weekShownBy(status, "claude"), shownWeek(60, 1, 1, in(90), nil); got != want || status.Get("enforce").String() != enforce {
			t.Errorf("enforce %s: %s, want %s", status.Get("enforce").Raw, got, want)
		}
	}
}

func TestAProviderWithoutALoginThatIsReadShowsNoNumber(t *testing.T) {
	budgets := budgetsFor(t, Deps{}, nil)
	budgets.ledger.Add(use("swarm", "kimi", "i1", testNow), million(1))
	if got, want := weekShownBy(statusOf(t, budgets, "swarm"), "kimi"), shownWeek(nil, 0, 0, nil, nil); got != want {
		t.Errorf("%s, want %s", got, want)
	}
}

func TestTheWeekNamesNoLogin(t *testing.T) {
	budgets := budgetsFor(t, Deps{}, nil)
	budgets.SetLevels([]LoginLevels{claudeLogin("a", weekly(40, in(90))), readOn("antigravity", "b", weekly(10, in(80)))})
	reader := statusOf(t, budgets, "swarm").Raw
	for _, private := range []string{"example.com", "index-", "someone", "…"} {
		if strings.Contains(reader, private) {
			t.Errorf("a reader sees %q in %s", private, reader)
		}
	}
	if !strings.Contains(reader, `"left_percent":60`) || !strings.Contains(reader, `"left_percent":90`) {
		t.Errorf("a reader sees no week: %s", reader)
	}
}

func geminiLogins(used float64) (before, now []LoginLevels) {
	for _, id := range []string{"a", "b"} {
		login := readOn("antigravity", id)
		before = append(before, login)
		login.GeminiLevels = []Level{fiveHours(used, in(3)), weekly(used, in(90))}
		now = append(now, login)
	}
	return before, now
}

func TestTheGeminiWeekIsShownAndLeavesTheLoginsLineAlone(t *testing.T) {
	before, now := geminiLogins(100)
	budgets := budgetsFor(t, Deps{}, nil)
	budgets.SetLevels(before)
	statusBefore := statusOf(t, budgets, "manager")
	if got, want := weekShownBy(statusBefore, "antigravity"), shownWeek(nil, 2, 0, nil, nil); got != want {
		t.Errorf("unread: %s, want %s", got, want)
	}
	budgets.SetLevels(now)
	status := statusOf(t, budgets, "manager")
	if got, want := weekShownBy(status, "antigravity"), shownWeek(0, 2, 2, in(90), in(90)); got != want {
		t.Errorf("used up: %s, want %s", got, want)
	}
	for _, field := range []string{"levels_read_at", "levels_stale", `providers.#(provider=="antigravity").logins`} {
		if got, want := status.Get(field).Raw, statusBefore.Get(field).Raw; got != want {
			t.Errorf("%s is %s, before %s", field, got, want)
		}
	}
	if used := status.Get(`providers.#(provider=="antigravity").logins.#.used_percent`).Raw; used != "[null,null]" {
		t.Errorf("used_percent of the logins: %s", used)
	}
}

func TestBudgetsOnAntigravityDontSeeTheGeminiWindows(t *testing.T) {
	type outcome struct {
		Book     book
		Pot      PotState
		Refused  map[string]string
		Withheld map[string][]string
	}
	before, now := geminiLogins(100)
	run := func(logins []LoginLevels) outcome {
		bench := newGateBench(gateKey("prod", "free", "antigravity", 24.0, 0.0), gateKey("swarm", "limited"), gateKey("long", "spare"))
		for _, login := range logins {
			bench.rates.perWeek[login.Index], bench.rates.perFive[login.Index] = 28, 5
		}
		bench.ledger.spend("swarm", "antigravity", 500, testNow.Add(-time.Hour))
		bench.gate.SetLevels(slices.Clone(logins))
		bench.gate.Refresh(testNow)
		got := outcome{Book: *bench.gate.read("antigravity", testNow), Pot: bench.gate.Pot("antigravity", testNow), Refused: map[string]string{}, Withheld: map[string][]string{}}
		for _, key := range []string{"prod", "swarm", "long"} {
			view, reason := bench.serves(key, "antigravity", testNow)
			view.End()
			got.Refused[key], got.Withheld[key] = reason, bench.withheld(key, "antigravity", testNow)
		}
		return got
	}
	want, got := run(before), run(now)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("with the Gemini windows %+v\nwithout them %+v", got, want)
	}
	if got.Book.known || got.Book.spent || got.Refused["prod"] != "" || got.Refused["swarm"] != "" || len(got.Withheld["swarm"]) != 0 {
		t.Errorf("a budget holds something back: %+v", got)
	}
}

func TestTheRateBookLearnsNothingFromTheGeminiWindows(t *testing.T) {
	learnFrom := func(asLevels bool) *RateBook {
		ledger, clock := &fakeLedger{hours: map[string]map[int64]float64{}}, testNow
		book := NewRateBook(Deps{}, Neighbours{Store: &fakeStore{values: map[string]string{}}}, RateSettings{
			Margin: func() float64 { return 10 }, Prices: func() string { return "prices" },
			Since: func(string) time.Time { return time.Time{} }, Now: func() time.Time { return clock },
		})
		for used := range 60 {
			clock = testNow.Add(time.Duration(used) * poll)
			_, logins := geminiLogins(float64(used))
			for i := range logins {
				logins[i].ReadAt = clock
				if asLevels {
					logins[i].Levels = logins[i].GeminiLevels
				}
				ledger.book(logins[i].Index, 5, clock)
			}
			book.Observe(logins, ledger, clock)
		}
		return book
	}
	learned := func(book *RateBook) (windows int) {
		for _, index := range []string{"index-a", "index-b"} {
			for _, window := range []string{Window5h, Window7d} {
				if _, known := book.PerPercent(index, window); known {
					windows++
				}
			}
		}
		return windows
	}
	if learned(learnFrom(true)) == 0 {
		t.Error("these readings teach no rate as Levels either, so they show nothing")
	}
	book := learnFrom(false)
	if windows := learned(book); windows != 0 || book.OutsideUse("index-a")+book.OutsideUse("index-b") != 0 {
		t.Errorf("%d rates were learned", windows)
	}
	if check := book.Check("antigravity"); check.Blocks != 0 || check.OutsideUse != 0 {
		t.Errorf("the check counts %+v", check)
	}
}
