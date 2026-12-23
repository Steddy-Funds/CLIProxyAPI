package usagehistory

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const (
	maxWindows    = 32
	maxNameLength = 64
	maxCount      = 1 << 20

	claudeHeaderPrefix = "anthropic-ratelimit-unified-"
	claudeHeaderSuffix = "-utilization"
	// claudeFableWeek is the headers' name for the week the usage endpoint calls Fable's.
	// Only responses of Fable models carry it.
	claudeFableWeek = "7d_oi"
)

var errNoWindows = errors.New("usage history: the answer holds no usage window")

// usageAnswer is what a usage endpoint said about a login.
type usageAnswer struct {
	windows    []Window
	freeResets freeResets
}

// freeResets are the resets a login can redeem by hand. count is nil when the answer
// did not say, until is zero when one of them never expires.
type freeResets struct {
	count *int
	until time.Time
}

// windowsFromSignals reads the limits a login's last response headers carried.
func windowsFromSignals(provider string, quota coreauth.QuotaState) []Window {
	signals := make(map[string]string, len(quota.Signals))
	for name, value := range quota.Signals {
		signals[strings.ToLower(strings.TrimSpace(name))] = strings.TrimSpace(value)
	}
	switch provider {
	case "claude":
		return claudeHeaderWindows(signals)
	case "codex":
		return codexHeaderWindows(signals, quota.ObservedAt)
	default:
		return nil
	}
}

func claudeHeaderWindows(signals map[string]string) []Window {
	var out []Window
	for name, value := range signals {
		key, isWindow := strings.CutPrefix(name, claudeHeaderPrefix)
		if !isWindow {
			continue
		}
		key, isWindow = strings.CutSuffix(key, claudeHeaderSuffix)
		if !isWindow || (!strings.HasPrefix(key, "5h") && !strings.HasPrefix(key, "7d")) {
			continue
		}
		used, errUsed := strconv.ParseFloat(value, 64)
		if errUsed != nil || !validPercent(used) {
			continue
		}
		window := Window{Name: strings.Replace(key, "_", ":", 1), UsedPercent: used * 100}
		if key == claudeFableWeek {
			window.Name = "7d:fable"
		}
		window.ResetsAt = unixTime(signals[claudeHeaderPrefix+key+"-reset"])
		window.Limited = strings.EqualFold(signals[claudeHeaderPrefix+key+"-status"], "rejected")
		out = append(out, window)
	}
	return tidy(out)
}

func codexHeaderWindows(signals map[string]string, observedAt time.Time) []Window {
	var out []Window
	for _, slot := range []string{"primary", "secondary"} {
		prefix := "x-codex-" + slot + "-"
		minutes, errMinutes := strconv.ParseInt(signals[prefix+"window-minutes"], 10, 64)
		used, errUsed := strconv.ParseFloat(signals[prefix+"used-percent"], 64)
		// A slot the plan does not have is sent as 0% of a 0-minute window.
		if errMinutes != nil || minutes <= 0 || errUsed != nil || !validPercent(used) {
			continue
		}
		window := Window{Name: lengthName(minutes), UsedPercent: used, ResetsAt: unixTime(signals[prefix+"reset-at"])}
		if after, errAfter := strconv.ParseInt(signals[prefix+"reset-after-seconds"], 10, 64); errAfter == nil {
			window.ResetsAt = codexReset(window, after, minutes*60, observedAt)
		}
		out = append(out, window)
	}
	if strings.EqualFold(signals["x-codex-limit-reached"], "true") {
		limitFullest(out)
	}
	return tidy(out)
}

// codexReset prefers the absolute reset time. A window nothing was used in reports
// a whole window from now on every read, which is no reset time.
func codexReset(window Window, afterSeconds, lengthSeconds int64, observedAt time.Time) time.Time {
	if window.UsedPercent == 0 && lengthSeconds > 0 && afterSeconds >= lengthSeconds-60 {
		return time.Time{}
	}
	if window.ResetsAt.IsZero() && afterSeconds > 0 {
		return observedAt.Add(time.Duration(afterSeconds) * time.Second)
	}
	return window.ResetsAt
}

