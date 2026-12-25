package keybudget

import (
	"time"

	log "github.com/sirupsen/logrus"
)

type steadyControls struct{ asked Controls }

func answerOr[T any](whenItPanics T, ask func() T) (answer T) {
	defer func() {
		if panicked := recover(); panicked != nil {
			log.WithField("panic", panicWithoutItsValue(panicked)).Error("key budgets: the changes can't be read, so the config file's modes count")
			answer = whenItPanics
		}
	}()
	return ask()
}

func (c steadyControls) Mode(key string, now time.Time) string {
	const asTheFileSays = ""
	return answerOr(asTheFileSays, func() string { return c.asked.Mode(key, now) })
}

func (c steadyControls) LimitsOn(now time.Time) bool {
	return answerOr(false, func() bool { return c.asked.LimitsOn(now) })
}

func (c steadyControls) ExtraUSD(now time.Time) float64 {
	return answerOr(0, func() float64 { return c.asked.ExtraUSD(now) })
}

func (c steadyControls) Spare(provider string, now time.Time) bool {
	return answerOr(false, func() bool { return c.asked.Spare(provider, now) })
}

func (c steadyControls) Overspent(key, provider string, usd float64, now time.Time) {
	answerOr(false, func() bool {
		c.asked.Overspent(key, provider, usd, now)
		return true
	})
}
