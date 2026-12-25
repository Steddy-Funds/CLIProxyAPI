package keybudget

import (
	"cmp"
	"slices"
	"time"
)

const (
	week         = 7 * 24 * time.Hour
	levelLife    = time.Hour
	cushionFades = 24 * time.Hour
	crumbUSD     = 1e-6
	noGuarantee  = -1
)

type owed struct {
	key       string
	day, week float64
	today     float64
	lastWeek  float64
	usedSince func(time.Time) float64
}

func (o owed) leftToday() float64 {
	left := o.day - o.today
	if o.week > 0 {
		left = min(left, o.week-o.lastWeek)
	}
	return max(0, left)
}

func (o owed) needUntil(reset, now time.Time, zone *time.Location) float64 {
	if !reset.After(now) {
		return 0
	}
	midnight := dayAfter(now, zone)
	need := max(0, o.day-o.today)
	if reset.Before(midnight) {
		need = min(need, o.day*float64(reset.Sub(now))/float64(midnight.Sub(dayOf(now, zone))))
	}
	for midnight.Before(reset) {
		next := dayAfter(midnight, zone)
		need += o.day * min(1, float64(reset.Sub(midnight))/float64(next.Sub(midnight)))
		midnight = next
	}
	if o.week > 0 {
		need = min(need, max(0, o.week-o.usedSince(reset.Add(-week))))
	}
	return need
}

func dayOf(at time.Time, zone *time.Location) time.Time {
	year, month, day := at.In(zone).Date()
	return time.Date(year, month, day, 0, 0, 0, 0, zone)
}

func dayAfter(at time.Time, zone *time.Location) time.Time {
	year, month, day := at.In(zone).Date()
	return time.Date(year, month, day+1, 0, 0, 0, 0, zone)
}

func hours(d time.Duration) float64 { return d.Hours() }

type window struct {
	read     bool
	known    bool
	left     float64
	rate     float64
	resetsAt time.Time
	held     []float64
	heldUSD  []float64
	unmet    []bool

	changesAt time.Time
	rateAfter float64
}

type worthChange struct {
	at       time.Time
	usdAfter float64
}

func changeAhead(provider string, rates Rates, now time.Time) worthChange {
	at, usdAfter, ahead := rates.ChangeAhead(provider, now)
	if !ahead || !at.After(now) || usdAfter <= 0 {
		return worthChange{}
	}
	return worthChange{at, usdAfter}
}

func (c worthChange) times(share float64) worthChange {
	return worthChange{c.at, c.usdAfter * share}
}

func (w window) changingWorth(change worthChange, now time.Time) window {
	w.rateAfter = w.rate
	switch {
	case !w.known || change.at.IsZero() || !change.at.Before(w.resetsAt):
	case change.at.After(now):
		w.changesAt, w.rateAfter = change.at, change.usdAfter
	default:
		w.rate, w.rateAfter = change.usdAfter, change.usdAfter
	}
	return w
}

func (w window) changesItsWorth() bool { return !w.changesAt.IsZero() }

func (w window) evenRate(now time.Time) float64 {
	if !w.changesItsWorth() {
		return w.rate
	}
	before, after := hours(w.changesAt.Sub(now)), hours(w.resetsAt.Sub(w.changesAt))
	return (before + after) / (before/w.rate + after/w.rateAfter)
}

func (w window) losesWorth() bool { return w.changesItsWorth() && w.rateAfter < w.rate }

func (w window) mostNeededAtLessWorth(guarantee owed, zone *time.Location) float64 {
	if !w.losesWorth() {
		return 0
	}
	ifNothingIsUsedBefore := owed{day: guarantee.day}
	return ifNothingIsUsedBefore.needUntil(w.resetsAt, w.changesAt, zone)
}

type holding struct {
	percent, usd float64
	unmet        bool
}

func (w window) hold(usd, mostAtLessWorth, margin float64) holding {
	room := max(0, w.left-w.heldAll())
	usdAfter := min(usd, mostAtLessWorth)
	wantedAfter := usdAfter * margin / w.rateAfter
	wanted := (usd-usdAfter)*margin/w.rate + wantedAfter
	if wanted <= room {
		return holding{wanted, usd, false}
	}
	after := min(wantedAfter, room)
	return holding{room, ((room-after)*w.rate + after*w.rateAfter) / margin, true}
}

func (w window) heldAbove(place int) float64 {
	total := 0.0
	for _, held := range w.held[:min(place, len(w.held))] {
		total += held
	}
	return total
}

func (w window) emptyWhileOwedAbove(place int) bool {
	return w.left <= 0 && slices.Contains(w.unmet[:min(place, len(w.unmet))], true)
}

func (w window) heldAll() float64 { return w.heldAbove(len(w.held)) }

type loginBook struct {
	authID, index string
	week, short   window
	freeResets    int
	cushion       float64
}