func parseClaudeUsage(body []byte, now time.Time) (usageAnswer, error) {
	root, errParse := parseObject(body)
	if errParse != nil {
		return usageAnswer{}, errParse
	}
	var out []Window
	add := func(name string, used, resetsAt ojson.Result) {
		if used.Type != ojson.Number || !validPercent(used.Float()) {
			return
		}
		out = append(out, Window{Name: name, UsedPercent: used.Float(), ResetsAt: isoTime(resetsAt.String())})
	}
	root.ForEach(func(key, value ojson.Result) bool {
		name := key.String()
		switch {
		case name == "five_hour":
			name = "5h"
		case name == "seven_day":
			name = "7d"
		case strings.HasPrefix(name, "seven_day_"):
			name = "7d:" + strings.TrimPrefix(name, "seven_day_")
		default:
			return true
		}
		add(name, value.Get("utilization"), value.Get("resets_at"))
		return true
	})
	for _, limit := range root.Get("limits").Array() {
		model := scopeName(limit.Get("scope.model.display_name").String())
		if limit.Get("kind").String() == "weekly_scoped" && model != "" {
			add("7d:"+model, limit.Get("percent"), limit.Get("resets_at"))
		}
	}
	windows, errWindows := requireWindows(out)
	return usageAnswer{windows: windows, freeResets: claudeFreeResets(root.Get("cedar_ember"), now)}, errWindows
}

// claudeFreeResets counts what the login can redeem now to refill its week. A grant
// that can't be read is not counted.
func claudeFreeResets(block ojson.Result, now time.Time) freeResets {
	eligible, grants := block.Get("eligible"), block.Get("grants")
	if !eligible.IsBool() || !grants.IsArray() {
		return freeResets{}
	}
	var until time.Time
	total, lasting := 0, false // lasting: one of them never expires
	for _, grant := range grants.Array() {
		left, readable := wholeNumber(grant.Get("resets_left"))
		if !readable || left == 0 || !eligible.Bool() || grant.Get("usable_now").Type != ojson.True || !isFalseOrAbsent(grant.Get("paused")) || !clearsWeek(grant.Get("clears")) {
			continue
		}
		if endsAt := grant.Get("ends_at"); !endsAt.Exists() || endsAt.Type == ojson.Null {
			lasting = true
		} else if at := isoTime(endsAt.String()); !at.After(now) {
			continue
		} else if at.After(until) {
			until = at
		}
		total += left
	}
	if lasting {
		until = time.Time{}
	}
	// Cut, not rounded: the end of year 9999 has to stay a time that JSON can hold.
	return freeResets{count: &total, until: until.UTC().Truncate(time.Second)}
}

// clearsWeek goes by what a grant clears, not by its type: one of type "full" clears
// only the overage window.
func clearsWeek(clears ojson.Result) bool {
	return clears.IsArray() && slices.ContainsFunc(clears.Array(), func(window ojson.Result) bool {
		return window.Type == ojson.String && window.String() == "seven_day"
	})
}

func isFalseOrAbsent(value ojson.Result) bool {
	return !value.Exists() || value.Type == ojson.False
}

func parseCodexUsage(body []byte, observedAt time.Time) (usageAnswer, error) {
	root, errParse := parseObject(body)
	if errParse != nil {
		return usageAnswer{}, errParse
	}
	var out []Window
	for _, slot := range []string{"primary_window", "secondary_window"} {
		value := root.Get("rate_limit." + slot)
		used, seconds := value.Get("used_percent"), value.Get("limit_window_seconds").Int()
		if used.Type != ojson.Number || !validPercent(used.Float()) || seconds <= 0 {
			continue
		}
		window := Window{Name: lengthName(seconds / 60), UsedPercent: used.Float()}
		if at := value.Get("reset_at").Int(); at > 0 {
			window.ResetsAt = time.Unix(at, 0)
		}
		if after := value.Get("reset_after_seconds"); after.Type == ojson.Number {
			window.ResetsAt = codexReset(window, after.Int(), seconds, observedAt)
		}
		out = append(out, window)
	}
	if root.Get("rate_limit.limit_reached").Bool() {
		limitFullest(out)
	}
	var free freeResets
	if count, readable := wholeNumber(root.Get("rate_limit_reset_credits.available_count")); readable {
		free.count = &count
	}
	windows, errWindows := requireWindows(out)
	return usageAnswer{windows: windows, freeResets: free}, errWindows
}

