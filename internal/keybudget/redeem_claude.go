package keybudget

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/MoeForge/moego/regexp"
)

const (
	claudeResetProgram   = "cedar_ember"
	claudeUsagePath      = "/api/oauth/usage?cedar_ember=1&skip_spend=1"
	claudeResetUserAgent = "claude-cli/2.1.351 (external, cli)"
	claudeAnswerBytes    = 1 << 20
)

var (
	grantID        = regexp.MustCompile(`^[a-z0-9_-]{1,40}$`)
	organizationID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

type claudeResets struct {
	baseURL       string
	readTimeout   time.Duration
	redeemTimeout time.Duration
}

type claudeReading struct {
	used         float64
	resetsAt     time.Time
	fiveKnown    bool
	fiveUsed     float64
	fiveResetsAt time.Time
	grant        string
	grantEndsAt  time.Time
}

func newClaudeResets(baseURL string) claudeResets {
	return claudeResets{
		baseURL: strings.TrimRight(baseURL, "/"), readTimeout: resetReadTimeout, redeemTimeout: redeemTimeout,
	}
}

func (r claudeReading) levels() []Level {
	levels := []Level{{Window: Window7d, Used: r.used, ResetsAt: r.resetsAt}}
	if r.fiveKnown {
		levels = append(levels, Level{Window: Window5h, Used: r.fiveUsed, ResetsAt: r.fiveResetsAt})
	}
	return levels
}

func (c claudeResets) read(ctx context.Context, login RedeemableLogin, now time.Time) (claudeReading, error) {
	ctx, cancel := context.WithTimeout(ctx, c.readTimeout)
	defer cancel()
	status, body, err := c.send(ctx, login, http.MethodGet, claudeUsagePath, nil)
	if err != nil {
		return claudeReading{}, err
	}
	if status != http.StatusOK {
		return claudeReading{}, fmt.Errorf("status %d", status)
	}
	return readClaudeUsage(body, now)
}

func (c claudeResets) redeem(ctx context.Context, login RedeemableLogin, grant, request string) string {
	body, err := json.Marshal(map[string]string{"program": claudeResetProgram, "grant_id": grant, "request_id": request})
	if err != nil {
		return RedeemedFailed
	}
	ctx, cancel := context.WithTimeout(ctx, c.redeemTimeout)
	defer cancel()
	path := "/api/organizations/" + url.PathEscape(login.Organization) + "/reset_rate_limits"
	status, answer, err := c.send(ctx, login, http.MethodPost, path, body)
	if err != nil {
		return ""
	}
	switch status {
	case http.StatusTooManyRequests, http.StatusUnauthorized, http.StatusForbidden:
		return RedeemedFailed
	}
	if status < 200 || status > 299 || !ojson.ValidBytes(answer) {
		return ""
	}
	switch ojson.GetBytes(answer, "result").String() {
	case "reset":
		return RedeemedWorked
	case "not_limited", "already_used", "ineligible", "cooldown":
		return RedeemedFailed
	}
	return ""
}

var (
	errNotSent     = errors.New("the request failed")
	errOtherAnswer = errors.New("another request was answered")
	errNotInATest  = errors.New("a test may only call a loopback address")
)

func (c claudeResets) send(ctx context.Context, login RedeemableLogin, method, path string, body []byte) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, errNotSent
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Anthropic-Beta", "oauth-2025-04-20")
	req.Header.Set("User-Agent", claudeResetUserAgent)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
		oneSendOnly(req)
	}
	if testing.Testing() && !net.ParseIP(req.URL.Hostname()).IsLoopback() {
		return 0, nil, errNotInATest
	}
	resp, err := login.Do(ctx, req)
	if err != nil {
		return 0, nil, errNotSent
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.Request != nil && resp.Request.Method != method {
		return 0, nil, errOtherAnswer
	}
	answer, err := io.ReadAll(io.LimitReader(resp.Body, claudeAnswerBytes))
	if err != nil {
		return 0, nil, errNotSent
	}
	return resp.StatusCode, answer, nil
}

func oneSendOnly(req *http.Request) { req.GetBody = nil }

var errNoWeek = errors.New("the answer has no week")

func readClaudeUsage(body []byte, now time.Time) (claudeReading, error) {
	if !ojson.ValidBytes(body) {
		return claudeReading{}, errNoWeek
	}
	root := ojson.ParseBytes(body)
	var reading claudeReading
	var known bool
	if reading.used, reading.resetsAt, known = claudeWindow(root.Get("seven_day")); !known {
		return claudeReading{}, errNoWeek
	}
	reading.fiveUsed, reading.fiveResetsAt, reading.fiveKnown = claudeWindow(root.Get("five_hour"))
	reading.grant, reading.grantEndsAt = nextClaudeGrant(root.Get(claudeResetProgram), now)
	return reading, nil
}

func claudeWindow(window ojson.Result) (used float64, resetsAt time.Time, known bool) {
	utilization := window.Get("utilization")
	if utilization.Type != ojson.Number || !(utilization.Float() >= 0) {
		return 0, time.Time{}, false
	}
	if at, err := time.Parse(time.RFC3339, window.Get("resets_at").String()); err == nil {
		resetsAt = at.UTC().Round(time.Second)
	}
	return min(utilization.Float(), 100), resetsAt, true
}

func nextClaudeGrant(block ojson.Result, now time.Time) (string, time.Time) {
	next := block.Get("next_grant_id")
	if block.Get("eligible").Type != ojson.True || next.Type != ojson.String || !grantID.MatchString(next.String()) {
		return "", time.Time{}
	}
	for _, grant := range block.Get("grants").Array() {
		if grant.Get("id").String() != next.String() {
			continue
		}
		left, paused := grant.Get("resets_left"), grant.Get("paused")
		clearsTheWeek := slices.ContainsFunc(grant.Get("clears").Array(), func(window ojson.Result) bool {
			return window.Type == ojson.String && window.String() == "seven_day"
		})
		if left.Type != ojson.Number || left.Float() < 1 || grant.Get("usable_now").Type != ojson.True ||
			(paused.Exists() && paused.Type != ojson.False) || !clearsTheWeek {
			return "", time.Time{}
		}
		ends := grant.Get("ends_at")
		if !ends.Exists() || ends.Type == ojson.Null {
			return next.String(), time.Time{}
		}
		endsAt, err := time.Parse(time.RFC3339, ends.String())
		if err != nil || !endsAt.After(now) {
			return "", time.Time{}
		}
		return next.String(), endsAt.UTC()
	}
	return "", time.Time{}
}
