package budgets

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/keybudget"
)

const (
	maxChangeBytes = 64 << 10

	defaultForecastHours = 9
	maxForecastHours     = 7 * 24
	defaultEvents        = 100
	maxEvents            = 500
)

var changeStatus = map[string]int{
	keybudget.CodeBadRequest:           http.StatusBadRequest,
	keybudget.CodeNotManager:           http.StatusForbidden,
	keybudget.CodeNotChangeable:        http.StatusForbidden,
	keybudget.CodeIDReused:             http.StatusConflict,
	keybudget.CodeTooLong:              http.StatusUnprocessableEntity,
	keybudget.CodeOverDailyUSD:         http.StatusUnprocessableEntity,
	keybudget.CodeOverDailyRedemptions: http.StatusUnprocessableEntity,
	keybudget.CodeModeNotAllowed:       http.StatusUnprocessableEntity,
	keybudget.CodeNotReady:             http.StatusServiceUnavailable,
}

type Changes struct {
	Control *keybudget.Control
	Feed    *keybudget.EventFeed
	Key     func(*gin.Context) string
	Now     func() time.Time
}

func NewChanges(control *keybudget.Control, feed *keybudget.EventFeed) *Changes {
	if control == nil {
		control = keybudget.NewControl(keybudget.Neighbours{}, keybudget.ControlDeps{})
	}
	if feed == nil {
		feed = keybudget.NewEventFeed(nil, time.Now)
	}
	return &Changes{Control: control, Feed: feed, Key: callerOf, Now: time.Now}
}

func (h *Changes) Routes(authenticated gin.IRoutes) {
	authenticated.POST("/budgets/changes", neverCached, h.Make)
	authenticated.GET("/budgets/events", neverCached, h.Events)
	authenticated.GET("/budgets/forecast", neverCached, h.Forecast)
}

func neverCached(c *gin.Context) { c.Header("Cache-Control", "no-store") }

func (h *Changes) Make(c *gin.Context) {
	request, wrong := readChange(c)
	if wrong != "" {
		fail(c, h.Control.Malformed(h.Key(c), request.Thread, wrong))
		return
	}
	change, refusal := h.Control.Change(c.Request.Context(), h.Key(c), request, h.Now)
	if refusal != nil {
		fail(c, refusal)
		return
	}
	c.JSON(http.StatusOK, keybudget.ChangeAnswer{Version: keybudget.StatusVersion, Change: change})
}

func readChange(c *gin.Context) (request keybudget.ChangeRequest, wrong string) {
	body, errBody := io.ReadAll(io.LimitReader(c.Request.Body, maxChangeBytes+1))
	if errBody != nil {
		return request, "The body could not be read."
	}
	if len(body) > maxChangeBytes {
		return request, "The body is too large."
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&request) != nil {
		return request, "The body must be a JSON object with the fields of one change and no others."
	}
	if _, errMore := decoder.Token(); !errors.Is(errMore, io.EOF) {
		return request, "The body must be one JSON object."
	}
	return request, ""
}

func (h *Changes) Events(c *gin.Context) {
	if h.disabled(c) {
		return
	}
	limit, ok := number(c, "limit", defaultEvents, maxEvents)
	if !ok {
		return
	}
	key := h.Key(c)
	caller := keybudget.Caller{Key: key, Role: h.Control.Role(key)}
	page, errPage := h.Feed.Page(c.Query("after"), limit, keybudget.SeenBy(caller), h.Now())
	switch {
	case errors.Is(errPage, keybudget.ErrBadCursor):
		fail(c, &keybudget.APIError{Code: keybudget.CodeBadRequest, Message: "after must be the next of an earlier answer."})
	case errPage != nil:
		fail(c, &keybudget.APIError{Code: keybudget.CodeNotReady, Message: "The events can't be read yet."})
	default:
		c.JSON(http.StatusOK, page)
	}
}

func (h *Changes) Forecast(c *gin.Context) {
	if h.disabled(c) {
		return
	}
	if hours, ok := number(c, "hours", defaultForecastHours, maxForecastHours); ok {
		c.JSON(http.StatusOK, h.Control.Forecast(hours, h.Now()))
	}
}

func (h *Changes) disabled(c *gin.Context) bool {
	if h.Control.Enabled() {
		return false
	}
	c.JSON(http.StatusOK, keybudget.Disabled{Version: keybudget.StatusVersion})
	return true
}

func number(c *gin.Context, name string, fallback, most int) (int, bool) {
	text := c.Query(name)
	if text == "" {
		return fallback, true
	}
	value, errParse := strconv.Atoi(text)
	if errParse != nil || value < 1 || value > most {
		fail(c, &keybudget.APIError{Code: keybudget.CodeBadRequest, Message: name + " must be 1 to " + strconv.Itoa(most) + "."})
		return 0, false
	}
	return value, true
}

func fail(c *gin.Context, refusal *keybudget.APIError) {
	c.JSON(changeStatus[refusal.Code], keybudget.ErrorAnswer{Version: keybudget.StatusVersion, Error: *refusal})
}
