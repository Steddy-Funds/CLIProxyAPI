package keybudget

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

const (
	redeemProvider = "claude"

	emptyFromPercent = 95
	leastFall        = 3

	looksAgainAfter    = 10 * time.Minute
	refillIsNewsFor    = time.Hour
	pollShowsTheEnd    = 2 * time.Minute
	noPollShowsTheEnd  = 2 * time.Hour
	attemptsKeptFor    = 35 * 24 * time.Hour
	attemptsReadBefore = 7
	attemptsReadAfter  = 35
	loadingTimeout     = 2 * time.Second
	savingTimeout      = 5 * time.Second
	resetReadTimeout   = 15 * time.Second
	redeemTimeout      = 25 * time.Second
	finishingGrace     = time.Second

	RedeemedAttempted = "attempted"
	RedeemedWorked    = "worked"
	RedeemedFailed    = "failed"
	RedeemedUnknown   = "unknown"

	RedeemBlockedNoOrganization = "no_organization_id"
	RedeemBlockedUnread         = "unread"
)

type RedeemableLogin struct {
	Organization string
	Do           func(ctx context.Context, req *http.Request) (*http.Response, error)
}

type RedeemDeps struct {
	BaseURL   string
	Login     func(authID string) (RedeemableLogin, bool)
	Enforcing func(provider string, now time.Time) bool
	ModeNow   func(key string, now time.Time) string
	Refilled  func(ctx context.Context, authID string, before time.Time) error
	Publish   func([]LoginLevels)
}

type Redeemer struct {
	budgets *Budgets
	deps    RedeemDeps
	claude  claudeResets

	publishing sync.Mutex
	levels     atomic.Pointer[[]LoginLevels]
	looking    atomic.Bool
	lastLook   atomic.Pointer[time.Time]

	mu       sync.Mutex
	loaded   bool
	loading  chan loadedRedemptions
	saidLost bool
	patience time.Duration
	attempts []redemption

	following     sync.Mutex
	cleared       map[string]time.Time
	clearedByLook map[string]time.Time

	life  sync.Mutex
	ended bool
	ctx   context.Context
	stop  context.CancelFunc
	tasks sync.WaitGroup
}

type redemption struct {
	ID       string    `json:"id"`
	Day      string    `json:"day"`
	At       time.Time `json:"at"`
	Key      string    `json:"key"`
	Index    string    `json:"index"`
	Used     float64   `json:"used"`
	ResetsAt time.Time `json:"resets_at"`
	End      string    `json:"end,omitempty"`
}

type savedRedemptions struct {
	V        int          `json:"v"`
	Attempts []redemption `json:"attempts"`
}

func NewRedeemer(budgets *Budgets, deps RedeemDeps) *Redeemer {
	ctx, stop := context.WithCancel(context.Background())
	return &Redeemer{
		budgets: budgets, deps: deps, claude: newClaudeResets(deps.BaseURL), patience: loadingTimeout,
		cleared: map[string]time.Time{}, clearedByLook: map[string]time.Time{}, ctx: ctx, stop: stop,
	}
}

func (r *Redeemer) Refused(key, mode string, providers []string, err error, now time.Time) {
	if r == nil || mode != config.KeyBudgetModeNitro || !slices.Contains(providers, redeemProvider) || !nothingLeftToServe(err) {
		return
	}
	if r.looking.Load() || r.lookedLately(now) || len(r.outOfQuota(now)) == 0 || !r.looking.CompareAndSwap(false, true) {
		return
	}
	started := r.inBackground("a free reset wasn't redeemed", func(ctx context.Context) {
		defer r.looking.Store(false)
		r.redeemOne(ctx, key)
	})
	if !started {
		r.looking.Store(false)
	}
}

func nothingLeftToServe(err error) bool {
	if denied, ok := errors.AsType[*auth.BudgetDenied](err); ok && denied != nil {
		return false
	}
	if refused, ok := errors.AsType[*auth.Error](err); ok && refused != nil && refused.Code == "auth_unavailable" {
		return true
	}
	status, ok := errors.AsType[interface {
		error
		StatusCode() int
	}](err)
	return ok && status.StatusCode() == http.StatusTooManyRequests
}

func (r *Redeemer) outOfQuota(now time.Time) []LoginLevels {
	var out []LoginLevels
	for _, login := range r.enabledLogins() {
		if unread(login, now) || !withoutQuota(login, now) {
			return nil
		}
		out = append(out, login)
	}
	return out
}