func parseAntigravityUsage(body []byte, observedAt time.Time) (usageAnswer, error) {
	root, errParse := parseObject(body)
	if errParse != nil {
		return usageAnswer{}, errParse
	}
	var buckets []ojson.Result
	for _, group := range root.Get("groups").Array() {
		buckets = append(buckets, group.Get("buckets").Array()...)
	}
	if len(buckets) == 0 {
		buckets = root.Get("buckets").Array()
	}
	var out []Window
	for _, bucket := range buckets {
		scope := scopeName(bucket.Get("bucketId").String())
		scope = strings.TrimSuffix(strings.TrimSuffix(scope, "-weekly"), "-5h")
		remaining, resetsAt := bucket.Get("remainingFraction"), isoTime(bucket.Get("resetTime").String())
		// Proto3 omits the zero scalar on an exhausted window. Without a reset time
		// either, the bucket is unread.
		exhausted := !remaining.Exists() && !resetsAt.IsZero()
		if scope == "" || bucket.Get("disabled").Bool() || (!exhausted && (remaining.Type != ojson.Number ||
			!validPercent(remaining.Float()) || remaining.Float() > 1)) {
			continue
		}
		name, length := bucket.Get("window").String(), time.Duration(0)
		switch name {
		case "5h":
			length = 5 * time.Hour
		case "weekly":
			name, length = "7d", 7*24*time.Hour
		default:
			name = "quota"
		}
		window := Window{Name: name + ":" + scope, UsedPercent: (1 - remaining.Float()) * 100, ResetsAt: resetsAt}
		if window.UsedPercent == 0 && length > 0 && window.ResetsAt.Sub(observedAt.Add(length)).Abs() <= time.Minute {
			window.ResetsAt = time.Time{} // untouched: a whole window from now on every read
		}
		out = append(out, window)
	}
	windows, errWindows := requireWindows(out)
	return usageAnswer{windows: windows}, errWindows
}

func parseObject(body []byte) (ojson.Result, error) {
	if !ojson.ValidBytes(body) {
		return ojson.Result{}, errors.New("usage history: the answer is not JSON")
	}
	root := ojson.ParseBytes(body)
	if !root.IsObject() {
		return ojson.Result{}, errors.New("usage history: the answer is not an object")
	}
	return root, nil
}

func requireWindows(windows []Window) ([]Window, error) {
	windows = tidy(windows)
	if len(windows) == 0 {
		return nil, errNoWindows
	}
	return windows, nil
}

// tidy orders, bounds and deduplicates windows, so a record's size is bounded.
func tidy(windows []Window) []Window {
	sort.SliceStable(windows, func(i, j int) bool { return windows[i].Name < windows[j].Name })
	out := windows[:0]
	for _, window := range windows {
		if len(window.Name) > maxNameLength || len(out) == maxWindows ||
			(len(out) > 0 && out[len(out)-1].Name == window.Name) {
			continue
		}
		window.UsedPercent = roundPercent(min(window.UsedPercent, 100))
		window.ResetsAt = wholeSecond(window.ResetsAt)
		out = append(out, window)
	}
	return out
}

func limitFullest(windows []Window) {
	fullest := -1
	for i := range windows {
		if fullest < 0 || windows[i].UsedPercent > windows[fullest].UsedPercent {
			fullest = i
		}
	}
	if fullest >= 0 {
		windows[fullest].Limited = true
	}
}

func lengthName(minutes int64) string {
	switch {
	case minutes%(24*60) == 0:
		return fmt.Sprintf("%dd", minutes/(24*60))
	case minutes%60 == 0:
		return fmt.Sprintf("%dh", minutes/60)
	default:
		return fmt.Sprintf("%dm", minutes)
	}
}

func scopeName(raw string) string {
	return strings.Join(strings.FieldsFunc(strings.ToLower(raw), func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '.'
	}), "-")
}

// wholeNumber reads a count. Anything else a provider could send there is unreadable.
func wholeNumber(value ojson.Result) (int, bool) {
	number := value.Float()
	if value.Type != ojson.Number || number < 0 || number > maxCount || number != math.Trunc(number) {
		return 0, false
	}
	return int(number), true
}

func unixTime(raw string) time.Time {
	seconds, errParse := strconv.ParseInt(raw, 10, 64)
	if errParse != nil || seconds <= 0 {
		return time.Time{}
	}
	return time.Unix(seconds, 0)
}

func isoTime(raw string) time.Time {
	parsed, errParse := time.Parse(time.RFC3339, raw)
	if errParse != nil {
		return time.Time{}
	}
	return parsed
}

func retryAfter(header http.Header, now time.Time) time.Duration {
	raw := strings.TrimSpace(header.Get("Retry-After"))
	if seconds, errParse := strconv.ParseInt(raw, 10, 32); errParse == nil {
		return time.Duration(seconds) * time.Second
	}
	if at, errParse := http.ParseTime(raw); errParse == nil {
		return at.Sub(now)
	}
	return 0
}
