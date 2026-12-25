package keybudget

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"math"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	log "github.com/sirupsen/logrus"
)

const (
	OpMode   = "mode"
	OpLimits = "limits"
	OpExtra  = "extra"
)

const ModeOff = "off"

const (
	EndedTime    = "time"
	EndedDollars = "dollars"
	EndedCleared = "cleared"
)

const (
	modeDefault = "default"
	stateOn     = "on"
	stateOff    = "off"

	controlKey          = "control"
	changeKey           = "change:"
	recordsVersion      = 1
	keepRecords         = 35 * 24 * time.Hour
	keepEndedForTheFeed = time.Hour
	daysKept            = 35
	setBackBeyond       = time.Minute
	tickEvery           = 5 * time.Second

	maxIDLength         = 200
	maxThreadLength     = 300
	maxReasonLength     = 500
	minutesThatFitATime = 366 * 24 * 60
	mostUSD             = math.MaxInt32
)

type ControlDeps struct {
	Levels      func() []LoginLevels
	Enabled     func(authID string) bool
	Enforcing   func(provider string, now time.Time) bool
	Redemptions func(now time.Time) (used int, known bool)
}

type Control struct {
	n    Neighbours
	deps ControlDeps

	changing    sync.Mutex
	changesMade patientRead[changeRecord]
	clientKeys  atomic.Pointer[clientKeys]

	loading   sync.Mutex
	keptState patientRead[controlState]

	mu                            sync.RWMutex
	cfg                           *config.KeyBudgetsConfig
	zone                          *time.Location
	files                         map[string]config.KeyBudgetKey
	state                         controlState
	endsToTell                    []changeRecord
	loaded                        bool
	saidUnreadable                bool
	savingChange, saveAfterChange bool
	savedClock                    time.Time

	spare spareSpells
	wake  chan struct{}
}

var _ Controls = (*Control)(nil)

type controlState struct {
	V         int                `json:"v"`
	Clock     time.Time          `json:"clock"`
	Days      map[string]float64 `json:"days"`
	MovedFrom map[string]float64 `json:"moved_from"`
	Changes   []changeRecord     `json:"changes"`
}

type changeRecord struct {
	V            int           `json:"v"`
	Request      ChangeRequest `json:"request"`
	Change       Change        `json:"change"`
	At           time.Time     `json:"at"`
	Until        time.Time     `json:"until"`
	ExtraLeftUSD float64       `json:"left_usd"`
	Ended        time.Time     `json:"ended"`
	EndedAs      string        `json:"ended_as"`
}

func NewControl(neighbours Neighbours, deps ControlDeps) *Control {
	c := &Control{
		n: neighbours.OrNone(), deps: deps, zone: time.UTC,
		state: controlState{V: recordsVersion, Days: map[string]float64{}, MovedFrom: map[string]float64{}},
		wake:  make(chan struct{}, 1),
	}
	c.spare.at = map[string]spareSpell{}
	return c
}

func (c *Control) Apply(cfg *config.KeyBudgetsConfig, now time.Time) {
	zone, files := time.UTC, map[string]config.KeyBudgetKey{}
	if cfg != nil {
		if loaded, errZone := time.LoadLocation(cfg.Timezone); errZone == nil {
			zone = loaded
		}
		for _, key := range cfg.Keys {
			files[key.Name] = key
		}
	}
	c.mu.Lock()
	c.cfg, c.zone, c.files = cfg, zone, files
	c.settle(withoutMonotonic(now))
	c.mu.Unlock()
	if potsStartAnewAfterThis := !enforces(cfg); potsStartAnewAfterThis {
		c.spare.countAnew()
	}
	c.wakeUp()
}

func (c *Control) Run(ctx context.Context, clock func() time.Time) {
	ticker := time.NewTicker(tickEvery)
	defer ticker.Stop()
	for {
		c.Finish(clock())
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-c.wake:
		}
	}
}

func (c *Control) Finish(now time.Time) {
	orWhenItPanics(struct{}{}, func() struct{} { c.Tick(now); return struct{}{} })
}