func (r *Redeemer) enabledLogins() []LoginLevels {
	var out []LoginLevels
	if levels := r.levels.Load(); levels != nil {
		for _, login := range *levels {
			if providerName(login.Provider) == redeemProvider && r.budgets.loginEnabled(login) {
				out = append(out, login)
			}
		}
	}
	return out
}

func unread(login LoginLevels, now time.Time) bool {
	_, known := levelOf(login, Window7d)
	return !known || now.Sub(login.ReadAt).Abs() > levelLife
}

func withoutQuota(login LoginLevels, now time.Time) bool {
	return slices.ContainsFunc(login.Levels, func(level Level) bool {
		return (level.Window == Window7d || level.Window == Window5h) && level.Used >= emptyFromPercent && level.ResetsAt.After(now)
	})
}

func levelOf(login LoginLevels, window string) (Level, bool) {
	at := slices.IndexFunc(login.Levels, func(level Level) bool { return level.Window == window })
	if at < 0 {
		return Level{}, false
	}
	return login.Levels[at], true
}

func (g *Gate) ModeNow(key string, now time.Time) string {
	g.mu.Lock()
	inForce := g.policy
	g.mu.Unlock()
	if inForce == nil {
		return ""
	}
	return inForce.standing(key).modeNow(g.controls, now)
}

func (r *Redeemer) redeemOne(ctx context.Context, key string) {
	now := r.budgets.now()
	block := r.budgets.Block()
	if !r.mayRedeem(key, block, now) || r.lookedLately(now) {
		return
	}
	r.lastLook.Store(new(now))
	candidates := slices.DeleteFunc(r.candidates(block.AgentLimits.RedemptionsPerDay, now), func(login LoginLevels) bool {
		_, ok := r.access(login.AuthID)
		return !ok
	})
	if len(candidates) == 0 {
		return
	}
	readings, allOut := r.readEach(ctx, r.outOfQuota(now))
	if !allOut {
		return
	}
	for _, login := range candidates {
		reading := readings[login.Index]
		access, ok := r.access(login.AuthID)
		if !ok || !worthRedeeming(reading, block.Nitro.MinHoursToReset, r.budgets.now()) {
			continue
		}
		attempt, err := r.storeAttempt(ctx, key, login, reading)
		if err != nil {
			log.Warnf("key budgets: login %s wasn't redeemed: %v", login.Index, err)
			return
		}
		r.claim(ctx, access, login, reading, attempt)
		return
	}
}

func (r *Redeemer) readEach(ctx context.Context, logins []LoginLevels) (readings map[string]claudeReading, allOut bool) {
	readings = make(map[string]claudeReading, len(logins))
	for _, login := range logins {
		access, ok := r.deps.Login(login.AuthID)
		if !ok || access.Do == nil {
			log.Infof("key budgets: no free reset is redeemed, login %s is gone", login.Index)
			return nil, false
		}
		reading, err := r.claude.read(ctx, access, r.budgets.now())
		if err != nil {
			log.Infof("key budgets: no free reset is redeemed, the usage of login %s can't be read: %v", login.Index, err)
			return nil, false
		}
		now := r.budgets.now()
		if !withoutQuota(LoginLevels{Levels: reading.levels()}, now) {
			log.Infof("key budgets: no free reset is redeemed, login %s has quota again", login.Index)
			if week, known := levelOf(login, Window7d); known && reading.used <= week.Used-leastFall && now.Before(week.ResetsAt) {
				r.clearNow(ctx, login.AuthID, now)
				r.publish(login.Index, reading, now)
			}
			return nil, false
		}
		readings[login.Index] = reading
	}
	return readings, len(readings) > 0
}

func (r *Redeemer) mayRedeem(key string, block *config.KeyBudgetsConfig, now time.Time) bool {
	return block != nil && block.Enforce != config.KeyBudgetEnforceOff && block.AgentLimits.RedemptionsPerDay > 0 &&
		r.deps.Enforcing != nil && r.deps.Enforcing(redeemProvider, now) &&
		r.deps.ModeNow != nil && r.deps.ModeNow(key, now) == config.KeyBudgetModeNitro
}

