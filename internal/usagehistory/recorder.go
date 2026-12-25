package usagehistory

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/keybudget"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

const (
	claudeUsageURL = "https://api.anthropic.com/api/oauth/usage?cedar_ember=1&skip_spend=1"
	codexUsageURL  = "https://chatgpt.com/backend-api/wham/usage"

	claudeUserAgent = "claude-cli/2.1.351 (external, cli)"
	codexUserAgent  = "codex-tui/0.154.0 (Mac OS 26.5.2; arm64) iTerm.app/3.6.11 (codex-tui; 0.154.0)"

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

var ErrNotReady = errors.New("usage history: the log is not open")

type Settings struct {
	Dir      string
	MaxBytes int64
	Interval time.Duration
}

type Deps struct {
	Auths              func() []*coreauth.Auth
	Do                 func(ctx context.Context, auth *coreauth.Auth, req *http.Request) (*http.Response, error)
	AntigravityBaseURL func(auth *coreauth.Auth) string
	SetFreeResets      func(map[string]coreauth.FreeReset)
	SetLevels          func([]keybudget.LoginLevels)

	now  func() time.Time
	wait func(ctx context.Context, d time.Duration) bool
}

type Recorder struct {
	deps Deps

	mu          sync.Mutex
	settings    *Settings
	run         *run
	logReleased chan struct{}
}

type run struct {
	settings Settings
	cancel   context.CancelFunc
	done     chan struct{}
	store    atomic.Pointer[store]
}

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
		if r.deps.SetFreeResets != nil {
			r.deps.SetFreeResets(nil)
		}
		r.setLevels(nil)
		log.Info("usage history: off")
		return
	}
	applied := *settings
	r.settings = &applied
	ctx, cancel := context.WithCancel(context.Background())
	next := &run{settings: applied, cancel: cancel, done: make(chan struct{})}
	previous := r.logReleased
	r.run, r.logReleased = next, next.done
	log.Infof("usage history: polling every %s into %s, at most %d bytes", applied.Interval, applied.Dir, applied.MaxBytes)
	go func() {
		defer close(next.done)
		if previous != nil {
			<-previous
		}
		r.loop(ctx, next)
	}()
}

func (r *Recorder) publish(from *run, resets map[string]coreauth.FreeReset) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.run == from && r.deps.SetFreeResets != nil {
		r.deps.SetFreeResets(resets)
	}
}

func (r *Recorder) publishLevels(from *run, p *poller) {
	if r.deps.SetLevels == nil {
		return
	}
	var levels []keybudget.LoginLevels
	guarded(func() { levels = p.levels() })
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.run == from && levels != nil {
		r.setLevels(levels)
	}
}

func (r *Recorder) setLevels(levels []keybudget.LoginLevels) {
	if r.deps.SetLevels != nil {
		guarded(func() { r.deps.SetLevels(levels) })
	}
}

func guarded(do func()) {
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Errorf("usage history: handing on the levels: panic: %v", recovered)
		}
	}()
	do()
}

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