func (c *Control) Tick(now time.Time) {
	now = withoutMonotonic(now)
	c.load(now)
	c.settleAt(now)
	c.tellEnds()
	c.tickSpare(now)
}

func (c *Control) settleAt(now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.watchClock(now)
	c.settle(now)
	anyInForce := c.inForce(now, func(*changeRecord) bool { return true }) != nil
	diskCouldMissASetBack := c.state.Clock.Sub(c.savedClock) >= setBackBeyond
	if anyInForce && diskCouldMissASetBack {
		c.save()
	}
}

func (c *Control) tellEnds() {
	c.mu.RLock()
	waiting := len(c.endsToTell) > 0
	c.mu.RUnlock()
	if !waiting {
		return
	}
	c.changing.Lock()
	defer c.changing.Unlock()
	c.mu.Lock()
	next := c.state.copy()
	c.savingChange = true
	c.mu.Unlock()
	errSave := c.saveNow(context.Background(), next)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.saved(errSave, next)
}

func (c *Control) saveNow(ctx context.Context, next controlState) error {
	return c.n.Store.SaveNow(ctx, controlKey, next, 0)
}

func (c *Control) saved(errSave error, onDisk controlState) {
	bookedMeanwhile := c.saveAfterChange
	c.savingChange, c.saveAfterChange = false, false
	if errSave != nil {
		c.takeBackOnDisk()
		return
	}
	c.savedClock = onDisk.Clock
	if bookedMeanwhile {
		c.save()
	}
	endedOnDisk := map[string]bool{}
	for _, record := range onDisk.Changes {
		endedOnDisk[record.Change.ID] = record.EndedAs != ""
	}
	c.endsToTell = slices.DeleteFunc(c.endsToTell, func(ended changeRecord) bool {
		if !endedOnDisk[ended.Change.ID] {
			return false
		}
		c.n.Feed.Add(changeEnded(ended))
		return true
	})
}

func withoutMonotonic(now time.Time) time.Time { return now.Round(0) }

func (c *Control) wakeUp() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

func (c *Control) load(now time.Time) {
	c.loading.Lock()
	defer c.loading.Unlock()
	c.mu.RLock()
	loaded := c.loaded
	c.mu.RUnlock()
	if loaded {
		return
	}
	kept, found, errLoad := c.keptState.load(c.n.Store, controlKey)
	unreadable := errLoad != nil || (found && kept.V != recordsVersion)
	c.mu.Lock()
	defer c.mu.Unlock()
	if unreadable {
		if !c.saidUnreadable {
			log.Warnf("key budgets: the changes can't be read, so none is in force: %v", errLoad)
		}
		c.saidUnreadable = true
		return
	}
	for day, usd := range kept.Days {
		c.state.Days[day] += usd
	}
	maps.Copy(c.state.MovedFrom, kept.MovedFrom)
	c.state.Changes, c.state.Clock, c.loaded = kept.Changes, kept.Clock, true
	c.watchClock(now)
	if len(c.state.Days) > 0 {
		c.save()
	}
	for _, record := range c.state.Changes {
		c.keepForARepeat(record)
		c.n.Feed.Add(changeMade(record))
		if record.EndedAs != "" {
			c.n.Feed.Add(changeEnded(record))
		}
	}
}

func (c *Control) Enabled() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cfg != nil
}

func (c *Control) Role(key string) string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.role(key)
}

func (c *Control) role(key string) string {
	if namesOneKey(key) && c.files[key].Mode == config.KeyBudgetModeControl {
		return RoleManager
	}
	return RoleReader
}

func namesOneKey(key string) bool { return key != "" && key != OtherKey }

func (c *Control) Mode(key string, now time.Time) string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if record := c.modeChange(key, now); record != nil {
		return record.Request.Mode
	}
	return c.fileMode(key)
}

func (c *Control) fileMode(key string) string {
	if listed, ok := c.files[key]; ok {
		return listed.Mode
	}
	return config.KeyBudgetModeFree
}

