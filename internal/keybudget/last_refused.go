package keybudget

import (
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const (
	lastRefusedFor    = time.Hour
	mostLastRefused   = 50
	longestAskedModel = 128
)

type lastRefusals struct {
	mu    sync.Mutex
	byKey map[string][]LastRefused
}

func (l *lastRefusals) add(key, askedModel string, denied *auth.BudgetDenied, now time.Time) {
	latest := LastRefused{
		Provider: denied.Provider, Model: printable(askedModel, longestAskedModel), Reason: denied.Reason,
		At: now, RetryAt: denied.RetryAt,
	}
	if latest.Model == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	others := slices.DeleteFunc(l.byKey[key], func(earlier LastRefused) bool {
		same := earlier.Provider == latest.Provider && earlier.Model == latest.Model
		if same && earlier.At.After(latest.At) {
			latest = earlier
		}
		return same || earlier.isOver(now)
	})
	place := slices.IndexFunc(others, func(other LastRefused) bool { return !other.At.After(latest.At) })
	if place < 0 {
		place = len(others)
	}
	newestFirst := slices.Insert(others, place, latest)
	if l.byKey == nil {
		l.byKey = map[string][]LastRefused{}
	}
	l.byKey[key] = newestFirst[:min(len(newestFirst), mostLastRefused)]
}

func (l *lastRefusals) of(key string, now time.Time) []LastRefused {
	l.mu.Lock()
	defer l.mu.Unlock()
	shown := make([]LastRefused, 0, len(l.byKey[key]))
	for _, refusal := range l.byKey[key] {
		if !refusal.isOver(now) {
			refusal.At, refusal.RetryAt = *At(refusal.At), *At(refusal.RetryAt)
			shown = append(shown, refusal)
		}
	}
	return shown
}

func (r LastRefused) isOver(now time.Time) bool { return now.Sub(r.At) >= lastRefusedFor }

func printable(text string, longest int) string {
	var kept strings.Builder
	length := 0
	for _, char := range text {
		if length == longest {
			break
		}
		if unicode.IsPrint(char) {
			kept.WriteRune(char)
			length++
		}
	}
	return strings.TrimSpace(kept.String())
}
