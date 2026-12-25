package keybudget

import "time"

const (
	potLowHours, potFineHours = 2, 6
	potOpensHours             = 1
	potOpensShareOfTimeLeft   = 1.0 / 12
	minPaceTime               = time.Minute
)

type evenPace struct {
	usdPerHour float64
	capUSD     float64
	opensUSD   float64
}

func evenPaceOf(logins []loginBook, burstHours float64, now time.Time) evenPace {
	var total evenPace
	for _, login := range logins {
		w := login.week
		if !w.known {
			continue
		}
		free := (max(0, w.left-w.heldAll()-login.cushion) + 100*float64(login.freeResets)) * w.evenRate(now)
		untilReset := hours(max(minPaceTime, w.resetsAt.Sub(now)))
		perHour := free / untilReset
		total.usdPerHour += perHour
		total.capUSD += min(perHour*burstHours, free)
		total.opensUSD += perHour * min(potOpensHours, untilReset*potOpensShareOfTimeLeft)
	}
	total.opensUSD = min(total.opensUSD, total.capUSD)
	return total
}

type pot struct {
	V        int                `json:"v"`
	USD      float64            `json:"usd"`
	At       time.Time          `json:"at"`
	Closed   bool               `json:"closed"`
	LowSince time.Time          `json:"low_since"`
	Base     time.Time          `json:"base"`
	Seen     map[string]float64 `json:"seen"`

	paid float64
}

const potVersion = 1

func (p *pot) fill(pace evenPace, now time.Time) {
	if elapsed := now.Sub(p.At); elapsed > 0 {
		p.USD += pace.usdPerHour * hours(elapsed)
		p.At = now
	}
	p.USD = min(p.USD, pace.capUSD)
}

func (p *pot) pay(usd float64) (beyond float64) {
	paid := min(usd, p.USD)
	p.USD -= paid
	p.paid += paid
	return usd - paid
}

func (p *pot) goOnFrom(saved *pot, pace evenPace, now time.Time) {
	p.fill(pace, now)
	filled := pace.usdPerHour * hours(max(0, now.Sub(saved.At)))
	p.USD = min(p.USD, max(0, saved.USD+filled-p.paid))
	p.Closed = p.Closed || saved.Closed
	if !saved.LowSince.IsZero() {
		p.LowSince = saved.LowSince
	}
}

func (p *pot) settle(pace evenPace, now time.Time) {
	if p.USD <= 0 {
		p.Closed = true
	} else if p.USD >= pace.opensUSD {
		p.Closed = false
	}
	switch {
	case p.USD < pace.usdPerHour*potLowHours && p.USD < pace.capUSD:
		if p.LowSince.IsZero() {
			p.LowSince = now
		}
	case p.USD > pace.usdPerHour*potFineHours || p.USD >= pace.capUSD:
		p.LowSince = time.Time{}
	}
}

func (p *pot) opensAt(left float64, pace evenPace, now time.Time) time.Time {
	if !p.Closed || pace.usdPerHour <= 0 {
		return time.Time{}
	}
	return now.Add(wait(pace.opensUSD-left, pace.usdPerHour))
}

func wait(usd, perHour float64) time.Duration {
	if usd <= 0 {
		return 0
	}
	if perHour <= 0 || usd/perHour > hours(week) {
		return week
	}
	return time.Duration(usd / perHour * float64(time.Hour))
}