func (c *Control) modeChange(key string, now time.Time) *changeRecord {
	return c.inForce(now, func(record *changeRecord) bool {
		return record.Request.Op == OpMode && record.Request.Key == key
	})
}

func (c *Control) limitsChange(now time.Time) *changeRecord {
	return c.inForce(now, func(record *changeRecord) bool { return record.Request.Op == OpLimits })
}

func (c *Control) inForce(now time.Time, is func(*changeRecord) bool) *changeRecord {
	for i := len(c.state.Changes) - 1; i >= 0; i-- {
		if record := &c.state.Changes[i]; is(record) && c.ending(record, now) == "" {
			return record
		}
	}
	return nil
}

func (c *Control) LimitsOn(now time.Time) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.limitsChange(now) == nil
}

func (c *Control) ExtraUSD(now time.Time) float64 {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return min(c.unspent(now), c.leftToday(now))
}

func (c *Control) unspent(now time.Time) float64 {
	var usd float64
	for i := range c.state.Changes {
		if record := &c.state.Changes[i]; record.Request.Op == OpExtra && c.ending(record, now) == "" {
			usd += record.ExtraLeftUSD
		}
	}
	return usd
}

func (c *Control) Overspent(key, _ string, usd float64, now time.Time) {
	if !(usd > 0) {
		return
	}
	usd = min(usd, mostUSD)
	now = withoutMonotonic(now)
	c.mu.Lock()
	defer c.mu.Unlock()
	switch c.fileMode(key) {
	case config.KeyBudgetModeLimited, config.KeyBudgetModeSpare:
	default:
		return
	}
	if latest := c.state.Clock; now.Before(latest) {
		now = latest
	}
	nitro := c.modeChange(key, now)
	if (nitro == nil || nitro.Request.Mode != config.KeyBudgetModeNitro) && c.limitsChange(now) == nil {
		c.useExtras(usd, now)
	}
	c.state.Days[c.day(now)] += usd
	c.settle(now)
	c.save()
}

func (c *Control) useExtras(usd float64, now time.Time) {
	var extras []*changeRecord
	for i := range c.state.Changes {
		if record := &c.state.Changes[i]; record.Request.Op == OpExtra && c.ending(record, now) == "" {
			extras = append(extras, record)
		}
	}
	slices.SortStableFunc(extras, func(a, b *changeRecord) int { return a.Until.Compare(b.Until) })
	for _, extra := range extras {
		used := min(usd, extra.ExtraLeftUSD)
		extra.ExtraLeftUSD -= used
		usd -= used
	}
}

func (c *Control) day(at time.Time) string { return at.In(c.zone).Format(time.DateOnly) }

func (c *Control) usedFromTodayOn(now time.Time) float64 {
	today := c.day(now)
	usd := c.state.MovedFrom[today]
	for day, spent := range c.state.Days {
		if day >= today {
			usd += spent
		}
	}
	return usd
}

func (c *Control) leftToday(now time.Time) float64 {
	if c.cfg == nil {
		return 0
	}
	return max(0, c.cfg.AgentLimits.ExtraUSDPerDay-c.usedFromTodayOn(now))
}

func (c *Control) maxMinutes() int {
	return int(min(c.cfg.AgentLimits.MaxHours*60, minutesThatFitATime))
}

func (c *Control) ending(record *changeRecord, now time.Time) string {
	switch {
	case record.EndedAs != "" || record.onlyCleared():
		return cmp.Or(record.EndedAs, EndedCleared)
	case !now.Before(record.Until):
		return EndedTime
	case c.cfg == nil || record.Until.Sub(record.At) > time.Duration(c.maxMinutes())*time.Minute:
		return EndedCleared
	case record.Request.Op == OpMode && c.mayTake(record.Request.Key, record.Request.Mode) != nil:
		return EndedCleared
	case record.lifts() && c.leftToday(now) <= 0, record.Request.Op == OpExtra && record.ExtraLeftUSD <= 0:
		return EndedDollars
	}
	return ""
}

