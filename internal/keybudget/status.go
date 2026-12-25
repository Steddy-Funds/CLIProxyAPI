package keybudget

import "time"

const StatusVersion = 1

const USDBasis = "api_list"

const (
	RoleManager = "manager"
	RoleReader  = "reader"
)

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
	CodeNoChildKeys          = "child_keys_not_allowed"
	CodeNoSuchChildKey       = "not_found"
)

const (
	EventGuaranteedRefused = "guaranteed_refused"
	EventRedemption        = "redemption"
	EventChange            = "change"
	EventChangeEnded       = "change_ended"
	EventChangeRefused     = "change_refused"
	EventRateJump          = "rate_jump"
)

type Disabled struct {
	Version  int       `json:"version"`
	Enabled  bool      `json:"enabled"`
	Problems []Problem `json:"problems,omitempty"`
}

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
	DashboardURL   **string         `json:"dashboard_url,omitempty"`
}

type Caller struct {
	Key  string `json:"key"`
	Role string `json:"role"`
}

type Limits struct {
	On          bool       `json:"on"`
	OffUntil    *time.Time `json:"off_until"`
	SetByThread *string    `json:"set_by_thread"`
	Reason      *string    `json:"reason"`
}

type AgentBounds struct {
	ExtraUSDUsed    float64   `json:"extra_usd_used"`
	ExtraUSDMax     float64   `json:"extra_usd_max"`
	RedemptionsUsed int       `json:"redemptions_used"`
	RedemptionsMax  int       `json:"redemptions_max"`
	MaxMinutes      int       `json:"max_minutes"`
	RenewsAt        time.Time `json:"renews_at"`
}

type ProviderStatus struct {
	Provider       string        `json:"provider"`
	Enforcing      *bool         `json:"enforcing"`
	ErrorCheck     *ErrorCheck   `json:"error_check"`
	RatesSince     *time.Time    `json:"rates_since"`
	PaceUSDPerHour *float64      `json:"pace_usd_per_hour"`
	Pot            *Pot          `json:"pot"`
	Spare          *Spare        `json:"spare"`
	Week           WeekLeft      `json:"week"`
	Logins         []LoginStatus `json:"logins,omitzero"`
}

type ErrorCheck struct {
	Good             int        `json:"good"`
	Blocks           int        `json:"blocks"`
	Needed           int        `json:"needed"`
	Margin           float64    `json:"margin"`
	MarginThatPasses *float64   `json:"margin_that_passes"`
	FailingSince     *time.Time `json:"failing_since"`
	RateJump         *RateJump  `json:"rate_jump"`
	OutsideUse       int        `json:"outside_use"`
}

type Pot struct {
	USD      float64    `json:"usd"`
	CapUSD   float64    `json:"cap_usd"`
	OpensAt  *time.Time `json:"opens_at"`
	LowSince *time.Time `json:"low_since"`
}

type Spare struct {
	Open           bool       `json:"open"`
	Since          *time.Time `json:"since"`
	LastClosedAt   *time.Time `json:"last_closed_at"`
	ClosedReason   *string    `json:"closed_reason"`
	USDNow         *float64   `json:"usd_now"`
	USDExpected    *float64   `json:"usd_expected"`
	ExpectedUntil  *time.Time `json:"expected_until"`
	OpensAtUSD     *float64   `json:"opens_at_usd"`
	ClosesAtUSD    *float64   `json:"closes_at_usd"`
	EarliestOpenAt *time.Time `json:"earliest_open_at"`
}

type LoginStatus struct {
	Login              string        `json:"login"`
	Index              string        `json:"index"`
	UsedPercent        *float64      `json:"used_percent"`
	ResetsAt           *time.Time    `json:"resets_at"`
	HeldPercent        *float64      `json:"held_percent"`
	CushionPercent     *float64      `json:"cushion_percent"`
	Enabled            bool          `json:"enabled"`
	FreeResets         *int          `json:"free_resets"`
	FreeResetExpiresAt *time.Time    `json:"free_reset_expires_at"`
	USDPerPercent      *float64      `json:"usd_per_percent"`
	RedeemBlocked      *string       `json:"redeem_blocked"`
	OutsideUse         *int          `json:"outside_use"`
	SignInNeededSince  *time.Time    `json:"sign_in_needed_since"`
	ProviderHold       *ProviderHold `json:"provider_hold"`
}

type ProviderHold struct {
	Reason string     `json:"reason"`
	Since  *time.Time `json:"since"`
}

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
	LastRefused []LastRefused              `json:"last_refused"`
}

type Usage struct {
	Calls  int64       `json:"calls"`
	USD    float64     `json:"usd"`
	Tokens UsageTokens `json:"tokens"`
}

