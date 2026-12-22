package usagehistory

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

const (
	claudeUsageURL = "https://api.anthropic.com/api/oauth/usage"
	codexUsageURL  = "https://chatgpt.com/backend-api/wham/usage"

	// The Claude endpoint answers 429 to a client that is not Claude Code.
	claudeUserAgent = "claude-cli/2.1.351 (external, cli)"
	codexUserAgent  = "codex-tui/0.154.0 (Mac OS 26.5.2; arm64) iTerm.app/3.6.11 (codex-tui; 0.154.0)"

	// readTimeout bounds one usage read. These reads carry no inference.
	readTimeout      = 30 * time.Second
	maxAnswerBytes   = 1 << 20
	concurrentReads  = 4
	startDelay       = 10 * time.Second
	maxBackoff       = time.Hour
	maxRetryAfter    = 6 * time.Hour
	maxLoginLength   = 254
	reasonNetwork    = "network"
	reasonTimeout    = "timeout"
	reasonUnreadable = "unreadable_answer"
	reasonNoWindows  = "no_windows"
	reasonNoRequest  = "not_sent"
	reasonNoProject  = "no_project"
	reasonPanic      = "internal_error"
)

// ErrNotReady is the answer to a query while the log is being opened or when it
// could not be.
var ErrNotReady = errors.New("usage history: the log is not open")

// Settings are one configuration of the recorder.
type Settings struct {
	Dir      string
	MaxBytes int64
	Interval time.Duration
}

// Deps is what the recorder needs from the proxy.
type Deps struct {
	// Auths lists the proxy's logins as copies.
	Auths func() []*coreauth.Auth
	// Do sends a request with the login's credentials through its proxy.
	Do func(ctx context.Context, auth *coreauth.Auth, req *http.Request) (*http.Response, error)
	// AntigravityBaseURL is where the login's v1internal calls go.
	AntigravityBaseURL func(auth *coreauth.Auth) string

	now  func() time.Time
	wait func(ctx context.Context, d time.Duration) bool
}

// Recorder polls and records while it has settings. The zero Settings pointer is off.
type Recorder struct {
	deps Deps

	mu       sync.Mutex
	settings *Settings
	run      *run
	lastDone chan struct{} // closed when the newest run has released the log
}

type run struct {
	settings Settings
	cancel   context.CancelFunc
	done     chan struct{}
	store    atomic.Pointer[store]
}

// NewRecorder returns a recorder that is off until Apply gives it settings.
func NewRecorder(deps Deps) *Recorder {
	if deps.now == nil {
		deps.now = time.Now
	}
	if deps.wait == nil {
		deps.wait = waitFor
	}
	return &Recorder{deps: deps}
}

func waitFor(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// Apply switches to new settings, nil for off. It returns at once: the new run waits
// for the old one to release the log. Unchanged settings leave a run alone.
func (r *Recorder) Apply(settings *Settings) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if settings == nil && r.settings == nil || settings != nil && r.settings != nil && *settings == *r.settings {
		return
	}
	if r.run != nil {
		r.run.cancel()
		r.run = nil
	}
	r.settings = nil
	if settings == nil {
		log.Info("usage history: off")
		return
	}
	applied := *settings
	r.settings = &applied
	ctx, cancel := context.WithCancel(context.Background())
	next := &run{settings: applied, cancel: cancel, done: make(chan struct{})}
	previous := r.lastDone
	r.run, r.lastDone = next, next.done
	log.Infof("usage history: polling every %s into %s, at most %d bytes", applied.Interval, applied.Dir, applied.MaxBytes)
	go func() {
		defer close(next.done)
		if previous != nil {
			<-previous
		}
		r.loop(ctx, next)
	}()
}

// Settings returns the settings in force, nil when the recorder is off.
func (r *Recorder) Settings() *Settings {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.settings == nil {
		return nil
	}
	settings := *r.settings
	return &settings
}

// Query reads one page of the log.
func (r *Recorder) Query(q Query) (Page, error) {
	if r == nil {
		return Page{}, ErrNotReady
	}
	r.mu.Lock()
	current := r.run
	r.mu.Unlock()
	if current == nil {
		return Page{}, ErrNotReady
	}
	opened := current.store.Load()
	if opened == nil {
		return Page{}, ErrNotReady
	}
	return opened.query(q)
}