func (r *changeRecord) onlyCleared() bool { return r.Until.IsZero() }

func (r *changeRecord) lifts() bool {
	return r.Request.Op != OpMode || r.Request.Mode == config.KeyBudgetModeNitro
}

func (c *Control) settle(now time.Time) {
	canJudge := c.loaded && c.cfg != nil
	if !canJudge {
		return
	}
	changed := false
	for i := range c.state.Changes {
		record := &c.state.Changes[i]
		if record.EndedAs != "" || record.onlyCleared() {
			continue
		}
		if as := c.ending(record, now); as != "" {
			record.EndedAs, record.Ended = as, now
			if as == EndedTime {
				record.Ended = record.Until
			}
			c.report(*record)
			changed = true
		}
	}
	kept := slices.DeleteFunc(c.state.Changes, func(record changeRecord) bool {
		untold := slices.ContainsFunc(c.endsToTell, func(ended changeRecord) bool { return ended.Change.ID == record.Change.ID })
		return !record.Ended.IsZero() && now.Sub(record.Ended) > keepEndedForTheFeed && !untold
	})
	changed = changed || len(kept) != len(c.state.Changes)
	c.state.Changes = kept
	forgetOldDays(c.state.Days)
	forgetOldDays(c.state.MovedFrom)
	if changed {
		c.save()
	}
}

func forgetOldDays(usdByDay map[string]float64) {
	days := slices.Sorted(maps.Keys(usdByDay))
	for _, old := range days[:max(0, len(days)-daysKept)] {
		delete(usdByDay, old)
	}
}

func (c *Control) report(ended changeRecord) {
	c.endsToTell = append(c.endsToTell, ended)
	c.keepForARepeat(ended)
	c.wakeUp()
}

func (c *Control) keepForARepeat(record changeRecord) {
	c.n.Store.Save(changeKey+record.Change.ID, record, keepRecords)
}

func (c *Control) watchClock(now time.Time) {
	if !c.loaded {
		return
	}
	back := c.state.Clock.Sub(now)
	if back <= setBackBeyond {
		if now.After(c.state.Clock) {
			c.state.Clock = now
		}
		return
	}
	for i := range c.state.Changes {
		record := &c.state.Changes[i]
		if record.EndedAs == "" && !record.onlyCleared() {
			record.At, record.Until = record.At.Add(-back), record.Until.Add(-back)
		} else if record.Ended.After(now) {
			record.Ended = now
		}
	}
	local := now.In(c.zone)
	tomorrow := local.AddDate(0, 0, 1).Format(time.DateOnly)
	for day, usd := range maps.Clone(c.state.Days) {
		if day > tomorrow {
			delete(c.state.Days, day)
			c.state.Days[tomorrow] += usd
			c.state.MovedFrom[day] += usd
		}
	}
	c.state.Clock = now
	c.save()
}

func (c *Control) save() {
	switch {
	case !c.loaded:
	case c.savingChange:
		c.saveAfterChange = true
	default:
		c.savedClock = c.state.Clock
		c.n.Store.Save(controlKey, c.state.copy(), 0)
	}
}

func (c *Control) takeBackOnDisk() { c.save() }

func (s controlState) copy() controlState {
	s.Days, s.MovedFrom, s.Changes = maps.Clone(s.Days), maps.Clone(s.MovedFrom), slices.Clone(s.Changes)
	return s
}

func (c *Control) Change(ctx context.Context, caller string, request ChangeRequest, clock func() time.Time) (Change, *APIError) {
	request.Reason, request.Thread = c.textToKeep(request.Reason, maxReasonLength), c.textToKeep(request.Thread, maxThreadLength)
	c.changing.Lock()
	defer c.changing.Unlock()
	afterTheWait := withoutMonotonic(clock())
	change, refusal := c.change(ctx, caller, request, afterTheWait)
	if refusal != nil {
		c.tellRefusal(caller, request.Thread, refusal)
	}
	return change, refusal
}

