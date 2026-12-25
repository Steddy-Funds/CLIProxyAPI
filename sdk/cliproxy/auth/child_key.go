package auth

import (
	"fmt"
	"net/http"
	"time"
)

const (
	childKeySpentCode      = "child_key_spent"
	childKeyEndedCode      = "child_key_ended"
	childKeyUnknownCode    = "child_key_unknown"
	childKeyNotAllowedCode = "child_key_not_allowed"

	errorTypeAuthentication = "authentication_error"
	errorTypePermission     = "permission_error"

	headerCodexShowsWithAUsedUpLimit = "X-Codex-Promo-Message"
)

type ChildKeyDenied struct {
	code, message string
	status        int
}

func NewChildKeySpent(usedUSD, capUSD float64, runningCallsMayUseTheRest bool) *ChildKeyDenied {
	message := fmt.Sprintf("Thread budget: this thread is stopped after $%.2f. It goes on when its budget is raised or its due date is moved.", usedUSD)
	if runningCallsMayUseTheRest {
		message = fmt.Sprintf("Thread budget: this thread has used $%.2f of its $%.2f, and its running calls may use the rest. It goes on when they are done, or when its budget is raised", usedUSD, capUSD)
	}
	return &ChildKeyDenied{code: childKeySpentCode, message: message, status: http.StatusTooManyRequests}
}

func NewChildKeyEnded() *ChildKeyDenied {
	return &ChildKeyDenied{code: childKeyEndedCode, message: "Thread key: this thread's key has ended", status: http.StatusUnauthorized}
}

func NewChildKeyUnknown() *ChildKeyDenied {
	return &ChildKeyDenied{code: childKeyUnknownCode, message: "Thread key: the gateway doesn't know this thread's key", status: http.StatusUnauthorized}
}

func NewChildKeyNotAllowed() *ChildKeyDenied {
	return &ChildKeyDenied{code: childKeyNotAllowedCode, message: "Thread key: a thread's key can't be used for this", status: http.StatusForbidden}
}

func (d *ChildKeyDenied) Error() string       { return d.message }
func (d *ChildKeyDenied) ErrorCode() string   { return d.code }
func (d *ChildKeyDenied) StatusCode() int     { return d.status }
func (d *ChildKeyDenied) IsRequestStop() bool { return true }

type childKeyRefusalNoter interface{ NoteChildKeyRefused(status int) }

func noteChildKeyRefused(w http.ResponseWriter, status int) {
	for {
		if noter, ok := w.(childKeyRefusalNoter); ok {
			noter.NoteChildKeyRefused(status)
			return
		}
		wrapper, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return
		}
		w = wrapper.Unwrap()
	}
}

type childRefusal struct {
	Type    string `json:"type"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

type childRefusalBody struct {
	Type  string       `json:"type,omitempty"`
	Error childRefusal `json:"error"`
}

type childRefusalFrame struct {
	Type    string            `json:"type"`
	Status  int               `json:"status"`
	Error   childRefusal      `json:"error"`
	Headers map[string]string `json:"headers"`
}

func (d *ChildKeyDenied) answer(path refusalPath, _ time.Time) refusalAnswer {
	body := childRefusalBody{Error: d.refusalOn(path)}
	if path == messagesPath {
		body.Type = "error"
	}
	return refusalAnswer{status: d.status, headers: d.headersOn(path), body: mustMarshal(body)}
}

func (d *ChildKeyDenied) websocketFrame(time.Time) []byte {
	return mustMarshal(childRefusalFrame{Type: "error", Status: d.status, Error: d.refusalOn(codexPath), Headers: d.headersOn(codexPath)})
}

func (d *ChildKeyDenied) refusalOn(path refusalPath) childRefusal {
	return childRefusal{Type: d.errorTypeOn(path), Code: d.code, Message: d.message}
}

func (d *ChildKeyDenied) errorTypeOn(path refusalPath) string {
	switch {
	case d.spent() && path == codexPath:
		return errorTypeCodexStopsRetryingOn
	case d.spent():
		return errorTypeRateLimit
	case d.status == http.StatusForbidden:
		return errorTypePermission
	}
	return errorTypeAuthentication
}

func (d *ChildKeyDenied) headersOn(path refusalPath) map[string]string {
	if !d.spent() {
		return map[string]string{}
	}
	headers := retryAfterHeader(leastBudgetRetrySecond)
	if path == codexPath {
		headers[headerCodexShowsWithAUsedUpLimit] = d.message
	}
	return headers
}

func (d *ChildKeyDenied) spent() bool { return d.code == childKeySpentCode }
