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

type refusalPath int

const (
	otherPath refusalPath = iota
	messagesPath
	codexPath
)

func refusalPathOf(r *http.Request) refusalPath {
	if r == nil || r.URL == nil {
		return otherPath
	}
	switch path := r.URL.Path; {
	case strings.Contains(path, "/v1/messages"):
		return messagesPath
	case strings.Contains(path, "/responses"), strings.Contains(path, "/backend-api/codex"):
		return codexPath
	}
	return otherPath
}

type refusalAnswer struct {
	status  int
	headers map[string]string
	body    []byte
}

type gatewayRefusal interface {
	error
	answer(path refusalPath, now time.Time) refusalAnswer
	websocketFrame(now time.Time) []byte
}

func WriteGatewayRefusal(w http.ResponseWriter, r *http.Request, err error) (body []byte, written bool) {
	path := refusalPathOf(r)
	refusal, ok := refusalOn(path, err)
	if !ok {
		return nil, false
	}
	answer := refusal.answer(path, time.Now())
	if _, ofAChildKey := refusal.(*ChildKeyDenied); ofAChildKey {
		noteChildKeyRefused(w, answer.status)
	}
	header := w.Header()
	header.Set("Content-Type", "application/json")
	header.Set("X-Should-Retry", "false")
	for name, value := range answer.headers {
		header.Set(name, value)
	}
	w.WriteHeader(answer.status)
	_, _ = w.Write(answer.body)
	return answer.body, true
}

func refusalOn(path refusalPath, err error) (gatewayRefusal, bool) {
	if refusal, ok := errors.AsType[gatewayRefusal](err); ok {
		return refusal, true
	}
	if noLogin, ok := errors.AsType[*NoLogin](err); ok && noLogin.usedUp && noLogin.toldWhen && path == codexPath {
		return &usedUpOnCodex{noLogin}, true
	}
	return nil, false
}

func GatewayRefusalFrame(err error) (frame []byte, refused bool) {
	if refusal, ok := refusalOn(codexPath, err); ok {
		return refusal.websocketFrame(time.Now()), true
	}
	return nil, false
}

func (d *BudgetDenied) answer(path refusalPath, now time.Time) refusalAnswer {
	body := budgetRefusalBody{Error: d.refusal(errorTypeRateLimit, now)}
	switch path {
	case messagesPath:
		body.Type = "error"
	case codexPath:
		body.Error = d.codexRefusal(now)
	}
	return refusalAnswer{status: http.StatusTooManyRequests, headers: d.retryAfter(now), body: mustMarshal(body)}
}

func (d *BudgetDenied) websocketFrame(now time.Time) []byte {
	return mustMarshal(budgetRefusalFrame{
		Type: "error", Status: http.StatusTooManyRequests, Error: d.codexRefusal(now), Headers: d.retryAfter(now),
	})
}

func (d *BudgetDenied) retryAfter(now time.Time) map[string]string {
	return retryAfterHeader(d.retrySeconds(now))
}

func retryAfterHeader(seconds int64) map[string]string {
	return map[string]string{"Retry-After": strconv.FormatInt(seconds, 10)}
}

func mustMarshal(value any) []byte {
	body, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return body
}

func (d *BudgetDenied) retrySeconds(now time.Time) int64 {
	return retrySecondsUntil(d.RetryAt, now)
}

func retrySecondsUntil(opens, now time.Time) int64 {
	wait := opens.Sub(now)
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