func (c *Control) tellRefusal(caller, thread string, refusal *APIError) {
	if c.Enabled() {
		c.n.Feed.Add(changeRefused(caller, thread, refusal))
	}
}

func (c *Control) change(ctx context.Context, caller string, request ChangeRequest, now time.Time) (Change, *APIError) {
	if c.Enabled() {
		c.load(now)
	}
	c.mu.RLock()
	refusal := c.admit(caller)
	c.mu.RUnlock()
	if refusal != nil {
		return Change{}, refusal
	}
	if !validID(request.ID) {
		return Change{}, refuse(CodeBadRequest, "id must be 1 to %d visible ASCII characters.", maxIDLength)
	}
	if c.hideSecrets(request.ID) != request.ID {
		return Change{}, refuse(CodeBadRequest, "id must not hold a key or an email address.")
	}

	earlier, errLoad := c.earlier(request.ID)
	if errLoad != nil {
		return Change{}, refuse(CodeNotReady, "The changes made earlier can't be read.")
	}
	if earlier != nil {
		if !reflect.DeepEqual(earlier.Request, request) {
			return Change{}, refuse(CodeIDReused, "Another change has this id.")
		}
		return earlier.Change, nil
	}

	record, next, refusal := c.prepare(caller, request, c.redemptions(now), now)
	if refusal != nil {
		return Change{}, refusal
	}
	evenIfTheCallerHangsUp := context.WithoutCancel(ctx)
	errSave := c.saveNow(evenIfTheCallerHangsUp, next)

	c.mu.Lock()
	defer c.mu.Unlock()
	if errSave == nil {
		for _, replaced := range c.enter(&c.state, record, now) {
			c.report(replaced)
		}
	}
	c.saved(errSave, next)
	if errSave != nil {
		log.Warnf("key budgets: a change could not be saved and was not made: %v", errSave)
		return Change{}, refuse(CodeNotReady, "The change could not be saved, so it was not made.")
	}
	c.keepForARepeat(record)
	c.n.Feed.Add(changeMade(record))
	return record.Change, nil
}

func (c *Control) prepare(caller string, request ChangeRequest, redeemed *int, now time.Time) (changeRecord, controlState, *APIError) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.watchClock(now)
	c.settle(now)
	record, refusal := c.judge(caller, request, redeemed, now)
	if refusal != nil {
		return changeRecord{}, controlState{}, refusal
	}
	next := c.state.copy()
	c.enter(&next, record, now)
	c.savingChange = true
	return record, next, nil
}

func (c *Control) Malformed(caller, thread, why string) *APIError {
	thread = c.textToKeep(thread, maxThreadLength)
	c.mu.RLock()
	refusal := c.admit(caller)
	c.mu.RUnlock()
	if refusal == nil {
		refusal = &APIError{Code: CodeBadRequest, Message: why}
	}
	c.tellRefusal(caller, thread, refusal)
	return refusal
}

func (c *Control) admit(caller string) *APIError {
	switch {
	case c.cfg == nil:
		return refuse(CodeNotReady, "No key-budgets block is in force.")
	case c.role(caller) != RoleManager:
		return refuse(CodeNotManager, "Only a control key may change the budgets.")
	case !c.loaded:
		return refuse(CodeNotReady, "The changes made earlier can't be read, so the day's bounds aren't known.")
	}
	return nil
}

func (c *Control) earlier(id string) (*changeRecord, error) {
	c.mu.RLock()
	for _, record := range c.state.Changes {
		if record.Change.ID == id {
			c.mu.RUnlock()
			return &record, nil
		}
	}
	c.mu.RUnlock()
	record, found, errLoad := c.changesMade.load(c.n.Store, changeKey+id)
	if errLoad != nil || !found {
		return nil, errLoad
	}
	return &record, nil
}

func (c *Control) enter(state *controlState, record changeRecord, now time.Time) (replaced []changeRecord) {
	for i := range state.Changes {
		if older := &state.Changes[i]; record.replaces(older) && c.ending(older, now) == "" {
			older.EndedAs, older.Ended = EndedCleared, now
			replaced = append(replaced, *older)
		}
	}
	state.Changes = append(state.Changes, record)
	return replaced
}

