package keybudget

import (
	"math"
	"slices"
	"testing"
	"time"
)

type learningBook struct {
	now    time.Time
	book   *RateBook
	ledger *fakeLedger
}

func (b *gateBench) learnOnTheRealBook(change, now time.Time, logins ...gateLogin) {
	learning := &learningBook{ledger: &fakeLedger{hours: map[string]map[int64]float64{}}}
	learning.book = NewRateBook(Deps{}, Neighbours{}, RateSettings{
		Prices: func() string { return "made-up" },
		Since:  func(string) time.Time { return change },
		Now:    func() time.Time { return learning.now },
	})
	b.learning = learning
	b.restart()

	aBlockEarlier := slices.Clone(logins)
	for i := range aBlockEarlier {
		aBlockEarlier[i].used -= blockPoints
	}
	learning.now = now.Add(-2 * time.Minute)
	learning.observe(aBlockEarlier...)
	for _, login := range logins {
		learning.ledger.book(login.index(), blockPoints*usdBefore, learning.now)
	}
	learning.now = now.Add(-time.Minute)
	learning.observe(logins...)
}

func (l *learningBook) observe(logins ...gateLogin) {
	levels := make([]LoginLevels, 0, len(logins))
	for _, login := range logins {
		levels = append(levels, login.levels(l.now))
	}
	l.book.Observe(levels, l.ledger, l.now)
}

func TestTheWeekOfTheChangeOnTheRealBook(t *testing.T) {
	change, weeks := theWeekOfTheChange(t)
	for name, week := range weeks {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			week := week
			week.believed = knownAhead(change, change)
			scripted := week.run()
			week.learnsOnTheRealBook = true
			learned := week.run()
			learned.passesEvenly(t, change)
			got, want := learned.swarmUSD(week.start, week.until), scripted.swarmUSD(week.start, week.until)
			t.Logf("biggest step of the hold %.3f%%, of the pace %.3f, swarm $%.0f, with a scripted worth $%.0f", learned.biggestHoldJump, learned.biggestPaceJump, got, want)
			if math.Abs(got/want-1) > 0.01 {
				t.Errorf("the swarm got $%v, with a scripted worth $%v", got, want)
			}
		})
		t.Run(name+", shown in whole percents", func(t *testing.T) {
			t.Parallel()
			week := week
			week.learnsOnTheRealBook, week.showsWholePercents = true, true
			week.until = week.logins[0].resets.Add(-cushionFades)
			result := week.run()
			t.Logf("biggest step of the hold %.3f%% at %v", result.biggestHoldJump, result.biggestHoldJumpAt)
			result.keepsWhatIsOwed(t)
		})
	}
}

func TestTheGateAndTheBookPassTheChangeInTheSameMoment(t *testing.T) {
	change := atUTC(t, "2027-01-04T00:00:00Z")
	login := gateLogin{id: "a", provider: "claude", used: 20, resets: change.Add(48 * time.Hour)}
	for name, bookIsAheadBy := range map[string]time.Duration{"one clock": 0, "the book looks a second later": time.Second} {
		for reading, isObservedAfterTheChange := range map[string]bool{"before the next reading": false, "with a reading": true} {
			t.Run(name+", "+reading, func(t *testing.T) {
				bench := newGateBench(gateKey("prod", "free", "claude", 24.0, 0.0), gateKey("swarm", "limited"))
				bench.learnOnTheRealBook(change, change.Add(-time.Minute), login)
				bench.read(change.Add(-time.Minute), login)
				at := func(now time.Time) (held, pace, usdPerPercent float64, isAhead bool) {
					bench.learning.now = now.Add(bookIsAheadBy)
					if isObservedAfterTheChange && !now.Before(change) {
						bench.learning.observe(login)
					}
					bench.gate.write("claude", now)
					book := bench.gate.read("claude", now)
					if !book.at.Equal(now) {
						t.Fatalf("the gate answers for %v, asked at %v", book.at, now)
					}
					usdPerPercent, _ = bench.learning.book.PerPercent(login.index(), Window7d)
					_, _, isAhead = bench.learning.book.ChangeAhead("claude", now)
					return book.logins[0].week.heldAll(), book.pace.usdPerHour, usdPerPercent, isAhead
				}
				firstHeld, firstPace, usd, isAhead := at(change.Add(-2 * time.Second))
				if usd != usdBefore || !isAhead {
					t.Fatalf("two seconds before: $%v a percent, a change ahead: %t", usd, isAhead)
				}
				for _, offset := range []time.Duration{-time.Second, -time.Nanosecond, 0, time.Nanosecond, time.Second} {
					held, pace, usd, isAhead := at(change.Add(offset))
					if math.Abs(held-firstHeld) > 1e-3 || math.Abs(pace/firstPace-1) > 1e-3 {
						t.Errorf("%v from the change: held %v%% and a pace of %v, two seconds before it %v%% and %v", offset, held, pace, firstHeld, firstPace)
					}
					if isThere := offset+bookIsAheadBy >= 0; isAhead != (offset < 0) || isThere != (usd == usdAfterwards) {
						t.Errorf("%v from the change: $%v a percent, a change ahead: %t", offset, usd, isAhead)
					}
				}
			})
		}
	}
}