func (r *Redeemer) lookedLately(now time.Time) bool {
	last := r.lastLook.Load()
	return last != nil && now.Sub(*last).Abs() < looksAgainAfter
}

func (r *Redeemer) access(authID string) (RedeemableLogin, bool) {
	if r.deps.Login == nil {
		return RedeemableLogin{}, false
	}
	access, ok := r.deps.Login(authID)
	access.Organization = strings.TrimSpace(access.Organization)
	return access, ok && access.Do != nil && organizationID.MatchString(access.Organization)
}

func (r *Redeemer) candidates(perDay int, now time.Time) []LoginLevels {
	logins := r.outOfQuota(now)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.loadLocked(now) != nil {
		return nil
	}
	if r.countLocked(now) >= perDay || r.waitsForItsEndLocked(logins) {
		return nil
	}
	logins = slices.DeleteFunc(logins, func(login LoginLevels) bool {
		week, _ := levelOf(login, Window7d)
		return week.Used < emptyFromPercent || !week.ResetsAt.After(now) || !login.FreeResetsKnown || login.FreeResets <= 0 ||
			r.triedTodayLocked(login.Index, now)
	})
	slices.SortStableFunc(logins, func(a, b LoginLevels) int {
		weekA, _ := levelOf(a, Window7d)
		weekB, _ := levelOf(b, Window7d)
		return weekB.ResetsAt.Compare(weekA.ResetsAt)
	})
	return logins
}

func worthRedeeming(reading claudeReading, minHours float64, now time.Time) bool {
	if reading.used < emptyFromPercent || !reading.resetsAt.After(now) || reading.grant == "" {
		return false
	}
	grantEnds := !reading.grantEndsAt.IsZero()
	if grantEnds && !reading.grantEndsAt.After(now) {
		return false
	}
	grantIsLostFirst := grantEnds && reading.grantEndsAt.Before(reading.resetsAt)
	return grantIsLostFirst || reading.resetsAt.Sub(now).Hours() > minHours
}

var (
	errRedeemedToday = errors.New("today's redemptions are used")
	errNoLongerDue   = errors.New("it isn't due any more")
)

func (r *Redeemer) storeAttempt(ctx context.Context, key string, login LoginLevels, reading claudeReading) (redemption, error) {
	now := r.budgets.now()
	block := r.budgets.Block()
	if !r.mayRedeem(key, block, now) || !r.budgets.loginEnabled(login) || len(r.outOfQuota(now)) == 0 ||
		!worthRedeeming(reading, block.Nitro.MinHoursToReset, now) {
		return redemption{}, errNoLongerDue
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.loadLocked(now); err != nil {
		return redemption{}, err
	}
	if r.countLocked(now) >= block.AgentLimits.RedemptionsPerDay {
		return redemption{}, errRedeemedToday
	}
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return redemption{}, err
	}
	attempt := redemption{
		ID: hex.EncodeToString(id), Day: dayOf(now, r.zone()).Format(time.DateOnly), At: now.UTC(),
		Key: key, Index: login.Index, Used: reading.used, ResetsAt: reading.resetsAt,
	}
	if err := r.saveLocked(ctx, append(slices.Clone(r.attempts), attempt), attempt.Day); err != nil {
		return redemption{}, err
	}
	r.attempts = append(r.attempts, attempt)
	return attempt, nil
}

func (r *Redeemer) claim(ctx context.Context, access RedeemableLogin, login LoginLevels, reading claudeReading, attempt redemption) {
	r.tell(attempt, login.Masked, RedeemedAttempted, attempt.At)
	log.Infof("key budgets: redeeming a free reset of login %s for key %s", login.Index, attempt.Key)
	end := r.claude.redeem(ctx, access, reading.grant, attempt.ID)
	if end == RedeemedFailed {
		r.finish(attempt, login.Masked, end)
		return
	}
	answered := r.budgets.now()
	after, err := r.claude.read(ctx, access, answered)
	fell := err == nil && after.used <= reading.used-leastFall && answered.Before(reading.resetsAt)
	if end == "" && fell {
		end = RedeemedWorked
	}
	if end != RedeemedWorked {
		return
	}
	r.finish(attempt, login.Masked, end)
	r.clearNow(ctx, login.AuthID, answered)
	if fell {
		r.publish(login.Index, after, answered)
	}
}