func (r *changeRecord) replaces(older *changeRecord) bool {
	return r.Request.Op != OpExtra && r.Request.Op == older.Request.Op && r.Request.Key == older.Request.Key
}

func (c *Control) judge(caller string, request ChangeRequest, redeemed *int, now time.Time) (changeRecord, *APIError) {
	if refusalByTheFileNow := c.admit(caller); refusalByTheFileNow != nil {
		return changeRecord{}, refusalByTheFileNow
	}
	if refusal := checkShape(request); refusal != nil {
		return changeRecord{}, refusal
	}
	record := changeRecord{V: recordsVersion, Request: request, At: now, Change: Change{
		ID: request.ID, Op: request.Op, Key: request.Key, Reason: request.Reason, Thread: request.Thread,
	}}
	switch request.Op {
	case OpMode:
		if refusal := c.mayTake(request.Key, request.Mode); refusal != nil {
			return changeRecord{}, refusal
		}
		record.Change.Value = request.Mode
	case OpLimits:
		record.Change.Value = request.State
	case OpExtra:
		record.Change.Value, record.ExtraLeftUSD = *request.USD, *request.USD
	}
	if clears(request) {
		record.Ended = now
		return record, nil
	}

	if asked, most := *request.Minutes, c.maxMinutes(); asked > most {
		return changeRecord{}, refuse(CodeTooLong, "A change may last %d minutes at most.", most).past(float64(most), float64(asked))
	}
	if refusal := c.checkDay(&record, redeemed, now); refusal != nil {
		return changeRecord{}, refusal
	}
	record.Until = now.Add(time.Duration(*request.Minutes) * time.Minute)
	record.Change.Until = At(record.Until)
	return record, nil
}

func (c *Control) checkDay(record *changeRecord, redeemed *int, now time.Time) *APIError {
	if !record.lifts() {
		return nil
	}
	limits, renews := c.cfg.AgentLimits, c.renewsAt(now).UTC().Format("15:04Z")
	if record.Request.Mode == config.KeyBudgetModeNitro {
		if redeemed == nil {
			return refuse(CodeNotReady, "Today's free resets can't be counted.")
		}
		if used := *redeemed; used >= limits.RedemptionsPerDay {
			return refuse(CodeOverDailyRedemptions, "Today's free resets are redeemed: %d of %d. The day renews at %s.",
				used, limits.RedemptionsPerDay, renews).past(float64(limits.RedemptionsPerDay), float64(used+1))
		}
	}
	used, granted, most := c.usedFromTodayOn(now), c.unspent(now), limits.ExtraUSDPerDay
	if used >= most {
		return refuse(CodeOverDailyUSD, "Agents have added today's %s. Only the user can raise it. The day renews at %s.",
			dollars(most), renews).past(most, roundUSD(used+record.ExtraLeftUSD))
	}
	left := roundUSD(max(0, most-used-granted))
	if record.Request.Op == OpExtra && record.ExtraLeftUSD > left {
		return refuse(CodeOverDailyUSD, "%s of today's %s is left to grant: %s is used and %s is granted already. The day renews at %s.",
			dollars(left), dollars(most), dollars(used), dollars(granted), renews).past(most, roundUSD(used+granted+record.ExtraLeftUSD))
	}
	return nil
}

func (c *Control) redemptions(now time.Time) *int {
	count := func() *int {
		if c.deps.Redemptions == nil {
			return new(int)
		}
		redeemed, known := c.deps.Redemptions(now)
		if !known {
			return nil
		}
		return &redeemed
	}
	return orWhenItPanics(nil, count)
}

func orWhenItPanics[T any](fallback T, ask func() T) (answer T) {
	defer func() {
		if recovered := recover(); recovered != nil {
			log.WithField("panic", panicWithoutItsValue(recovered)).Error("key budgets: a part of the changes failed")
			answer = fallback
		}
	}()
	return ask()
}