// Shutdown stops polling and waits for the log to be released, or for ctx.
func (r *Recorder) Shutdown(ctx context.Context) error {
	if r == nil {
		return nil
	}
	r.Apply(nil)
	r.mu.Lock()
	done := r.lastDone
	r.mu.Unlock()
	if done == nil {
		return nil
	}
	select {
	case <-done:
		return nil
	default: // ctx can be used up by now, and the log released long ago
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *Recorder) loop(ctx context.Context, current *run) {
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Errorf("usage history: stopped by a panic: %v", recovered)
		}
	}()
	p := &poller{deps: r.deps, interval: current.settings.Interval, logins: make(map[string]*loginState)}
	for {
		if ctx.Err() != nil {
			return
		}
		opened, errOpen := openStore(current.settings.Dir, current.settings.MaxBytes, p.replay)
		if errOpen == nil {
			p.store = opened
			break
		}
		log.Warnf("usage history: %v; trying again in %s", errOpen, p.interval)
		p.logins = make(map[string]*loginState)
		if !r.deps.wait(ctx, p.interval) {
			return
		}
	}
	current.store.Store(p.store)
	defer func() {
		if errClose := p.store.close(); errClose != nil {
			log.Warnf("usage history: close log: %v", errClose)
		}
	}()

	// A restart or reload keeps the rhythm of the log, so it never polls sooner.
	next := r.deps.now().Add(startDelay)
	if due := p.lastAttempt().Add(p.interval); due.After(next) && due.Before(next.Add(p.interval)) {
		next = due
	}
	for r.deps.wait(ctx, next.Sub(r.deps.now())) {
		started := r.deps.now()
		p.poll(ctx)
		next = started.Add(p.interval)
	}
}

type poller struct {
	deps     Deps
	interval time.Duration
	store    *store
	logins   map[string]*loginState
	failing  bool // the last write failed: warn once per spell
}

// now is the clock as the log keeps it: UTC, in whole seconds.
func (p *poller) now() time.Time { return p.deps.now().UTC().Truncate(time.Second) }

func (p *poller) replay(rec Record) {
	state := p.logins[rec.loginKey()]
	if state == nil {
		state = &loginState{}
		p.logins[rec.loginKey()] = state
	}
	state.advance(rec)
}

func (p *poller) lastAttempt() time.Time {
	var last time.Time
	for _, state := range p.logins {
		if state.attemptAt.After(last) {
			last = state.attemptAt
		}
	}
	return last
}

// poll reads every login once and writes what it found.
func (p *poller) poll(ctx context.Context) {
	now := p.now()
	var auths []*coreauth.Auth
	for _, auth := range p.deps.Auths() {
		if pollable(auth) {
			auths = append(auths, auth)
		}
	}
	results := make([][]Record, len(auths))
	slots := make(chan struct{}, concurrentReads)
	var wg sync.WaitGroup
	for i, auth := range auths {
		slots <- struct{}{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			results[i] = p.readLogin(ctx, auth, now)
		}()
	}
	wg.Wait()
	if ctx.Err() != nil {
		return // stopping: a cut-off read is no gap
	}
	for _, records := range results {
		if len(records) == 0 {
			continue
		}
		if errAppend := p.store.append(records); errAppend != nil {
			if !p.failing {
				log.Warnf("usage history: %v; readings are lost until writes work again", errAppend)
			}
			p.failing = true
			continue
		}
		p.failing = false
		for _, rec := range records {
			p.replay(rec)
		}
	}
}

// pollable picks enabled subscription logins of the providers that report limits.
func pollable(auth *coreauth.Auth) bool {
	if auth == nil || auth.Disabled || auth.Status == coreauth.StatusDisabled || auth.AuthKind() != coreauth.AuthKindOAuth {
		return false
	}
	switch providerOf(auth) {
	case "claude", "codex", "antigravity":
		return true
	default:
		return false
	}
}

func providerOf(auth *coreauth.Auth) string {
	return strings.ToLower(strings.TrimSpace(auth.Provider))
}

// readLogin returns the records of one login's poll, its reading last. It only reads
// the login's state, which the poll loop changes after every read has ended.
func (p *poller) readLogin(ctx context.Context, auth *coreauth.Auth, now time.Time) (records []Record) {
	base := Record{At: now, Provider: providerOf(auth), Auth: auth.EnsureIndex()}
	base.Login = base.Auth
	if kind, account := auth.AccountInfo(); kind == "oauth" && account != "" && len(account) <= maxLoginLength {
		base.Login = account
	}
	state := p.logins[base.loginKey()]
	if state == nil {
		state = &loginState{}
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Errorf("usage history: reading credential %s: panic: %v", base.Auth, recovered)
			records = []Record{p.gap(base, state, now, &readError{reason: reasonPanic})}
		}
	}()

	// What the headers say, once it is known whether the endpoint answered.
	passive := func([]Window) []Record { return nil }
	observed := auth.Quota.ObservedAt.UTC().Truncate(time.Second)
	if observed.After(state.observedAt) && !observed.After(now) && now.Sub(observed) <= p.interval {
		if windows := windowsFromSignals(base.Provider, auth.Quota); len(windows) > 0 {
			reading := base
			reading.Kind, reading.Source, reading.Windows = KindReading, SourceHeaders, windows
			reading.ObservedAt = observed
			// A late header can show the window before a reset, so the usage endpoint
			// settles what contradicts the last reading.
			switch {
			case state.contradicts(reading):
				reading.Unconfirmed = true
				passive = func(endpoint []Window) []Record { return append(state.refusals(reading, endpoint), reading) }
			case !state.unread(now):
				return []Record{reading}
			default:
				passive = func(endpoint []Window) []Record {
					if endpoint != nil {
						return nil // the endpoint's reading has all of it
					}
					return []Record{reading}
				}
			}
		}
	}
	if now.Before(state.retryAt) {
		return passive(nil)
	}
	windows, errRead := p.readEndpoint(ctx, auth, base.Provider)
	if errRead != nil {
		return append(passive(nil), p.gap(base, state, now, errRead))
	}
	reading := base
	reading.Kind, reading.Source, reading.Windows = KindReading, SourceEndpoint, windows
	reading.ObservedAt = p.now()
	records = passive(windows)
	return append(append(records, state.after(records).events(reading)...), reading)
}