func (r *Redeemer) publish(index string, after claudeReading, at time.Time) {
	at = at.UTC()
	r.replaceLevels(func(last []LoginLevels) []LoginLevels {
		levels := slices.Clone(last)
		for i := range levels {
			if login := &levels[i]; login.Index == index {
				login.ReadAt, login.RefilledAt, login.Levels = at, at, after.levels()
				login.FreeResetsKnown, login.FreeResets, login.FreeUntil = false, 0, time.Time{}
			}
		}
		return levels
	})
}

func (r *Redeemer) SetLevels(levels []LoginLevels) {
	if r == nil {
		return
	}
	now := r.budgets.now()
	r.replaceLevels(func(last []LoginLevels) []LoginLevels { return newerOfEach(last, levels, now) })
	if len(levels) == 0 {
		return
	}
	r.inBackground("a refilled login wasn't cleared", r.follow)
}

func (r *Redeemer) replaceLevels(change func(last []LoginLevels) []LoginLevels) {
	r.publishing.Lock()
	defer r.publishing.Unlock()
	var last []LoginLevels
	if current := r.levels.Load(); current != nil {
		last = *current
	}
	levels := change(last)
	r.levels.Store(&levels)
	if r.deps.Publish != nil {
		r.deps.Publish(levels)
	}
}

func newerOfEach(last, polled []LoginLevels, now time.Time) []LoginLevels {
	levels := slices.Clone(polled)
	for i, login := range levels {
		known := slices.IndexFunc(last, func(earlier LoginLevels) bool { return earlier.Index == login.Index })
		if known >= 0 && !login.ReadAt.IsZero() && last[known].ReadAt.After(login.ReadAt) && !last[known].ReadAt.After(now) {
			levels[i] = last[known]
		}
	}
	return levels
}

func (r *Redeemer) follow(ctx context.Context) {
	r.following.Lock()
	defer r.following.Unlock()
	now := r.budgets.now()
	block := r.budgets.Block()
	if block == nil {
		return
	}
	levels := *r.levels.Load()
	enforced := block.Enforce != config.KeyBudgetEnforceOff
	if enforced {
		for _, login := range levels {
			r.clearOnce(ctx, login, now)
		}
	}
	r.settle(ctx, levels, enforced, now)
}

func (r *Redeemer) clearOnce(ctx context.Context, login LoginLevels, now time.Time) {
	if at, ok := r.clearedByLook[login.AuthID]; ok && login.ReadAt.After(at) {
		delete(r.clearedByLook, login.AuthID)
		if login.RefilledAt.After(at) {
			r.cleared[login.AuthID] = login.RefilledAt
		}
	}
	if login.RefilledAt.IsZero() || !login.RefilledAt.After(r.cleared[login.AuthID]) || now.Sub(login.RefilledAt).Abs() > refillIsNewsFor ||
		weekIsOut(login, now) || !r.budgets.loginEnabled(login) {
		return
	}
	r.clear(ctx, login.AuthID, login.RefilledAt)
	r.cleared[login.AuthID] = login.RefilledAt
}

func (r *Redeemer) clearAfter(ctx context.Context, attempt redemption, login LoginLevels, now time.Time) {
	alreadyCleared := !r.cleared[login.AuthID].Before(attempt.At.Truncate(time.Second))
	if alreadyCleared || weekIsOut(login, now) || !r.budgets.loginEnabled(login) {
		return
	}
	r.clear(ctx, login.AuthID, login.ReadAt)
	r.cleared[login.AuthID] = login.ReadAt
}

func weekIsOut(login LoginLevels, now time.Time) bool {
	week, _ := levelOf(login, Window7d)
	return week.Used >= emptyFromPercent && week.ResetsAt.After(now)
}

func (r *Redeemer) clearNow(ctx context.Context, authID string, at time.Time) {
	r.following.Lock()
	defer r.following.Unlock()
	if block := r.budgets.Block(); block == nil || block.Enforce == config.KeyBudgetEnforceOff {
		return
	}
	r.clear(ctx, authID, at)
	r.cleared[authID], r.clearedByLook[authID] = at, at
}

func (r *Redeemer) clear(ctx context.Context, authID string, before time.Time) {
	if r.deps.Refilled == nil {
		return
	}
	if err := r.deps.Refilled(ctx, authID, before); err != nil {
		log.Warn("key budgets: that a refilled login's cooldown is over wasn't written, a restart may bring it back")
	}
}

