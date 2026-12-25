package auth

import (
	"fmt"
	"net/http"
	"time"
)

type usedUpOnCodex struct{ *NoLogin }

type usedUpError struct {
	Type            string `json:"type"`
	Code            string `json:"code"`
	Message         string `json:"message"`
	RetryAt         string `json:"retry_at"`
	ResetsAt        int64  `json:"resets_at"`
	ResetsInSeconds int64  `json:"resets_in_seconds"`
}

type usedUpBody struct {
	Type    string            `json:"type,omitempty"`
	Status  int               `json:"status,omitempty"`
	Error   usedUpError       `json:"error"`
	Headers map[string]string `json:"headers,omitempty"`
}

func (u *usedUpOnCodex) answer(_ refusalPath, now time.Time) refusalAnswer {
	return refusalAnswer{
		status: http.StatusTooManyRequests, headers: u.retryAfter(now), body: mustMarshal(usedUpBody{Error: u.usedUpError(now)}),
	}
}

func (u *usedUpOnCodex) websocketFrame(now time.Time) []byte {
	return mustMarshal(usedUpBody{
		Type: "error", Status: http.StatusTooManyRequests, Error: u.usedUpError(now), Headers: u.retryAfter(now),
	})
}

func (u *usedUpOnCodex) retryAfter(now time.Time) map[string]string {
	return retryAfterHeader(retrySecondsUntil(u.opens, now))
}

func (u *usedUpOnCodex) usedUpError(now time.Time) usedUpError {
	seconds := retrySecondsUntil(u.opens, now)
	wait := time.Duration(seconds) * time.Second
	opens := now.Add(wait).UTC()
	return usedUpError{
		Type: errorTypeCodexStopsRetryingOn, Code: errorTypeCodexStopsRetryingOn,
		RetryAt: opens.Format(time.RFC3339), ResetsAt: now.Unix() + seconds, ResetsInSeconds: seconds,
		Message: fmt.Sprintf("Gateway: every %s login has used up its limit. Opens %s. (reset after %s)",
			providerNames(u.providers), opens.Format("2006-01-02 15:04Z"), wait),
	}
}