// readError is a failed read as the log keeps it: a short reason, never the answer
// or the URL.
type readError struct {
	reason     string
	retryAfter time.Duration
}

func (e *readError) Error() string { return "usage history: read failed: " + e.reason }

func (p *poller) gap(base Record, state *loginState, now time.Time, errRead error) Record {
	failure := &readError{reason: reasonNetwork}
	errors.As(errRead, &failure)
	gap := base
	gap.Kind, gap.Reason, gap.Failures = KindGap, failure.reason, state.failures+1
	wait := p.interval
	for i := 1; i < gap.Failures && wait < maxBackoff; i++ {
		wait *= 2
	}
	wait = max(min(wait, max(maxBackoff, p.interval)), min(failure.retryAfter, maxRetryAfter))
	gap.RetryAt = now.Add(wait)
	return gap
}

func (p *poller) readEndpoint(ctx context.Context, auth *coreauth.Auth, provider string) ([]Window, error) {
	ctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	req, errRequest := p.usageRequest(ctx, auth, provider)
	if errRequest != nil {
		return nil, errRequest
	}
	body, errSend := p.send(ctx, auth, req)
	if errSend != nil {
		return nil, errSend
	}
	var windows []Window
	var errParse error
	switch provider {
	case "claude":
		windows, errParse = parseClaudeUsage(body)
	case "codex":
		windows, errParse = parseCodexUsage(body, p.deps.now())
	default:
		windows, errParse = parseAntigravityUsage(body, p.deps.now())
	}
	switch {
	case errors.Is(errParse, errNoWindows):
		return nil, &readError{reason: reasonNoWindows}
	case errParse != nil:
		return nil, &readError{reason: reasonUnreadable}
	}
	return windows, nil
}

func (p *poller) usageRequest(ctx context.Context, auth *coreauth.Auth, provider string) (*http.Request, error) {
	var req *http.Request
	var errRequest error
	switch provider {
	case "claude":
		req, errRequest = http.NewRequestWithContext(ctx, http.MethodGet, claudeUsageURL, nil)
		if errRequest == nil {
			req.Header.Set("Anthropic-Beta", "oauth-2025-04-20")
			req.Header.Set("User-Agent", claudeUserAgent)
		}
	case "codex":
		req, errRequest = http.NewRequestWithContext(ctx, http.MethodGet, codexUsageURL, nil)
		if errRequest == nil {
			req.Header.Set("User-Agent", codexUserAgent)
			if account, _ := auth.Metadata["account_id"].(string); strings.TrimSpace(account) != "" {
				req.Header.Set("Chatgpt-Account-Id", strings.TrimSpace(account))
			}
		}
	default:
		project := coreauth.AntigravityProjectID(auth)
		if project == "" {
			return nil, &readError{reason: reasonNoProject}
		}
		// The executor replaces this token with a refreshed one when it is due.
		probe := antigravity.CloudCodeProbeRequest{AccessToken: coreauth.AntigravityAccessToken(auth), ProjectID: project}
		endpoint := strings.TrimRight(p.deps.AntigravityBaseURL(auth), "/") + antigravity.QuotaSummaryPath
		req, errRequest = probe.NewRequest(ctx, antigravity.QuotaSummaryPath, endpoint)
	}
	if errRequest != nil {
		return nil, &readError{reason: reasonNoRequest}
	}
	req.Header.Set("Accept", "application/json")
	return req, nil
}

func (p *poller) send(ctx context.Context, auth *coreauth.Auth, req *http.Request) (body []byte, err error) {
	resp, errDo := p.deps.Do(ctx, auth, req)
	if errDo != nil {
		return nil, &readError{reason: failureReason(ctx, errDo)}
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Debugf("usage history: close answer: %v", errClose)
		}
	}()
	if resp.StatusCode != http.StatusOK {
		return nil, &readError{reason: fmt.Sprintf("http_%d", resp.StatusCode), retryAfter: retryAfter(resp.Header, p.deps.now())}
	}
	body, errRead := io.ReadAll(io.LimitReader(resp.Body, maxAnswerBytes+1))
	if errRead != nil {
		return nil, &readError{reason: failureReason(ctx, errRead)}
	}
	if len(body) > maxAnswerBytes {
		return nil, &readError{reason: reasonUnreadable}
	}
	return body, nil
}

func failureReason(ctx context.Context, err error) string {
	var netErr net.Error
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
		return reasonTimeout
	}
	var status interface{ StatusCode() int }
	if errors.As(err, &status) && status.StatusCode() > 0 {
		return fmt.Sprintf("http_%d", status.StatusCode())
	}
	return reasonNetwork
}