func readWindow(login LoginLevels, name string, length time.Duration, rates Rates, now time.Time) window {
	for _, level := range login.Levels {
		if level.Window != name {
			continue
		}
		used, resetsAt := min(100, max(0, level.Used)), level.ResetsAt
		switch {
		case resetsAt.IsZero() && used > 0:
			return window{}
		case resetsAt.IsZero():
			resetsAt = now.Add(length)
		case !resetsAt.After(now):
			used = 0
			resetsAt = resetsAt.Add(length * (now.Sub(resetsAt)/length + 1))
		}
		rate, known := rates.PerPercent(login.Index, name)
		return window{read: true, known: known && rate > 0, left: 100 - used, rate: rate, resetsAt: resetsAt}
	}
	return window{}
}

func (l loginBook) spent() bool {
	return l.week.read && l.week.left <= 0 || l.short.read && l.short.left <= 0
}

func readLogin(login LoginLevels, rates Rates, change worthChange, now time.Time) loginBook {
	book := loginBook{
		authID: login.AuthID,
		index:  login.Index,
		week:   readWindow(login, Window7d, week, rates, now),
		short:  readWindow(login, Window5h, 5*time.Hour, rates, now),
	}
	if weekRate := book.week.rate; book.week.known {
		book.week = book.week.changingWorth(change, now)
		book.short = book.short.changingWorth(change.times(book.short.rate/weekRate), now)
	}
	if login.FreeResetsKnown && (login.FreeUntil.IsZero() || login.FreeUntil.After(now)) {
		book.freeResets = max(0, login.FreeResets)
	}
	return book
}

func readLogins(levels []LoginLevels, rates Rates, change worthChange, now time.Time) (logins []loginBook) {
	for _, login := range levels {
		logins = append(logins, readLogin(login, rates, change, now))
	}
	return logins
}

func placeHolds(logins []loginBook, guarantees []owed, margin, cushion float64, now time.Time, zone *time.Location) []float64 {
	order := make([]*loginBook, 0, len(logins))
	for i := range logins {
		login := &logins[i]
		login.week.held = make([]float64, len(guarantees))
		login.week.heldUSD = make([]float64, len(guarantees))
		login.short.held = make([]float64, len(guarantees))
		login.week.unmet = make([]bool, len(guarantees))
		login.short.unmet = make([]bool, len(guarantees))
		if login.week.known {
			order = append(order, login)
		}
	}
	slices.SortStableFunc(order, func(a, b *loginBook) int {
		if (a.freeResets > 0) != (b.freeResets > 0) {
			return cmp.Compare(min(a.freeResets, 1), min(b.freeResets, 1))
		}
		return b.week.resetsAt.Compare(a.week.resetsAt)
	})

	short := make([]float64, len(guarantees))
	for place, guarantee := range guarantees {
		rest := 0.0
		for i, login := range order {
			need := guarantee.needUntil(login.week.resetsAt, now, zone)
			if i == 0 {
				rest = need
			}
			usd := min(rest, need)
			if usd < crumbUSD {
				continue
			}
			held := login.week.hold(usd, login.week.mostNeededAtLessWorth(guarantee, zone), margin)
			login.week.held[place], login.week.heldUSD[place], login.week.unmet[place] = held.percent, held.usd*margin, held.unmet
			rest -= held.usd

			if login.short.known {
				today := min(guarantee.leftToday(), held.usd)
				atLessWorth := 0.0
				if login.short.losesWorth() {
					atLessWorth = today
				}
				short := login.short.hold(today, atLessWorth, margin)
				login.short.held[place], login.short.unmet[place] = short.percent, short.unmet
			}
		}
		short[place] = max(0, rest)
	}
	for _, login := range order {
		if login.week.heldAll() > 0 {
			login.cushion = cushion * min(1, float64(login.week.resetsAt.Sub(now))/float64(cushionFades))
		}
	}
	return short
}

func (l loginBook) owesAGuarantee() bool {
	return l.week.heldAll() > 0 || l.week.emptyWhileOwedAbove(len(l.week.unmet))
}

func (w window) freesUpAt(now time.Time, zone *time.Location) time.Time {
	if nextDay := dayAfter(now, zone); w.left > 0 && nextDay.Before(w.resetsAt) {
		return nextDay
	}
	return w.resetsAt
}

func (l loginBook) servesAKeyWithoutAGuarantee() bool {
	_, held := l.withholds(noGuarantee)
	return l.week.read && !l.spent() && !held
}

func (l loginBook) withholds(place int) (window, bool) {
	for _, w := range [...]window{l.week, l.short} {
		if !w.known {
			continue
		}
		above := place
		if place < 0 {
			above = len(w.held)
		}
		stop := w.heldAbove(above)
		if place < 0 && stop > 0 {
			stop += l.cushion
		}
		if stop > 0 && w.left <= stop || w.emptyWhileOwedAbove(above) {
			return w, true
		}
	}
	return window{}, false
}
