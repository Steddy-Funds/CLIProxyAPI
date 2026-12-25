package auth

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
)

const (
	budgetRefusalCode      = "gateway_key_budget"
	leastBudgetRetrySecond = 61

	errorTypeCodexStopsRetryingOn = "usage_limit_reached"
	errorTypeRateLimit            = "rate_limit_error"
)

type budgetRefusal struct {
	Type            string `json:"type"`
	Code            string `json:"code"`
	Message         string `json:"message"`
	Key             string `json:"key"`
	Reason          string `json:"reason"`
	RetryAt         string `json:"retry_at"`
	ResetsAt        int64  `json:"resets_at,omitempty"`
	ResetsInSeconds int64  `json:"resets_in_seconds,omitempty"`
}

type budgetRefusalBody struct {
	Type  string        `json:"type,omitempty"`
	Error budgetRefusal `json:"error"`
}

type budgetRefusalFrame struct {
	Type    string            `json:"type"`
	Status  int               `json:"status"`
	Error   budgetRefusal     `json:"error"`
	Headers map[string]string `json:"headers"`
}

func WriteBudgetDenied(w http.ResponseWriter, r *http.Request, err error) (body []byte, written bool) {
	denied, ok := errors.AsType[*BudgetDenied](err)
	if !ok {
		return nil, false
	}
	path := ""
	if r != nil && r.URL != nil {
		path = r.URL.Path
	}
	now := time.Now()
	body = denied.body(path, now)
	header := w.Header()
	header.Set("Content-Type", "application/json")
	header.Set("Retry-After", strconv.FormatInt(denied.retrySeconds(now), 10))
	header.Set("X-Should-Retry", "false")
	w.WriteHeader(http.StatusTooManyRequests)
	_, _ = w.Write(body)
	return body, true
}

func BudgetDeniedWebsocketFrame(err error) (frame []byte, denied bool) {
	if d, ok := errors.AsType[*BudgetDenied](err); ok {
		return d.websocketFrame(time.Now()), true
	}
	return nil, false
}

func (d *BudgetDenied) body(path string, now time.Time) []byte {
	switch {
	case strings.Contains(path, "/v1/messages"):
		return mustMarshal(budgetRefusalBody{Type: "error", Error: d.refusal(errorTypeRateLimit, now)})
	case strings.Contains(path, "/responses"), strings.Contains(path, "/backend-api/codex"):
		return mustMarshal(budgetRefusalBody{Error: d.codexRefusal(now)})
	}
	return mustMarshal(budgetRefusalBody{Error: d.refusal(errorTypeRateLimit, now)})
}

func (d *BudgetDenied) websocketFrame(now time.Time) []byte {
	return mustMarshal(budgetRefusalFrame{
		Type: "error", Status: http.StatusTooManyRequests, Error: d.codexRefusal(now),
		Headers: map[string]string{"Retry-After": strconv.FormatInt(d.retrySeconds(now), 10)},
	})
}

func mustMarshal(value any) []byte {
	body, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return body
}

func (d *BudgetDenied) retrySeconds(now time.Time) int64 {
	wait := d.RetryAt.Sub(now)
	return max(leastBudgetRetrySecond, int64((wait+time.Second-1)/time.Second))
}

func (d *BudgetDenied) refusal(errorType string, now time.Time) budgetRefusal {
	wait := time.Duration(d.retrySeconds(now)) * time.Second
	opens := now.Add(wait).UTC()
	return budgetRefusal{
		Type: errorType, Code: budgetRefusalCode, Key: d.Key, Reason: d.Reason,
		RetryAt: opens.Format(time.RFC3339),
		Message: fmt.Sprintf("Gateway budget: %s. Opens %s. This is not your thread's own budget. (reset after %s)",
			d.why(), openingMinute(opens, now), wait),
	}
}

func (d *BudgetDenied) codexRefusal(now time.Time) budgetRefusal {
	refusal := d.refusal(errorTypeCodexStopsRetryingOn, now)
	refusal.ResetsInSeconds = d.retrySeconds(now)
	refusal.ResetsAt = now.Unix() + refusal.ResetsInSeconds
	return refusal
}

func (d *BudgetDenied) why() string {
	switch d.Reason {
	case BudgetReasonPace:
		return fmt.Sprintf("key %s has used its pace", d.Key)
	case BudgetReasonHold:
		return fmt.Sprintf("what is left is held for other keys, not for key %s", d.Key)
	case BudgetReasonSpare:
		return fmt.Sprintf("there is no spare usage for key %s now", d.Key)
	}
	return fmt.Sprintf("key %s is refused (%s)", d.Key, d.Reason)
}

func openingMinute(opens, now time.Time) string {
	opens = opens.Add(time.Minute - 1).Truncate(time.Minute).UTC()
	if opens.Format(time.DateOnly) == now.UTC().Format(time.DateOnly) {
		return opens.Format("15:04Z")
	}
	return opens.Format("2 Jan 15:04Z")
}