func (r *Redeemer) settle(ctx context.Context, levels []LoginLevels, enforced bool, now time.Time) {
	open := r.openAttempts(now)
	if r.looking.Load() {
		return
	}
	for _, attempt := range open {
		place := slices.IndexFunc(levels, func(login LoginLevels) bool { return login.Index == attempt.Index })
		login := LoginLevels{Index: attempt.Index}
		if place >= 0 {
			login = levels[place]
		}
		end := attempt.endBy(login, now)
		if end == RedeemedWorked && enforced {
			r.clearAfter(ctx, attempt, login, now)
		}
		if end != "" {
			r.finish(attempt, login.Masked, end)
		}
	}
}

func (r *Redeemer) openAttempts(now time.Time) []redemption {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.loadLocked(now) != nil {
		return nil
	}
	return slices.DeleteFunc(slices.Clone(r.attempts), func(attempt redemption) bool { return attempt.End != "" })
}

func (a redemption) endBy(login LoginLevels, now time.Time) string {
	week, known := levelOf(login, Window7d)
	readAfter := known && login.ReadAt.After(a.At)
	ownResetCameFirst := !login.ReadAt.Before(a.ResetsAt)
	switch {
	case !login.RefilledAt.Before(a.At.Truncate(time.Second)) && login.RefilledAt.Before(a.ResetsAt):
		return RedeemedWorked
	case readAfter && ownResetCameFirst:
		return RedeemedUnknown
	case readAfter && week.Used <= a.Used-leastFall:
		return RedeemedWorked
	case readAfter && login.ReadAt.Sub(a.At) >= pollShowsTheEnd:
		return RedeemedFailed
	case now.Sub(a.At) >= noPollShowsTheEnd:
		return RedeemedUnknown
	}
	return ""
}

func (r *Redeemer) finish(attempt redemption, masked, end string) {
	if !r.endAttempt(attempt, end) {
		return
	}
	log.Infof("key budgets: redeeming a free reset of login %s: %s", attempt.Index, end)
	r.tell(attempt, masked, RedeemedAttempted, attempt.At)
	r.tell(attempt, masked, end, r.budgets.now())
}

func (r *Redeemer) endAttempt(attempt redemption, end string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	place := slices.IndexFunc(r.attempts, func(known redemption) bool { return known.ID == attempt.ID })
	if place < 0 || r.attempts[place].End != "" {
		return false
	}
	attempts := slices.Clone(r.attempts)
	attempts[place].End = end
	if err := r.saveLocked(context.WithoutCancel(r.ctx), attempts, attempt.Day); err != nil {
		log.Warnf("key budgets: how a redemption ended wasn't written, the next poll tries again: %v", err)
		return false
	}
	r.attempts = attempts
	return true
}

func (r *Redeemer) tell(attempt redemption, masked, reason string, at time.Time) {
	stage := "end"
	if reason == RedeemedAttempted {
		stage = reason
	}
	r.budgets.Neighbours().Feed.Add(Event{
		ID: "redemption-" + attempt.ID + "-" + stage, At: at.UTC(), Kind: EventRedemption, Provider: redeemProvider,
		Key: attempt.Key, Reason: reason,
		Detail: map[string]any{"login": masked, "index": attempt.Index, "attempt": attempt.ID},
	})
}

func (r *Redeemer) Redemptions(now time.Time) (used int, known bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.loadLocked(now) != nil {
		return 0, false
	}
	return r.countLocked(now), true
}

func (r *Redeemer) countLocked(now time.Time) int {
	today, count := dayOf(now, r.zone()), 0
	for _, attempt := range r.attempts {
		if !attempt.At.Before(today) {
			count++
		}
	}
	return count
}

func (r *Redeemer) triedTodayLocked(index string, now time.Time) bool {
	today := dayOf(now, r.zone())
	return slices.ContainsFunc(r.attempts, func(attempt redemption) bool {
		return attempt.Index == index && !attempt.At.Before(today)
	})
}

func (r *Redeemer) waitsForItsEndLocked(logins []LoginLevels) bool {
	return slices.ContainsFunc(r.attempts, func(attempt redemption) bool {
		if attempt.End == "" {
			return true
		}
		return attempt.End == RedeemedWorked && slices.ContainsFunc(logins, func(login LoginLevels) bool {
			return login.Index == attempt.Index && !login.ReadAt.After(attempt.At)
		})
	})
}

