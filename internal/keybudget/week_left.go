package keybudget

import (
	"math"
	"time"
)

const showsOnlyGeminiLevels = "antigravity"

type WeekLeft struct {
	LeftPercent *float64   `json:"left_percent"`
	Logins      int        `json:"logins"`
	Read        int        `json:"read"`
	NextResetAt *time.Time `json:"next_reset_at"`
	UsedUpUntil *time.Time `json:"used_up_until"`
}

func (b *Budgets) weekLeft(provider string, readings []LoginLevels, now time.Time) WeekLeft {
	var week WeekLeft
	var left float64
	var nextReset, firstRoom time.Time
	everyRoomIsKnown := true
	for _, login := range readings {
		if login.Provider != provider || !b.canServe(login) {
			continue
		}
		week.Logins++
		level, read := login.weekThatHolds(now)
		if !read {
			continue
		}
		week.Read++
		left += 100 - min(100, max(0, level.Used))
		nextReset = earliest(nextReset, level.ResetsAt)
		roomAt, known := login.roomAt(now)
		everyRoomIsKnown = everyRoomIsKnown && known
		firstRoom = earliest(firstRoom, roomAt)
	}
	if week.Read == 0 {
		return week
	}
	mean := math.Round(left/float64(week.Read)*10) / 10
	week.LeftPercent, week.NextResetAt = &mean, At(nextReset)
	if week.Read == week.Logins && everyRoomIsKnown && firstRoom.After(now) {
		week.UsedUpUntil = At(firstRoom)
	}
	return week
}

func (b *Budgets) canServe(login LoginLevels) bool {
	if !b.loginEnabled(login) {
		return false
	}
	if b.deps.SignInNeededSince != nil {
		if _, needed := b.deps.SignInNeededSince(login.AuthID); needed {
			return false
		}
	}
	if b.deps.HeldByProvider != nil {
		if _, _, held := b.deps.HeldByProvider(login.AuthID); held {
			return false
		}
	}
	return true
}

func (l LoginLevels) shownLevels() []Level {
	if l.Provider == showsOnlyGeminiLevels {
		return l.GeminiLevels
	}
	return l.Levels
}

func (l LoginLevels) weekThatHolds(now time.Time) (Level, bool) {
	if now.Sub(l.ReadAt) > levelsStaleAfter {
		return Level{}, false
	}
	for _, level := range l.shownLevels() {
		if level.Window == Window7d {
			return level, !level.hasReset(now)
		}
	}
	return Level{}, false
}

func (l LoginLevels) roomAt(now time.Time) (at time.Time, known bool) {
	at = now
	for _, level := range l.shownLevels() {
		if level.Window != Window5h && level.Window != Window7d || level.Used < 100 || level.hasReset(now) {
			continue
		}
		if level.ResetsAt.IsZero() {
			return time.Time{}, false
		}
		if level.ResetsAt.After(at) {
			at = level.ResetsAt
		}
	}
	return at, true
}

func (l Level) hasReset(now time.Time) bool {
	return !l.ResetsAt.IsZero() && !l.ResetsAt.After(now)
}

func earliest(a, b time.Time) time.Time {
	if a.IsZero() || !b.IsZero() && b.Before(a) {
		return b
	}
	return a
}
