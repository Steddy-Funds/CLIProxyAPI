package keybudget

import "time"

// StatusVersion is the version of every /v1/budgets answer. Fields may be added,
// none renamed.
const StatusVersion = 1

// USDBasis says what the dollars of the status are.
const USDBasis = "api_list"

// Roles a caller of /v1/budgets can have.
const (
	RoleManager = "manager" // a control key: sees everything and may make changes
	RoleReader  = "reader"  // sees its own line
)

// Codes of an APIError.
const (
	CodeBadRequest           = "bad_request"
	CodeControlKey           = "control_key"
	CodeNotManager           = "not_manager"
	CodeNotChangeable        = "not_changeable"
	CodeIDReused             = "id_reused"
	CodeTooLong              = "too_long"
	CodeOverDailyUSD         = "over_daily_usd"
	CodeOverDailyRedemptions = "over_daily_redemptions"
	CodeModeNotAllowed       = "mode_not_allowed"
	CodeNotReady             = "not_ready"
)

// Kinds of an Event.
const (
	EventGuaranteedRefused = "guaranteed_refused"
	EventRedemption        = "redemption"
	EventChange            = "change"
	EventChangeEnded       = "change_ended"
	EventChangeRefused     = "change_refused"
)

// Disabled answers GET /v1/budgets while no block is in force. Problems is left
// out unless a block was refused.
type Disabled struct {
	Version  int       `json:"version"`
	Enabled  bool      `json:"enabled"`
	Problems []Problem `json:"problems,omitempty"`
}

// Status answers GET /v1/budgets. A nil pointer, map or slice is written as null
// and means that this release or this moment has no value, which zero never does.
type Status struct {
	Version        int              `json:"version"`
	Enabled        bool             `json:"enabled"`
	Now            time.Time        `json:"now"`
	LevelsReadAt   *time.Time       `json:"levels_read_at"`
	LevelsStale    *bool            `json:"levels_stale"`
	You            Caller           `json:"you"`
	Enforce        string           `json:"enforce"`
	USDBasis       string           `json:"usd_basis"`
	PricesAt       *time.Time       `json:"prices_at"`
	UnpricedModels []string         `json:"unpriced_models"`
	Limits         *Limits          `json:"limits"`
	AgentBounds    *AgentBounds     `json:"agent_bounds"`
	Providers      []ProviderStatus `json:"providers"`
	Keys           []KeyStatus      `json:"keys"`
	Changes        []Change         `json:"changes"`
	Events         []Event          `json:"events"`
	Next           string           `json:"next"`
	Problems       []Problem        `json:"problems"`
}

// Caller is who asked.
type Caller struct {
	Key  string `json:"key"`
	Role string `json:"role"`
}

// Limits says whether the pace applies.
type Limits struct {
	On          bool       `json:"on"`
	OffUntil    *time.Time `json:"off_until"`
	SetByThread *string    `json:"set_by_thread"`
	Reason      *string    `json:"reason"`
}

// AgentBounds is what is left today of the changes a control key may make.
type AgentBounds struct {
	ExtraUSDUsed    float64   `json:"extra_usd_used"`
	ExtraUSDMax     float64   `json:"extra_usd_max"`
	RedemptionsUsed int       `json:"redemptions_used"`
	RedemptionsMax  int       `json:"redemptions_max"`
	MaxMinutes      int       `json:"max_minutes"`
	RenewsAt        time.Time `json:"renews_at"`
}

// ProviderStatus is one provider. A reader's has no logins field.
type ProviderStatus struct {
	Provider       string        `json:"provider"`
	Enforcing      *bool         `json:"enforcing"`
	ErrorCheck     *ErrorCheck   `json:"error_check"`
	PaceUSDPerHour *float64      `json:"pace_usd_per_hour"`
	Pot            *Pot          `json:"pot"`
	Spare          *Spare        `json:"spare"`
	Logins         []LoginStatus `json:"logins,omitzero"`
}

// ErrorCheck is a CheckState as the status shows it.
type ErrorCheck struct {
	Good             int        `json:"good"`
	Blocks           int        `json:"blocks"`
	Needed           int        `json:"needed"`
	Margin           float64    `json:"margin"`
	MarginThatPasses *float64   `json:"margin_that_passes"`
	FailingSince     *time.Time `json:"failing_since"`
}

// Pot is what the limited keys share.
type Pot struct {
	USD      float64    `json:"usd"`
	CapUSD   float64    `json:"cap_usd"`
	OpensAt  *time.Time `json:"opens_at"`
	LowSince *time.Time `json:"low_since"`
}

// Spare is what spare keys may use. Since and LastClosedAt are set once per spell
// and survive a restart: a reader makes its message IDs from them.
type Spare struct {
	Open           bool       `json:"open"`
	Since          *time.Time `json:"since"`
	LastClosedAt   *time.Time `json:"last_closed_at"`
	ClosedReason   *string    `json:"closed_reason"` // used, swarm_back or stale
	USDNow         float64    `json:"usd_now"`
	USDExpected    float64    `json:"usd_expected"`
	ExpectedUntil  *time.Time `json:"expected_until"`
	OpensAtUSD     float64    `json:"opens_at_usd"`
	ClosesAtUSD    float64    `json:"closes_at_usd"`
	EarliestOpenAt *time.Time `json:"earliest_open_at"`
}

// LoginStatus is one login. UsedPercent and ResetsAt are of its week.
type LoginStatus struct {
	Login              string     `json:"login"` // masked, for the manager too
	Index              string     `json:"index"`
	UsedPercent        *float64   `json:"used_percent"`
	ResetsAt           *time.Time `json:"resets_at"`
	HeldPercent        *float64   `json:"held_percent"`
	CushionPercent     *float64   `json:"cushion_percent"`
	Enabled            bool       `json:"enabled"`
	FreeResets         *int       `json:"free_resets"`
	FreeResetExpiresAt *time.Time `json:"free_reset_expires_at"`
	USDPerPercent      *float64   `json:"usd_per_percent"`
}