func (c *Control) renewsAt(now time.Time) time.Time {
	year, month, day := now.In(c.zone).Date()
	return time.Date(year, month, day+1, 0, 0, 0, 0, c.zone)
}

func (c *Control) mayTake(key, mode string) *APIError {
	listed := c.files[key]
	allowed := map[string][]string{
		config.KeyBudgetModeLimited: {config.KeyBudgetModeLimited, config.KeyBudgetModeSpare, config.KeyBudgetModeNitro, modeDefault},
		config.KeyBudgetModeSpare:   {config.KeyBudgetModeSpare, ModeOff, modeDefault},
	}[listed.Mode]
	if allowed == nil || len(listed.Guarantee) > 0 {
		return refuse(CodeNotChangeable, "Only a key that the file lists as limited or spare, and without a guarantee, can be changed.")
	}
	if !slices.Contains(allowed, mode) {
		return refuse(CodeModeNotAllowed, "%s is %s in the file. A change may set it to %s.", key, listed.Mode, strings.Join(allowed, ", "))
	}
	return nil
}

func clears(request ChangeRequest) bool {
	return request.Op == OpMode && request.Mode == modeDefault || request.Op == OpLimits && request.State == stateOn
}

func checkShape(request ChangeRequest) *APIError {
	bad := func(format string, args ...any) *APIError { return refuse(CodeBadRequest, format, args...) }
	switch request.Op {
	case OpMode:
		switch request.Mode {
		case config.KeyBudgetModeFree, config.KeyBudgetModeLimited, config.KeyBudgetModeNitro,
			config.KeyBudgetModeSpare, config.KeyBudgetModeControl, ModeOff, modeDefault:
		default:
			return bad("mode must be limited, spare, nitro, off or default.")
		}
		if request.Key == "" || request.State != "" || request.USD != nil {
			return bad("mode takes key and mode, and neither state nor usd.")
		}
	case OpLimits:
		if request.State != stateOn && request.State != stateOff {
			return bad("state must be on or off.")
		}
		if request.Key != "" || request.Mode != "" || request.USD != nil {
			return bad("limits takes state, and neither key, mode nor usd.")
		}
	case OpExtra:
		if request.USD == nil || !(*request.USD > 0) || *request.USD > mostUSD {
			return bad("usd must be above 0, and at most %d.", mostUSD)
		}
		if request.Key != "" || request.Mode != "" || request.State != "" {
			return bad("extra takes usd, and neither key, mode nor state.")
		}
	case "guarantee", "cushion", "enforce", "agent_limits", "agent-limits":
		return refuse(CodeNotChangeable, "Only the user can change this, in the config file.")
	default:
		return bad("op must be mode, limits or extra.")
	}
	if request.Minutes == nil && !clears(request) || request.Minutes != nil && *request.Minutes < 1 {
		return bad("minutes must be 1 or more.")
	}
	if !validText(request.Reason, maxReasonLength) {
		return bad("reason must be 1 to %d characters on one line.", maxReasonLength)
	}
	if !validText(request.Thread, maxThreadLength) {
		return bad("thread must be 1 to %d characters on one line.", maxThreadLength)
	}
	return nil
}

var (
	fullEmail = regexp.MustCompile(`[A-Za-z0-9._%+-]*[A-Za-z0-9_%+-]@[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)+`)
	keyLike   = regexp.MustCompile(`\b(sk-|sk_|AIza|ghp_|gho_|github_pat_|xai-|ya29\.|eyJ)[A-Za-z0-9._-]{8,}`)
)

const hiddenKey, hiddenEmail = "[key]", "[email]"

func (c *Control) HideClientKeys(keys []string) { c.clientKeys.Store(hashedClientKeys(keys)) }

func (c *Control) textToKeep(text string, most int) string {
	if refusedForItsLength := utf8.RuneCountInString(text) > most; refusedForItsLength {
		return ""
	}
	return c.hideSecrets(text)
}