type UsageTokens struct {
	Uncached     int64 `json:"uncached"`
	CacheRead    int64 `json:"cache_read"`
	CacheWrite5m int64 `json:"cache_write_5m"`
	CacheWrite1h int64 `json:"cache_write_1h"`
	Output       int64 `json:"output"`
	Unclassified int64 `json:"unclassified"`
}

type ProviderUsage struct {
	TodayUSD float64 `json:"today_usd"`
	WeekUSD  float64 `json:"week_usd"`
}

type GuaranteeStatus struct {
	DayUSD   float64 `json:"day_usd"`
	LeftUSD  float64 `json:"left_usd"`
	HeldUSD  float64 `json:"held_usd"`
	ShortUSD float64 `json:"short_usd"`
}

type Refused struct {
	Pace  int64 `json:"pace"`
	Hold  int64 `json:"hold"`
	Spare int64 `json:"spare"`
	Empty int64 `json:"empty"`
}

type LastRefused struct {
	Provider string    `json:"provider"`
	Model    string    `json:"model"`
	Reason   string    `json:"reason"`
	At       time.Time `json:"at"`
	RetryAt  time.Time `json:"retry_at"`
}

type Change struct {
	ID     string     `json:"id"`
	Op     string     `json:"op"`
	Key    string     `json:"key,omitempty"`
	Value  any        `json:"value"`
	Until  *time.Time `json:"until"`
	Reason string     `json:"reason"`
	Thread string     `json:"thread"`
}

type Event struct {
	ID       string         `json:"id"`
	At       time.Time      `json:"at"`
	Kind     string         `json:"kind"`
	Provider string         `json:"provider"`
	Key      string         `json:"key"`
	Reason   string         `json:"reason"`
	Detail   map[string]any `json:"detail"`
}

type Problem struct {
	Code    string    `json:"code"`
	Message string    `json:"message"`
	Since   time.Time `json:"since"`
}

type EventsPage struct {
	Version int     `json:"version"`
	Events  []Event `json:"events"`
	Next    string  `json:"next"`
}

type Forecast struct {
	Version   int                `json:"version"`
	Now       time.Time          `json:"now"`
	Hours     int                `json:"hours"`
	Providers []ProviderForecast `json:"providers"`
}

type ProviderForecast struct {
	Provider           string          `json:"provider"`
	SpareNowUSD        *float64        `json:"spare_now_usd"`
	SpareExpectedUSD   *float64        `json:"spare_expected_usd"`
	SpareOpensAt       *time.Time      `json:"spare_opens_at"`
	LimitedExpectedUSD *float64        `json:"limited_expected_usd"`
	ResetsExpiring     []ResetExpiring `json:"resets_expiring"`
}

type ResetExpiring struct {
	Login string    `json:"login"`
	Index string    `json:"index"`
	At    time.Time `json:"at"`
}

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

type ChangeAnswer struct {
	Version int    `json:"version"`
	Change  Change `json:"change"`
}

type ErrorAnswer struct {
	Version int      `json:"version"`
	Error   APIError `json:"error"`
}

type APIError struct {
	Code    string   `json:"code"`
	Message string   `json:"message"`
	Bound   *float64 `json:"bound"`
	Asked   *float64 `json:"asked"`
}

type ChildKeyAnswer struct {
	ID      string  `json:"id"`
	UsedUSD float64 `json:"used_usd"`
}

type ChildKeysAnswer struct {
	Now    time.Time        `json:"now"`
	Next   string           `json:"next"`
	Parent ChildKeysParent  `json:"parent"`
	Keys   []ChildKeyStatus `json:"keys"`
}

type ChildKeysParent struct {
	UsedUSDToday float64 `json:"used_usd_today"`
}

type ChildKeyStatus struct {
	ID             string         `json:"id"`
	Label          string         `json:"label"`
	CapUSD         *float64       `json:"cap_usd"`
	ExpiresAt      time.Time      `json:"expires_at"`
	Ended          bool           `json:"ended"`
	UsedUSD        float64        `json:"used_usd"`
	Calls          int64          `json:"calls"`
	Tokens         ChildKeyTokens `json:"tokens"`
	UnpricedModels []string       `json:"unpriced_models"`
	Refused        int64          `json:"refused"`
	CountingSince  time.Time      `json:"counting_since"`
}

type ChildKeyTokens struct {
	Input        int64 `json:"input"`
	CachedInput  int64 `json:"cached_input"`
	CacheWrite5m int64 `json:"cache_write_5m"`
	CacheWrite1h int64 `json:"cache_write_1h"`
	Output       int64 `json:"output"`
}

func At(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	t = t.UTC().Truncate(time.Second)
	return &t
}