func (r *Recorder) Shutdown(ctx context.Context) error {
	if r == nil {
		return nil
	}
	r.Apply(nil)
	r.mu.Lock()
	done := r.logReleased
	r.mu.Unlock()
	if done == nil {
		return nil
	}
	select {
	case <-done:
		return nil
	default:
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

	r.publish(current, p.freeResets())
	r.publishLevels(current, p)

	next := r.deps.now().Add(startDelay)
	if due := p.lastAttempt().Add(p.interval); due.After(next) && due.Before(next.Add(p.interval)) {
		next = due
	}
	for r.deps.wait(ctx, next.Sub(r.deps.now())) {
		started := r.deps.now()
		p.poll(ctx)
		r.publish(current, p.freeResets())
		r.publishLevels(current, p)
		next = started.Add(p.interval)
	}
}

type poller struct {
	deps     Deps
	interval time.Duration
	store    *store
	logins   map[string]*loginState
	failing  bool
}

func (p *poller) now() time.Time { return p.deps.now().UTC().Truncate(time.Second) }

func (p *poller) replay(rec Record) { p.state(rec).advance(rec) }

func (p *poller) state(rec Record) *loginState {
	state := p.logins[rec.loginKey()]
	if state == nil {
		state = &loginState{}
		p.logins[rec.loginKey()] = state
	}
	return state
}

func (p *poller) freeResets() map[string]coreauth.FreeReset {
	out := make(map[string]coreauth.FreeReset)
	for _, auth := range p.pollable() {
		base := baseRecord(auth)
		if state := p.logins[base.loginKey()]; state != nil && state.readWithFreeResets != nil && state.readWithFreeResets.Login == base.Login {
			out[auth.ID] = coreauth.FreeReset{ReadAt: state.readWithFreeResets.ObservedAt, Until: state.readWithFreeResets.FreeResetsUntil}
		}
	}
	return out
}

func (p *poller) levels() []keybudget.LoginLevels {
	out := []keybudget.LoginLevels{}
	for _, auth := range p.deps.Auths() {
		if !subscription(auth) {
			continue
		}
		base := baseRecord(auth)
		login := keybudget.LoginLevels{AuthID: auth.ID, Index: base.Auth, Provider: base.Provider, Masked: maskedLogin(base)}
		if state := p.logins[base.loginKey()]; state != nil {
			if state.meters.login == base.Login {
				state.meters.fill(&login)
			}
			if free := state.readWithFreeResets; free != nil && free.Login == base.Login {
				login.FreeResetsKnown, login.FreeResets, login.FreeUntil = true, *free.FreeResets, free.FreeResetsUntil
			}
		}
		out = append(out, login)
	}
	slices.SortFunc(out, func(a, b keybudget.LoginLevels) int {
		return cmp.Or(cmp.Compare(a.Provider, b.Provider), cmp.Compare(a.Index, b.Index))
	})
	return out
}

func (p *poller) pollable() []*coreauth.Auth {
	return slices.DeleteFunc(p.deps.Auths(), func(auth *coreauth.Auth) bool { return !pollable(auth) })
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

func (p *poller) poll(ctx context.Context) {
	now := p.now()
	auths := p.pollable()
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
	if readsWereCutOff := ctx.Err() != nil; readsWereCutOff {
		return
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
			for _, rec := range records {
				p.state(rec).note(rec)
			}
			continue
		}
		p.failing = false
		for _, rec := range records {
			p.replay(rec)
		}
	}
}

func pollable(auth *coreauth.Auth) bool {
	return subscription(auth) && !auth.Disabled && auth.Status != coreauth.StatusDisabled
}

func subscription(auth *coreauth.Auth) bool {
	if auth == nil || auth.AuthKind() != coreauth.AuthKindOAuth {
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

func baseRecord(auth *coreauth.Auth) Record {
	base := Record{Provider: providerOf(auth), Auth: auth.EnsureIndex()}
	base.Login = base.Auth
	if kind, account := auth.AccountInfo(); kind == "oauth" && account != "" && len(account) <= maxLoginLength {
		base.Login = account
	}
	return base
}

func maskedLogin(base Record) string {
	if base.Login == base.Auth {
		return base.Auth
	}
	first, domain := "", ""
	if at := strings.LastIndexByte(base.Login, '@'); at >= 0 {
		domain = base.Login[at:]
	}
	for _, letter := range base.Login {
		if letter != '@' {
			first = string(letter)
		}
		break
	}
	return first + "…" + domain
}

func (p *poller) readLogin(ctx context.Context, auth *coreauth.Auth, now time.Time) (records []Record) {
	base := baseRecord(auth)
	base.At = now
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

	fromHeaders := func([]Window) []Record { return nil }
	observed := auth.Quota.ObservedAt.UTC().Truncate(time.Second)
	if observed.After(state.observedAt) && !observed.After(now) && now.Sub(observed) <= p.interval {
		if windows := windowsFromSignals(base.Provider, auth.Quota); len(windows) > 0 {
			reading := base
			reading.Kind, reading.Source, reading.Windows = KindReading, SourceHeaders, windows
			reading.ObservedAt = observed
			switch {
			case state.contradicts(reading):
				reading.Unconfirmed = true
				fromHeaders = func(endpoint []Window) []Record { return append(state.refusals(reading, endpoint), reading) }
			case !state.needsEndpoint(now, p.interval):
				return []Record{reading}
			default:
				fromHeaders = func(endpoint []Window) []Record {
					if endpointAnswered := endpoint != nil; endpointAnswered {
						return nil
					}
					return []Record{reading}
				}
			}
		}
	}
	if now.Before(state.retryAt) {
		return fromHeaders(nil)
	}
	answer, errRead := p.readEndpoint(ctx, auth, base.Provider)
	if errRead != nil {
		return append(fromHeaders(nil), p.gap(base, state, now, errRead))
	}
	reading := base
	reading.Kind, reading.Source, reading.Windows = KindReading, SourceEndpoint, answer.windows
	reading.FreeResets, reading.FreeResetsUntil = answer.freeResets.count, answer.freeResets.until
	reading.ObservedAt = p.now()
	records = fromHeaders(answer.windows)
	return append(append(records, state.after(records).events(reading)...), reading)
}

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

func (p *poller) readEndpoint(ctx context.Context, auth *coreauth.Auth, provider string) (usageAnswer, error) {
	ctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	req, errRequest := p.usageRequest(ctx, auth, provider)
	if errRequest != nil {
		return usageAnswer{}, errRequest
	}
	body, errSend := p.send(ctx, auth, req)
	if errSend != nil {
		return usageAnswer{}, errSend
	}
	parse := parseAntigravityUsage
	switch provider {
	case "claude":
		parse = parseClaudeUsage
	case "codex":
		parse = parseCodexUsage
	}
	answer, errParse := parse(body, p.deps.now())
	switch {
	case errors.Is(errParse, errNoWindows):
		return usageAnswer{}, &readError{reason: reasonNoWindows}
	case errParse != nil:
		return usageAnswer{}, &readError{reason: reasonUnreadable}
	}
	return answer, nil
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