func (c *Control) hideSecrets(text string) string {
	text = c.clientKeys.Load().hideIn(text)
	return keyLike.ReplaceAllString(fullEmail.ReplaceAllString(text, hiddenEmail), hiddenKey)
}

func validID(id string) bool {
	return id != "" && len(id) <= maxIDLength && !strings.ContainsFunc(id, func(r rune) bool { return r <= ' ' || r > '~' })
}

func validText(text string, most int) bool {
	return strings.TrimSpace(text) != "" && utf8.ValidString(text) && utf8.RuneCountInString(text) <= most &&
		!strings.ContainsFunc(text, unicode.IsControl)
}

func refuse(code, format string, args ...any) *APIError {
	return &APIError{Code: code, Message: fmt.Sprintf(format, args...)}
}

func (e *APIError) past(bound, asked float64) *APIError {
	e.Bound, e.Asked = &bound, &asked
	return e
}

func roundUSD(usd float64) float64 { return math.Round(usd*100) / 100 }

func dollars(usd float64) string {
	return "$" + strings.TrimSuffix(strconv.FormatFloat(usd, 'f', 2, 64), ".00")
}

func changeMade(record changeRecord) Event {
	return Event{
		ID: "change-" + record.Change.ID, At: record.At, Kind: EventChange, Key: record.Change.Key,
		Reason: "change", Detail: map[string]any{"change": record.Change},
	}
}

func changeEnded(record changeRecord) Event {
	return Event{
		ID: "change_ended-" + record.Change.ID, At: record.Ended, Kind: EventChangeEnded, Key: record.Change.Key,
		Reason: record.EndedAs, Detail: map[string]any{"change": record.Change},
	}
}

func changeRefused(asker, thread string, refusal *APIError) Event {
	if !validText(thread, maxThreadLength) {
		thread = ""
	}
	return Event{Kind: EventChangeRefused, Key: asker, Reason: refusal.Code, Detail: map[string]any{
		"message": refusal.Message, "bound": refusal.Bound, "asked": refusal.Asked, "thread": thread,
	}}
}

func (c *Control) Describe(status *Status, now time.Time) {
	for i := range status.Providers {
		status.Providers[i].Spare = c.spareStatus(status.Providers[i].Provider, now)
	}
	redeemed := c.redemptions(now)
	c.mu.RLock()
	defer c.mu.RUnlock()
	for i := range status.Keys {
		key := &status.Keys[i]
		key.ModeInFile = c.fileMode(key.Key)
		key.Mode = key.ModeInFile
		if record := c.modeChange(key.Key, now); record != nil {
			change := record.Change
			key.Mode, key.ModeUntil = record.Request.Mode, At(record.Until)
			key.SetByThread, key.Reason = &change.Thread, &change.Reason
		}
	}
	if !c.loaded || c.cfg == nil {
		return
	}
	status.Limits = &Limits{On: true}
	if record := c.limitsChange(now); record != nil {
		change := record.Change
		status.Limits = &Limits{OffUntil: At(record.Until), SetByThread: &change.Thread, Reason: &change.Reason}
	}
	if redeemed != nil {
		status.AgentBounds = &AgentBounds{
			ExtraUSDUsed: roundUSD(c.usedFromTodayOn(now)), ExtraUSDMax: c.cfg.AgentLimits.ExtraUSDPerDay,
			RedemptionsUsed: *redeemed, RedemptionsMax: c.cfg.AgentLimits.RedemptionsPerDay,
			MaxMinutes: c.maxMinutes(), RenewsAt: c.renewsAt(now).UTC(),
		}
	}
	manager := c.role(status.You.Key) == RoleManager
	status.Changes = []Change{}
	for i := range c.state.Changes {
		record := &c.state.Changes[i]
		if c.ending(record, now) != "" || !manager && record.Change.Key != "" && record.Change.Key != status.You.Key {
			continue
		}
		change, untilByTheClockNow := record.Change, At(record.Until)
		change.Until = untilByTheClockNow
		status.Changes = append(status.Changes, change)
	}
}
