package managementv8

import (
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/usagehistory"
	log "github.com/sirupsen/logrus"
)

var usageHistoryKinds = []string{usagehistory.KindReading, usagehistory.KindGap, usagehistory.KindReset, usagehistory.KindLimit}

type usageHistoryResponse struct {
	Enabled         bool `json:"enabled"`
	IntervalSeconds int  `json:"interval_seconds,omitempty"`
	usagehistory.Page
}

// SetUsageHistory sets the recorder GetUsageHistory reads. Nil means off.
func (h *Handler) SetUsageHistory(recorder *usagehistory.Recorder) {
	h.usageHistory = recorder
}

// GetUsageHistory returns one bounded page of the recorded usage limits, oldest first.
// Filters: since and until (RFC 3339), login (email or auth_index), kind (repeatable or
// comma-separated), after (sequence number) and limit.
func (h *Handler) GetUsageHistory(c *gin.Context) {
	query, errQuery := usageHistoryQuery(c)
	if errQuery != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": errQuery.Error()})
		return
	}
	var recorder *usagehistory.Recorder
	if h != nil {
		recorder = h.usageHistory
	}
	settings := recorder.Settings()
	if settings == nil {
		c.JSON(http.StatusOK, usageHistoryResponse{Page: usagehistory.Page{Records: []usagehistory.Record{}}})
		return
	}
	page, errPage := recorder.Query(query)
	if errors.Is(errPage, usagehistory.ErrNotReady) {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "usage history log is not open"})
		return
	}
	if errPage != nil {
		log.Warnf("usage history: read: %v", errPage)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "usage history log is unreadable"})
		return
	}
	c.JSON(http.StatusOK, usageHistoryResponse{Enabled: true, IntervalSeconds: int(settings.Interval / time.Second), Page: page})
}

func usageHistoryQuery(c *gin.Context) (usagehistory.Query, error) {
	query := usagehistory.Query{Login: strings.TrimSpace(c.Query("login"))}
	for name, target := range map[string]*time.Time{"since": &query.Since, "until": &query.Until} {
		raw := strings.TrimSpace(c.Query(name))
		if raw == "" {
			continue
		}
		at, errParse := time.Parse(time.RFC3339, raw)
		if errParse != nil {
			return query, errors.New(name + " must be an RFC 3339 time")
		}
		*target = at
	}
	for _, raw := range c.QueryArray("kind") {
		for kind := range strings.SplitSeq(raw, ",") {
			kind = strings.TrimSpace(kind)
			if kind == "" {
				continue
			}
			if !slices.Contains(usageHistoryKinds, kind) {
				return query, errors.New("kind must be one of " + strings.Join(usageHistoryKinds, ", "))
			}
			query.Kinds = append(query.Kinds, kind)
		}
	}
	if raw := strings.TrimSpace(c.Query("after")); raw != "" {
		after, errParse := strconv.ParseUint(raw, 10, 64)
		if errParse != nil {
			return query, errors.New("after must be a sequence number")
		}
		query.After = after
	}
	if raw := strings.TrimSpace(c.Query("limit")); raw != "" {
		limit, errParse := strconv.Atoi(raw)
		if errParse != nil || limit < 1 || limit > usagehistory.MaxQueryRecords {
			return query, errors.New("limit must be between 1 and " + strconv.Itoa(usagehistory.MaxQueryRecords))
		}
		query.Limit = limit
	}
	return query, nil
}