func (r *Redeemer) zone() *time.Location {
	if current := r.budgets.state.Load(); current != nil {
		return current.zone
	}
	return time.UTC
}

type loadedRedemptions struct {
	attempts []redemption
	err      error
}

var (
	errStoreSilent = errors.New("the store doesn't answer")
	errStoreBroke  = errors.New("the store broke down")
	errStoreNewer  = errors.New("another version wrote them")
)

func (r *Redeemer) loadLocked(now time.Time) error {
	if r.loaded {
		return nil
	}
	err := r.readLocked(now)
	switch {
	case err != nil && !r.saidLost:
		log.Warnf("key budgets: earlier redemptions can't be read, so no free reset is redeemed: %v", err)
	case err == nil && r.saidLost:
		log.Info("key budgets: earlier redemptions can be read again")
	}
	r.saidLost = err != nil
	return err
}

func (r *Redeemer) readLocked(now time.Time) error {
	var read loadedRedemptions
	if r.loading == nil {
		r.loading = make(chan loadedRedemptions, 1)
		go loadRedemptions(r.budgets.Neighbours().Store, dayOf(now, r.zone()), r.loading)
		limit := time.NewTimer(r.patience)
		defer limit.Stop()
		select {
		case read = <-r.loading:
		case <-limit.C:
			return errStoreSilent
		}
	} else {
		select {
		case read = <-r.loading:
		default:
			return errStoreSilent
		}
	}
	r.loading = nil
	if read.err != nil {
		return read.err
	}
	r.attempts, r.loaded = read.attempts, true
	return nil
}

func loadRedemptions(store Store, today time.Time, answer chan<- loadedRedemptions) {
	read := loadedRedemptions{err: errStoreBroke}
	defer func() {
		_ = recover()
		answer <- read
	}()
	var attempts []redemption
	for days := -attemptsReadBefore; days <= attemptsReadAfter; days++ {
		var saved savedRedemptions
		found, err := store.Load(redeemKey(today.AddDate(0, 0, days).Format(time.DateOnly)), &saved)
		if err == nil && found && saved.V != recordsVersion {
			err = errStoreNewer
		}
		if err != nil {
			read.err = err
			return
		}
		attempts = append(attempts, saved.Attempts...)
	}
	read = loadedRedemptions{attempts: attempts}
}

func redeemKey(day string) string { return "redeem:" + day }

func (r *Redeemer) saveLocked(ctx context.Context, attempts []redemption, day string) error {
	ctx, cancel := context.WithTimeout(ctx, savingTimeout)
	defer cancel()
	saved := savedRedemptions{V: recordsVersion}
	for _, attempt := range attempts {
		if attempt.Day == day {
			saved.Attempts = append(saved.Attempts, attempt)
		}
	}
	return r.budgets.Neighbours().Store.SaveNow(ctx, redeemKey(day), saved, attemptsKeptFor)
}

func (r *Redeemer) Describe(status *Status, now time.Time) {
	levels := r.levels.Load()
	if levels == nil {
		return
	}
	blocked := map[string]string{}
	for _, login := range *levels {
		if providerName(login.Provider) != redeemProvider {
			continue
		}
		if r.budgets.loginEnabled(login) && unread(login, now) {
			blocked[login.Index] = RedeemBlockedUnread
		} else if _, ok := r.access(login.AuthID); !ok {
			blocked[login.Index] = RedeemBlockedNoOrganization
		}
	}
	for i := range status.Providers {
		logins := status.Providers[i].Logins
		for j := range logins {
			if why, ok := blocked[logins[j].Index]; ok {
				logins[j].RedeemBlocked = &why
			}
		}
	}
}

func (r *Redeemer) inBackground(lost string, work func(context.Context)) bool {
	r.life.Lock()
	defer r.life.Unlock()
	if r.ended {
		return false
	}
	r.tasks.Go(func() {
		defer r.budgets.recovered(lost)
		work(r.ctx)
	})
	return true
}

func (r *Redeemer) Finish(ctx context.Context) error {
	r.life.Lock()
	r.ended = true
	r.life.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.tasks.Wait()
	}()
	grace := time.NewTimer(finishingGrace)
	defer grace.Stop()
	defer r.stop()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-grace.C:
	}
	r.stop()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