// KeyStatus is one key. Today is the day of the block's time zone, Week the last
// seven days.
type KeyStatus struct {
	Key         string                     `json:"key"`
	Mode        string                     `json:"mode"`
	ModeInFile  string                     `json:"mode_in_file"`
	ModeUntil   *time.Time                 `json:"mode_until"`
	SetByThread *string                    `json:"set_by_thread"`
	Reason      *string                    `json:"reason"`
	Today       Usage                      `json:"today"`
	Week        Usage                      `json:"week"`
	ByProvider  map[string]ProviderUsage   `json:"by_provider"`
	Guarantee   map[string]GuaranteeStatus `json:"guarantee"`
	Refused     *Refused                   `json:"refused"`
}

// Usage is what a key used in one period.
type Usage struct {
	Calls  int64       `json:"calls"`
	USD    float64     `json:"usd"`
	Tokens UsageTokens `json:"tokens"`
}

// UsageTokens are the token classes of a Usage.
type UsageTokens struct {
	Uncached     int64 `json:"uncached"`
	CacheRead    int64 `json:"cache_read"`
	CacheWrite5m int64 `json:"cache_write_5m"`
	CacheWrite1h int64 `json:"cache_write_1h"`
	Output       int64 `json:"output"`
	Unclassified int64 `json:"unclassified"`
}

// ProviderUsage is a key's dollars on one provider.
type ProviderUsage struct {
	TodayUSD float64 `json:"today_usd"`
	WeekUSD  float64 `json:"week_usd"`
}

// GuaranteeStatus is a key's guarantee on one provider.
type GuaranteeStatus struct {
	DayUSD   float64 `json:"day_usd"`
	LeftUSD  float64 `json:"left_usd"`
	HeldUSD  float64 `json:"held_usd"`
	ShortUSD float64 `json:"short_usd"`
}

// Refused counts today's refusals of a key by their reason.
type Refused struct {
	Pace  int64 `json:"pace"`
	Hold  int64 `json:"hold"`
	Spare int64 `json:"spare"`
	Empty int64 `json:"empty"`
}

// Change is a change a manager made that still applies.
type Change struct {
	ID     string     `json:"id"`
	Op     string     `json:"op"` // mode, limits or extra
	Key    string     `json:"key,omitempty"`
	Value  any        `json:"value"`
	Until  *time.Time `json:"until"`
	Reason string     `json:"reason"`
	Thread string     `json:"thread"`
}

// Event is one entry of the feed. Its ID never changes.
type Event struct {
	ID       string         `json:"id"`
	At       time.Time      `json:"at"`
	Kind     string         `json:"kind"`
	Provider string         `json:"provider"`
	Key      string         `json:"key"`
	Reason   string         `json:"reason"`
	Detail   map[string]any `json:"detail"`
}

// Problem is something that keeps the budgets from working fully. Its message
// carries no key, email or value of the block.
type Problem struct {
	Code    string    `json:"code"`
	Message string    `json:"message"`
	Since   time.Time `json:"since"`
}

// EventsPage answers GET /v1/budgets/events, oldest first.
type EventsPage struct {
	Version int     `json:"version"`
	Events  []Event `json:"events"`
	Next    string  `json:"next"`
}

// Forecast answers GET /v1/budgets/forecast.
type Forecast struct {
	Version   int                `json:"version"`
	Now       time.Time          `json:"now"`
	Hours     int                `json:"hours"`
	Providers []ProviderForecast `json:"providers"`
}

// ProviderForecast is what one provider is expected to have.
type ProviderForecast struct {
	Provider           string          `json:"provider"`
	SpareNowUSD        *float64        `json:"spare_now_usd"`
	SpareExpectedUSD   *float64        `json:"spare_expected_usd"`
	SpareOpensAt       *time.Time      `json:"spare_opens_at"`
	LimitedExpectedUSD *float64        `json:"limited_expected_usd"`
	ResetsExpiring     []ResetExpiring `json:"resets_expiring"`
}

// ResetExpiring is a free reset that ends within the forecast.
type ResetExpiring struct {
	Login string    `json:"login"`
	Index string    `json:"index"`
	At    time.Time `json:"at"`
}

// ChangeRequest is the body of POST /v1/budgets/changes. Pointers tell a missing
// number from zero.
type ChangeRequest struct {
	ID      string   `json:"id"`
	Op      string   `json:"op"`
	Key     string   `json:"key"`
	Mode    string   `json:"mode"`
	State   string   `json:"state"`
	USD     *float64 `json:"usd"`
	Minutes *int     `json:"minutes"`
	Reason  string   `json:"reason"`
	Thread  string   `json:"thread"`
}

// ChangeAnswer answers a change that was made.
type ChangeAnswer struct {
	Version int    `json:"version"`
	Change  Change `json:"change"`
}

// ErrorAnswer answers a call to /v1/budgets that was refused.
type ErrorAnswer struct {
	Version int      `json:"version"`
	Error   APIError `json:"error"`
}

// APIError says why. Bound and Asked are null when no bound was passed.
type APIError struct {
	Code    string   `json:"code"`
	Message string   `json:"message"`
	Bound   *float64 `json:"bound"`
	Asked   *float64 `json:"asked"`
}

// At returns t as the status writes a time, nil for the zero one.
func At(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	t = t.UTC().Truncate(time.Second)
	return &t
}
