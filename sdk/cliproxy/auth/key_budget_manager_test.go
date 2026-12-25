package auth

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const budgetModel = "claude-opus-5-5"

type managerBudget struct {
	mu        sync.Mutex
	withheld  []string
	providers []string
	whole     bool
	holds     []string
	panics    bool
	asked     [][]string
	models    []string

	open     sync.WaitGroup
	admitted atomic.Int64
	ended    atomic.Int64
}

func budgetDenial(provider string) *BudgetDenied {
	return &BudgetDenied{Key: "swarm", Provider: provider, Reason: BudgetReasonPace, RetryAt: time.Now().Add(time.Hour)}
}

func (b *managerBudget) Admit(_, askedModel string, providers []string, _ time.Time) (View, *BudgetDenied) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.asked = append(b.asked, providers)
	b.models = append(b.models, askedModel)
	if b.panics {
		panic("the budget is broken")
	}
	if b.whole {
		return View{}, budgetDenial(providers[0])
	}
	b.open.Add(1)
	b.admitted.Add(1)
	view := NewView(make(map[string]*BudgetDenied), func() {
		b.ended.Add(1)
		b.open.Done()
	})
	for _, id := range b.withheld {
		view.Withheld[id] = budgetDenial("claude")
	}
	if len(b.providers) > 0 {
		view.RefusedProviders = make(map[string]*BudgetDenied)
	}
	for _, provider := range b.providers {
		view.RefusedProviders[provider] = budgetDenial(provider)
	}
	return view, nil
}

func (b *managerBudget) Release(view View) { view.End() }

func (b *managerBudget) HoldsInForce(provider string, _ time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Contains(b.holds, provider)
}

func (b *managerBudget) withhold(ids ...string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.withheld = ids
}

func (b *managerBudget) wantNothingReserved(t *testing.T) {
	t.Helper()
	b.open.Wait()
	if b.admitted.Load() != b.ended.Load() {
		t.Fatalf("%d reservations, %d ended", b.admitted.Load(), b.ended.Load())
	}
}

type budgetPath struct {
	name    string
	route   []string
	prepare func(*modelRouteTest)
	request func() (cliproxyexecutor.Request, cliproxyexecutor.Options)
	call    func(*modelRouteTest, cliproxyexecutor.Request, cliproxyexecutor.Options) (string, error)
}

type selectorOfAnotherKind struct{ *FillFirstSelector }

func withSelector(selector Selector) func(*modelRouteTest) {
	return func(r *modelRouteTest) {
		r.manager.SetSelector(selector)
		if affinity, ok := selector.(*SessionAffinitySelector); ok {
			r.t.Cleanup(affinity.Stop)
		}
	}
}

func executeOnClaude(r *modelRouteTest, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (string, error) {
	_, err := r.manager.Execute(context.Background(), []string{"claude"}, req, opts)
	return r.lastLogin(), err
}

func streamOnClaude(r *modelRouteTest, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (string, error) {
	opts.Stream = true
	err := executeStreamToResult(context.Background(), r.manager, req, opts)
	return r.lastLogin(), err
}

func (r *modelRouteTest) lastLogin() string {
	if len(r.calls) == 0 {
		return ""
	}
	login, _, _ := strings.Cut(r.calls[len(r.calls)-1], "@")
	return login
}

func selectedLogin(auth *Auth, err error) (string, error) {
	if err != nil {
		return "", err
	}
	return auth.ID, nil
}

func budgetPaths() []budgetPath {
	plain := func() (cliproxyexecutor.Request, cliproxyexecutor.Options) {
		return cliproxyexecutor.Request{Model: budgetModel}, cliproxyexecutor.Options{}
	}
	inSession := func() (cliproxyexecutor.Request, cliproxyexecutor.Options) {
		return cliproxyexecutor.Request{Model: budgetModel}, cliproxyexecutor.Options{Headers: http.Header{"X-Session-Id": {"one-session"}}}
	}
	bothLow := func(r *modelRouteTest) {
		for _, id := range []string{"a", "b"} {
			auth, _ := r.manager.GetByID(id)
			auth.Quota = observedModelQuota("claude", time.Now(), map[string]string{"anthropic-ratelimit-unified-5h-utilization": "0.98"})
			if _, err := r.manager.Update(WithSkipPersist(context.Background()), auth); err != nil {
				r.t.Fatal(err)
			}
		}
	}
	paths := []budgetPath{
		{name: "routed", route: []string{budgetModel}, request: plain},
		{name: "routed, every login low", route: []string{budgetModel}, prepare: bothLow, request: plain},
		{name: "no route", request: plain},
		{name: "round robin", prepare: withSelector(&RoundRobinSelector{}), request: plain},
		{name: "weighted round robin", prepare: withSelector(&WeightedRoundRobinSelector{}), request: plain},
		{name: "a selector the scheduler doesn't know", prepare: withSelector(selectorOfAnotherKind{&FillFirstSelector{}}), request: plain},
		{name: "session affinity", prepare: withSelector(NewSessionAffinitySelector(&FillFirstSelector{})), request: inSession},
		{name: "session affinity, routed", route: []string{budgetModel}, prepare: withSelector(NewSessionAffinitySelector(&FillFirstSelector{})), request: inSession},
	}
	var all []budgetPath
	for _, path := range paths {
		for _, how := range []struct {
			name string
			call func(*modelRouteTest, cliproxyexecutor.Request, cliproxyexecutor.Options) (string, error)
		}{{"execute", executeOnClaude}, {"stream", streamOnClaude}} {
			path.call = how.call
			named := path
			named.name += ", " + how.name
			all = append(all, named)
		}
	}
	return append(all,
		budgetPath{name: "SelectAuth", request: plain, call: func(r *modelRouteTest, _ cliproxyexecutor.Request, opts cliproxyexecutor.Options) (string, error) {
			return selectedLogin(r.manager.SelectAuth(context.Background(), "claude", budgetModel, opts))
		}},
		budgetPath{name: "SelectAuthExcluding", request: plain, call: func(r *modelRouteTest, _ cliproxyexecutor.Request, opts cliproxyexecutor.Options) (string, error) {
			return selectedLogin(r.manager.SelectAuthExcluding(context.Background(), "claude", budgetModel, opts, map[string]struct{}{"elsewhere": {}}))
		}},
		budgetPath{name: "SelectAuthByKind", request: plain, call: func(r *modelRouteTest, _ cliproxyexecutor.Request, opts cliproxyexecutor.Options) (string, error) {
			return selectedLogin(r.manager.SelectAuthByKind(context.Background(), "claude", "", AuthKindOAuth, opts))
		}},
	)
}

func newBudgetTest(t *testing.T, route ...string) (*modelRouteTest, *managerBudget) {
	t.Helper()
	source := "a-model-nobody-asks-for"
	if len(route) > 0 {
		source, route = route[0], route[1:]
	}
	r := newModelRouteTest(t, source, route...)
	r.manager.SetRetryConfig(3, 24*time.Hour, 0)
	for _, id := range []string{"a", "b"} {
		r.add(&Auth{ID: id, Provider: "claude", Status: StatusActive, Attributes: map[string]string{AttributeAuthKind: AuthKindOAuth}}, budgetModel)
	}
	budget := &managerBudget{}
	r.manager.SetKeyBudget(budget)
	return r, budget
}

func (r *modelRouteTest) logins() map[string]*Auth {
	logins := make(map[string]*Auth)
	for _, auth := range r.manager.List() {
		logins[auth.ID] = auth
	}
	return logins
}

func wantDenial(t *testing.T, err error) {
	t.Helper()
	if _, ok := errors.AsType[*BudgetDenied](err); !ok {
		t.Fatalf("error = %v, want the budget's refusal", err)
	}
}

func TestEveryPathToALoginObeysTheBudget(t *testing.T) {
	for _, path := range budgetPaths() {
		t.Run(path.name, func(t *testing.T) {
			r, budget := newBudgetTest(t, path.route...)
			if path.prepare != nil {
				path.prepare(r)
			}
			try := func() (string, error) {
				r.calls = nil
				req, opts := path.request()
				return path.call(r, req, opts)
			}
			for range 4 {
				if login, err := try(); err != nil || login == "" {
					t.Fatalf("nothing withheld: login %q, error %v", login, err)
				}
			}
			for _, withheld := range []string{"a", "b"} {
				open := map[string]string{"a": "b", "b": "a"}[withheld]
				budget.withhold(withheld)
				for range 4 {
					if login, err := try(); err != nil || login != open {
						t.Fatalf("%s withheld: login %q, error %v", withheld, login, err)
					}
				}
			}

			budget.withhold("a", "b")
			before := r.logins()
			asked := len(budget.asked)
			login, err := try()
			wantDenial(t, err)
			if login != "" || len(r.calls) != 0 {
				t.Fatalf("a refused call reached %q, calls %v", login, r.calls)
			}
			if len(budget.asked) != asked+1 {
				t.Errorf("the refusal was tried again: %d times", len(budget.asked)-asked)
			}
			if after := r.logins(); !reflect.DeepEqual(before, after) {
				t.Errorf("the refusal left its mark on a login")
			}

			budget.withhold()
			if login, err = try(); err != nil || login == "" {
				t.Fatalf("open again: login %q, error %v", login, err)
			}
			budget.wantNothingReserved(t)
		})
	}
}

func TestARefusalOfTheWholeRequestNeverPicksALogin(t *testing.T) {
	for _, path := range budgetPaths() {
		t.Run(path.name, func(t *testing.T) {
			r, budget := newBudgetTest(t, path.route...)
			if path.prepare != nil {
				path.prepare(r)
			}
			budget.whole = true
			before := r.logins()
			req, opts := path.request()
			_, err := path.call(r, req, opts)
			wantDenial(t, err)
			r.wantCalls()
			if len(budget.asked) != 1 || !reflect.DeepEqual(before, r.logins()) {
				t.Errorf("asked %d times, or a login changed", len(budget.asked))
			}
		})
	}
}

func TestAPinnedLoginThatIsWithheldIsRefused(t *testing.T) {
	for name, call := range map[string]func(*modelRouteTest, cliproxyexecutor.Request, cliproxyexecutor.Options) (string, error){
		"execute": executeOnClaude, "stream": streamOnClaude,
	} {
		t.Run(name, func(t *testing.T) {
			r, budget := newBudgetTest(t)
			pinned := func() cliproxyexecutor.Options {
				return cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.PinnedAuthMetadataKey: "a"}}
			}
			budget.withhold("b")
			if login, err := call(r, cliproxyexecutor.Request{Model: budgetModel}, pinned()); err != nil || login != "a" {
				t.Fatalf("login %q, error %v", login, err)
			}
			r.calls = nil
			budget.withhold("a")
			_, err := call(r, cliproxyexecutor.Request{Model: budgetModel}, pinned())
			wantDenial(t, err)
			r.wantCalls()
			budget.wantNothingReserved(t)
		})
	}
}

func TestAClaudeThreadWhoseLoginIsWithheld(t *testing.T) {
	for name, call := range map[string]func(*modelRouteTest, cliproxyexecutor.Request, cliproxyexecutor.Options) (string, error){
		"execute": executeOnClaude, "stream": streamOnClaude,
	} {
		t.Run(name, func(t *testing.T) {
			r, budget := newBudgetTest(t)
			caller, message := t.Name(), "msg_of_"+strings.ReplaceAll(t.Name(), "/", "_")
			next := func() (cliproxyexecutor.Request, cliproxyexecutor.Options) {
				body := []byte(`{"model":"` + budgetModel + `","thread":{"type":"continue","previous_message_id":"` + message + `"},"messages":[{"role":"user","content":"next"}]}`)
				return cliproxyexecutor.Request{Model: budgetModel, Payload: body}, cliproxyexecutor.Options{
					SourceFormat: sdktranslator.FormatClaude, OriginalRequest: body,
					Metadata: map[string]any{cliproxyexecutor.CallerScopeMetadataKey: caller},
				}
			}
			_, opts := next()
			cliproxysession.RememberClaudeThreadAuth(cliproxysession.ClaudeThreadCallerScope("", opts.Metadata), message, "a")

			budget.withhold("b")
			req, opts := next()
			if login, err := call(r, req, opts); err != nil || login != "a" {
				t.Fatalf("its own login is open: login %q, error %v", login, err)
			}
			r.calls = nil

			budget.withhold("a")
			req, opts = next()
			_, err := call(r, req, opts)
			if !clienterror.IsClaudeThreadNotFound(statusCodeFromError(err), err) {
				t.Fatalf("another login is open, so the client must send the whole thread: %v", err)
			}
			r.wantCalls()

			budget.withhold("a", "b")
			req, opts = next()
			_, err = call(r, req, opts)
			wantDenial(t, err)
			r.wantCalls()
			budget.wantNothingReserved(t)
		})
	}
}

func TestASessionThatNeverRebindsIsNotMovedByTheBudget(t *testing.T) {
	r, budget := newBudgetTest(t)
	withSelector(NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{
		Fallback: &FillFirstSelector{}, TTL: time.Hour, RebindOn: SessionAffinityRebindOnNever,
	}))(r)
	call := func() (string, error) {
		r.calls = nil
		return executeOnClaude(r, cliproxyexecutor.Request{Model: budgetModel}, cliproxyexecutor.Options{Headers: http.Header{"X-Session-Id": {"stays"}}})
	}
	bound, err := call()
	if err != nil {
		t.Fatal(err)
	}
	budget.withhold(bound)
	if login, err := call(); err == nil || login != "" {
		t.Fatalf("login %q, error %v", login, err)
	}
	budget.withhold()
	if login, err := call(); err != nil || login != bound {
		t.Fatalf("login %q, error %v, want %s again", login, err, bound)
	}
	budget.wantNothingReserved(t)
}

func TestAlphaSearchObeysTheBudget(t *testing.T) {
	r, budget := newBudgetTest(t)
	r.add(&Auth{ID: "searches", Provider: "codex", Status: StatusActive, Attributes: map[string]string{AttributeAuthKind: AuthKindOAuth}}, "gpt-6.3-astra")
	search := func() (string, error) {
		return selectedLogin(r.manager.SelectAuthWithCredentialPolicy(context.Background(), "codex", "", CredentialPolicyCodexAlphaSearchV1, cliproxyexecutor.Options{}))
	}
	if login, err := search(); err != nil || login != "searches" {
		t.Fatalf("login %q, error %v", login, err)
	}
	budget.withhold("searches")
	_, err := search()
	wantDenial(t, err)
}

func TestAntigravityCreditsObeyTheBudget(t *testing.T) {
	const model = "claude-sonnet-4-6"
	r, _ := newBudgetTest(t)
	for _, id := range []string{"credits-a", "credits-b"} {
		r.login(id, "antigravity", model)
		SetAntigravityCreditsHint(id, AntigravityCreditsHint{Known: true, Available: true, UpdatedAt: time.Now()})
	}
	found := func(withheld ...string) []string {
		view := NewView(make(map[string]*BudgetDenied), nil)
		for _, id := range withheld {
			view.Withheld[id] = budgetDenial("antigravity")
		}
		ctx := context.WithValue(context.Background(), budgetViewContextKey{}, &view)
		candidates, err := r.manager.findAllAntigravityCreditsCandidateAuths(ctx, model, cliproxyexecutor.Options{})
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, candidate := range candidates {
			ids = append(ids, candidate.auth.ID)
		}
		slices.Sort(ids)
		return ids
	}
	if got := found(); !slices.Equal(got, []string{"credits-a", "credits-b"}) {
		t.Fatalf("nothing withheld: %v", got)
	}
	if got := found("credits-a"); !slices.Equal(got, []string{"credits-b"}) {
		t.Errorf("one withheld: %v", got)
	}
	if got := found("credits-a", "credits-b"); len(got) != 0 {
		t.Errorf("both withheld: %v", got)
	}
}

func TestTheBudgetHearsTheModelTheClientAskedFor(t *testing.T) {
	const asked, routedTo = "as-the-client-wrote-it", "a-model-of-the-route"
	r, budget := newBudgetTest(t, asked, budgetModel)
	const outermost = "what-the-client-asked-first"
	ctx := context.Background()
	outer := WithBudgetModel(ctx, outermost)
	req := cliproxyexecutor.Request{Model: routedTo}
	opts := cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.RequestedModelMetadataKey: asked}}
	budget.whole = true
	for _, call := range []struct {
		name, want string
		call       func() error
	}{
		{"execute", asked, func() error { _, err := r.manager.Execute(ctx, []string{"claude"}, req, opts); return err }},
		{"stream", asked, func() error { _, err := r.manager.ExecuteStream(ctx, []string{"claude"}, req, opts); return err }},
		{"execute within another call", outermost, func() error { _, err := r.manager.Execute(outer, []string{"claude"}, req, opts); return err }},
		{"a selection within another call", outermost, func() error {
			_, err := r.manager.SelectAuth(WithBudgetModel(outer, asked), "claude", budgetModel, cliproxyexecutor.Options{})
			return err
		}},
		{"execute for a call that names no model", "", func() error {
			_, err := r.manager.Execute(WithBudgetModel(ctx, ""), []string{"claude"}, req, opts)
			return err
		}},
		{"execute without the client's words", routedTo, func() error {
			_, err := r.manager.Execute(context.Background(), []string{"claude"}, req, cliproxyexecutor.Options{})
			return err
		}},
		{"a selection", asked, func() error {
			_, err := r.manager.SelectAuth(WithBudgetModel(context.Background(), asked), "claude", budgetModel, cliproxyexecutor.Options{})
			return err
		}},
		{"a selection whose caller names no model", "", func() error {
			_, err := r.manager.SelectAuth(context.Background(), "claude", budgetModel, cliproxyexecutor.Options{})
			return err
		}},
		{"a plugin executor", asked, func() error {
			return r.manager.AdmitPluginExecutor(WithBudgetModel(nil, asked), "some-plugin")
		}},
	} {
		budget.models = nil
		wantDenial(t, call.call())
		if !reflect.DeepEqual(budget.models, []string{call.want}) {
			t.Errorf("%s: %q, want %q", call.name, budget.models, call.want)
		}
	}
}

func TestAPluginExecutorAsksTheBudget(t *testing.T) {
	r, budget := newBudgetTest(t)
	if err := r.manager.AdmitPluginExecutor(context.Background(), "some-plugin"); err != nil {
		t.Fatal(err)
	}
	budget.wantNothingReserved(t)
	budget.whole = true
	wantDenial(t, r.manager.AdmitPluginExecutor(context.Background(), "some-plugin"))
	if !reflect.DeepEqual(budget.asked, [][]string{{"some-plugin"}, {"some-plugin"}}) {
		t.Errorf("asked for %v", budget.asked)
	}
}

func TestEveryCallerThatPicksALoginWritesTheRefusal(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	picks := regexp.MustCompile(`\.SelectAuth\w*\(`)
	var callers []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() && strings.HasPrefix(entry.Name(), ".") && path != root {
			return filepath.SkipDir
		}
		if entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		source, err := os.ReadFile(path)
		if err != nil || !picks.Match(source) {
			return err
		}
		relative, err := filepath.Rel(root, path)
		callers = append(callers, filepath.ToSlash(relative))
		if !strings.HasPrefix(filepath.ToSlash(relative), "sdk/cliproxy/auth/") && !strings.Contains(string(source), "WriteGatewayRefusal(") {
			t.Errorf("%s picks a login and never writes the budget's refusal", relative)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(callers)
	want := []string{
		"internal/api/server_routes.go",
		"internal/client/codex/live/live.go",
		"internal/client/musecode/relay.go",
		"sdk/cliproxy/auth/conductor_selection.go",
	}
	if !slices.Equal(callers, want) {
		t.Errorf("logins are picked in %v, tested in %v: a new caller needs a budget test of its own", callers, want)
	}
}

func TestARouteGoesOnToTheNextOpenProvider(t *testing.T) {
	const fallback = "gpt-6.3-astra"
	for name, refuse := range map[string]func(*managerBudget){
		"every login withheld": func(b *managerBudget) { b.withhold("a", "b") },
		"the provider refused": func(b *managerBudget) { b.providers = []string{"claude"} },
	} {
		for how, call := range map[string]func(*modelRouteTest, cliproxyexecutor.Request, cliproxyexecutor.Options) (string, error){
			"execute": executeOnClaude, "stream": streamOnClaude,
		} {
			t.Run(name+", "+how, func(t *testing.T) {
				r, budget := newBudgetTest(t, budgetModel, fallback)
				r.login("next", "codex", fallback)
				refuse(budget)
				before := r.logins()
				if login, err := call(r, cliproxyexecutor.Request{Model: budgetModel}, cliproxyexecutor.Options{}); err != nil || login != "next" {
					t.Fatalf("login %q, error %v", login, err)
				}
				r.wantCalls("next@" + fallback)
				if !reflect.DeepEqual(budget.asked, [][]string{{"claude", "codex"}}) {
					t.Errorf("asked for %v", budget.asked)
				}
				after := r.logins()
				if !reflect.DeepEqual(before["a"], after["a"]) || !reflect.DeepEqual(before["b"], after["b"]) {
					t.Errorf("a refused login changed")
				}
				budget.wantNothingReserved(t)
			})
		}
	}
}

func TestWhichErrorARouteEndsWith(t *testing.T) {
	const fallback = "gpt-6.3-astra"
	for _, tc := range []struct {
		name       string
		nextFails  error
		nextIs     string
		wantStatus int
		wantDenied bool
	}{
		{name: "the next provider has no login", nextIs: "absent", wantDenied: true, wantStatus: http.StatusTooManyRequests},
		{name: "the next provider is out of quota", nextFails: modelRouteQuotaError(), wantStatus: http.StatusTooManyRequests},
		{name: "the next provider breaks", nextFails: &Error{HTTPStatus: http.StatusBadGateway, Message: "broken"}, wantStatus: http.StatusBadGateway},
	} {
		for how, call := range map[string]func(*modelRouteTest, cliproxyexecutor.Request, cliproxyexecutor.Options) (string, error){
			"execute": executeOnClaude, "stream": streamOnClaude,
		} {
			t.Run(tc.name+", "+how, func(t *testing.T) {
				r, budget := newBudgetTest(t, budgetModel, fallback)
				if tc.nextIs != "absent" {
					r.login("next", "codex", fallback)
					r.fail["next"] = tc.nextFails
				}
				r.manager.SetRetryConfig(0, 0, 0)
				budget.withhold("a", "b")
				_, err := call(r, cliproxyexecutor.Request{Model: budgetModel}, cliproxyexecutor.Options{})
				_, denied := errors.AsType[*BudgetDenied](err)
				if denied != tc.wantDenied || statusCodeFromError(err) != tc.wantStatus {
					t.Fatalf("error = %v (status %d)", err, statusCodeFromError(err))
				}
				budget.wantNothingReserved(t)
			})
		}
	}
}

func TestAnUpstreamErrorIsNeverReplacedByTheRefusal(t *testing.T) {
	for how, call := range map[string]func(*modelRouteTest, cliproxyexecutor.Request, cliproxyexecutor.Options) (string, error){
		"execute": executeOnClaude, "stream": streamOnClaude,
	} {
		for _, routed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, routed %t", how, routed), func(t *testing.T) {
				var route []string
				if routed {
					route = []string{budgetModel}
				}
				r, budget := newBudgetTest(t, route...)
				r.manager.SetRetryConfig(0, 0, 0)
				budget.withhold("b")
				r.fail["a"] = &Error{HTTPStatus: http.StatusBadGateway, Message: "upstream broke"}
				_, err := call(r, cliproxyexecutor.Request{Model: budgetModel}, cliproxyexecutor.Options{})
				if statusCodeFromError(err) != http.StatusBadGateway {
					t.Fatalf("error = %v", err)
				}
				budget.wantNothingReserved(t)
			})
		}
	}
}

func TestOtherLoginsCoolingDownKeepTodaysError(t *testing.T) {
	r, budget := newBudgetTest(t)
	r.manager.SetRetryConfig(0, 0, 0)
	r.fail["b"] = &Error{HTTPStatus: http.StatusTooManyRequests, Message: "rate limited"}
	budget.withhold("a")
	if _, err := executeOnClaude(r, cliproxyexecutor.Request{Model: budgetModel}, cliproxyexecutor.Options{}); statusCodeFromError(err) != http.StatusTooManyRequests {
		t.Fatalf("error = %v", err)
	}
	budget.withhold("a")
	_, err := executeOnClaude(r, cliproxyexecutor.Request{Model: budgetModel}, cliproxyexecutor.Options{})
	if _, denied := errors.AsType[*BudgetDenied](err); denied || err == nil {
		t.Fatalf("b is open for this key and only cools down: %v", err)
	}
}

func TestARequestKeepsTheAnswerItEnteredWith(t *testing.T) {
	const second, third = "gpt-6.3-astra", "gemini-4-neon"
	for how, call := range map[string]func(*modelRouteTest, cliproxyexecutor.Request, cliproxyexecutor.Options) (string, error){
		"execute": executeOnClaude, "stream": streamOnClaude,
	} {
		for flipAt := range 3 {
			t.Run(fmt.Sprintf("%s, flips at call %d", how, flipAt), func(t *testing.T) {
				r, budget := newBudgetTest(t, budgetModel, second, third)
				r.login("next", "codex", second)
				r.login("last", "gemini", third)
				r.manager.SetRetryConfig(0, 0, 0)
				for _, id := range []string{"a", "b", "next"} {
					r.fail[id] = modelRouteQuotaError()
				}
				r.before = func(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) {
					if len(r.calls) == flipAt+1 {
						budget.withhold("a", "b", "next", "last")
					}
				}
				if login, err := call(r, cliproxyexecutor.Request{Model: budgetModel}, cliproxyexecutor.Options{}); err != nil || login != "last" {
					t.Fatalf("login %q, error %v", login, err)
				}
				r.wantCalls("a@"+budgetModel, "b@"+budgetModel, "next@"+second, "last@"+third)
				if len(budget.asked) != 1 {
					t.Errorf("asked %d times", len(budget.asked))
				}
				budget.wantNothingReserved(t)
			})
		}
	}
}

func TestTheReserveGivesWayWhereHoldsAreInForce(t *testing.T) {
	const fallback = "gpt-6.3-astra"
	r, budget := newBudgetTest(t, budgetModel, fallback)
	r.login("next", "codex", fallback)
	for _, id := range []string{"a", "b"} {
		auth, _ := r.manager.GetByID(id)
		auth.Quota = observedModelQuota("claude", time.Now(), map[string]string{"anthropic-ratelimit-unified-7d-utilization": "0.97"})
		if _, err := r.manager.Update(WithSkipPersist(context.Background()), auth); err != nil {
			t.Fatal(err)
		}
	}
	for _, step := range []struct {
		name  string
		holds []string
		want  string
	}{
		{"no holds", nil, "next@" + fallback},
		{"holds on the other provider", []string{"codex"}, "next@" + fallback},
		{"holds on this provider", []string{"claude"}, "a@" + budgetModel},
		{"the holds end", nil, "next@" + fallback},
	} {
		budget.holds = step.holds
		r.execute(budgetModel, "claude")
		t.Log(step.name)
		r.wantCalls(step.want)
	}
	budget.holds = []string{"claude"}
	r.manager.SetKeyBudget(nil)
	r.execute(budgetModel, "claude")
	r.wantCalls("next@" + fallback)
}

func TestABudgetThatAllowsEverythingChangesNoPick(t *testing.T) {
	const fallback = "gpt-6.3-astra"
	selectors := []func() Selector{
		func() Selector { return &FillFirstSelector{} },
		func() Selector { return &RoundRobinSelector{} },
		func() Selector { return &WeightedRoundRobinSelector{} },
	}
	type outcome struct {
		calls  []string
		status int
	}
	run := func(t *testing.T, seed uint64, budget KeyBudget) (outcomes []outcome) {
		random := rand.New(rand.NewPCG(seed, 1))
		r := newModelRouteTest(t, budgetModel, fallback)
		r.manager.SetRetryConfig(0, 0, 0)
		r.manager.SetSelector(selectors[random.IntN(len(selectors))]())
		r.manager.SetKeyBudget(budget)
		for i := range 6 {
			provider, model, header := "claude", budgetModel, "anthropic-ratelimit-unified-5h-utilization"
			used := fmt.Sprintf("%.2f", random.Float64())
			if i >= 3 {
				provider, model, header = "codex", fallback, "x-codex-primary-used-percent"
				used = fmt.Sprint(random.IntN(100))
			}
			id := fmt.Sprintf("%s-%d", provider, i)
			r.add(&Auth{
				ID: id, Provider: provider, Status: StatusActive, Disabled: random.IntN(5) == 0,
				Attributes: map[string]string{"priority": fmt.Sprint(random.IntN(2)), AttributeWeight: fmt.Sprint(1 + random.IntN(3))},
				Quota:      observedModelQuota(provider, time.Now(), map[string]string{header: used}),
			}, model)
			switch random.IntN(6) {
			case 0:
				r.fail[id] = modelRouteQuotaError()
			case 1:
				r.fail[id] = &Error{HTTPStatus: http.StatusBadGateway, Message: "broken"}
			}
		}
		for i := range 5 {
			call := executeOnClaude
			if i%2 == 1 {
				call = streamOnClaude
			}
			_, err := call(r, cliproxyexecutor.Request{Model: budgetModel}, cliproxyexecutor.Options{})
			outcomes = append(outcomes, outcome{slices.Clone(r.calls), statusCodeFromError(err)})
			r.calls = nil
		}
		return outcomes
	}
	for seed := range uint64(150) {
		var none, open []outcome
		t.Run(fmt.Sprintf("%d without a budget", seed), func(t *testing.T) { none = run(t, seed, nil) })
		t.Run(fmt.Sprintf("%d with an open one", seed), func(t *testing.T) { open = run(t, seed, &managerBudget{}) })
		if !reflect.DeepEqual(none, open) {
			t.Fatalf("seed %d:\nwithout a budget %v\nwith an open one %v", seed, none, open)
		}
	}
}

type selectorThatPanics struct{ *FillFirstSelector }

func (selectorThatPanics) Pick(context.Context, string, string, cliproxyexecutor.Options, []*Auth) (*Auth, error) {
	panic("the selector broke")
}

func TestASelectionThatPanicsKeepsNoReservation(t *testing.T) {
	r, budget := newBudgetTest(t)
	r.manager.SetSelector(selectorThatPanics{&FillFirstSelector{}})
	func() {
		defer func() {
			if recover() == nil {
				t.Error("nothing panicked, so this proves nothing")
			}
		}()
		_, _ = r.manager.SelectAuth(context.Background(), "claude", budgetModel, cliproxyexecutor.Options{})
	}()
	if admitted, ended := budget.admitted.Load(), budget.ended.Load(); admitted != 1 || ended != 1 {
		t.Errorf("%d reservations, %d ended", admitted, ended)
	}
}

func TestABudgetThatPanicsServes(t *testing.T) {
	for _, path := range budgetPaths() {
		t.Run(path.name, func(t *testing.T) {
			r, budget := newBudgetTest(t, path.route...)
			if path.prepare != nil {
				path.prepare(r)
			}
			budget.panics = true
			req, opts := path.request()
			if login, err := path.call(r, req, opts); err != nil || login == "" {
				t.Fatalf("login %q, error %v", login, err)
			}
		})
	}
}

func TestEveryReservationEnds(t *testing.T) {
	r, budget := newBudgetTest(t)
	executor := &budgetSoakExecutor{claudeThreadTestExecutor{}}
	outcomes := []string{"served", "fails", "panics", "disconnects", "unread", "refused"}
	executor.executeFunc = func(ctx context.Context, _ *Auth, req cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
		switch string(req.Payload) {
		case "fails":
			return cliproxyexecutor.Response{}, &Error{HTTPStatus: http.StatusBadRequest, Message: "bad"}
		case "panics":
			panic("the executor broke")
		case "disconnects", "unread":
			<-ctx.Done()
			return cliproxyexecutor.Response{}, ctx.Err()
		}
		return cliproxyexecutor.Response{Payload: []byte("ok")}, nil
	}
	executor.streamFunc = func(ctx context.Context, _ *Auth, req cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
		if string(req.Payload) == "panics" {
			panic("the executor broke")
		}
		chunks := make(chan cliproxyexecutor.StreamChunk)
		go func() {
			defer close(chunks)
			for i := 0; i < 20 || string(req.Payload) == "disconnects"; i++ {
				chunk := cliproxyexecutor.StreamChunk{Payload: []byte("data")}
				if string(req.Payload) == "fails" && i == 3 {
					chunk = cliproxyexecutor.StreamChunk{Err: errors.New("broke halfway")}
				}
				select {
				case <-ctx.Done():
					return
				case chunks <- chunk:
				}
			}
		}()
		return &cliproxyexecutor.StreamResult{Chunks: chunks}, nil
	}
	r.manager.RegisterExecutor(executor)
	r.manager.SetRetryConfig(0, 0, 0)

	one := func(outcome string, stream bool) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		defer func() { _ = recover() }()
		req := cliproxyexecutor.Request{Model: budgetModel, Payload: []byte(outcome)}
		opts := cliproxyexecutor.Options{Stream: stream}
		if outcome == "refused" {
			opts.Metadata = map[string]any{cliproxyexecutor.PinnedAuthMetadataKey: "nobody"}
		}
		if !stream {
			if outcome == "disconnects" || outcome == "unread" {
				cancel()
			}
			_, _ = r.manager.Execute(ctx, []string{"claude"}, req, opts)
			return
		}
		result, err := r.manager.ExecuteStream(ctx, []string{"claude"}, req, opts)
		if err != nil || result == nil || outcome == "unread" {
			return
		}
		read := 0
		for range result.Chunks {
			if read++; outcome == "disconnects" && read == 5 {
				return
			}
		}
	}
	var requests sync.WaitGroup
	for i := range 20 {
		requests.Go(func() {
			for range 15 {
				for _, outcome := range outcomes {
					one(outcome, i%2 == 0)
				}
			}
		})
	}
	requests.Wait()
	budget.wantNothingReserved(t)
	if want := int64(20 * 15 * len(outcomes)); budget.admitted.Load() != want {
		t.Errorf("%d admitted, want %d", budget.admitted.Load(), want)
	}
}

type budgetSoakExecutor struct{ claudeThreadTestExecutor }

func TestAStreamHoldsItsReservationUntilItEnds(t *testing.T) {
	r, budget := newBudgetTest(t)
	upstream := make(chan cliproxyexecutor.StreamChunk)
	r.manager.RegisterExecutor(&claudeThreadTestExecutor{
		streamFunc: func(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
			return &cliproxyexecutor.StreamResult{Chunks: upstream, Headers: http.Header{"X-Upstream": {"kept"}}}, nil
		},
	})
	go func() { upstream <- cliproxyexecutor.StreamChunk{Payload: []byte("first")} }()
	result, err := r.manager.ExecuteStream(context.Background(), []string{"claude"}, cliproxyexecutor.Request{Model: budgetModel}, cliproxyexecutor.Options{Stream: true})
	if err != nil {
		t.Fatal(err)
	}
	if first := <-result.Chunks; string(first.Payload) != "first" || result.Headers.Get("X-Upstream") != "kept" {
		t.Fatalf("first chunk %q, headers %v", first.Payload, result.Headers)
	}
	if budget.ended.Load() != 0 {
		t.Fatal("the reservation ended before the stream")
	}
	close(upstream)
	for range result.Chunks {
	}
	budget.wantNothingReserved(t)
}

func TestTokenCountingNeverAsksTheBudget(t *testing.T) {
	r, budget := newBudgetTest(t)
	budget.whole = true
	if _, err := r.manager.ExecuteCount(context.Background(), []string{"claude"}, cliproxyexecutor.Request{Model: budgetModel}, cliproxyexecutor.Options{}); err != nil {
		t.Fatal(err)
	}
	if len(budget.asked) != 0 {
		t.Errorf("asked for %v", budget.asked)
	}
}

func TestSeveralProvidersWithoutARoute(t *testing.T) {
	r, budget := newBudgetTest(t)
	r.login("partner", "partner", budgetModel)
	call := func() (string, error) {
		r.calls = nil
		_, err := r.manager.Execute(context.Background(), []string{"claude", "partner"}, cliproxyexecutor.Request{Model: budgetModel}, cliproxyexecutor.Options{})
		return r.lastLogin(), err
	}
	budget.withhold("a", "b")
	if login, err := call(); err != nil || login != "partner" {
		t.Fatalf("login %q, error %v", login, err)
	}
	budget.providers = []string{"partner"}
	_, err := call()
	wantDenial(t, err)
	r.wantCalls()
}

func TestHomeKeepsItsOwnBudgets(t *testing.T) {
	r, budget := newBudgetTest(t)
	budget.whole = true
	r.cfg.Home = internalconfig.HomeConfig{Enabled: true}
	r.manager.SetConfig(r.cfg)
	_, err := executeOnClaude(r, cliproxyexecutor.Request{Model: budgetModel}, cliproxyexecutor.Options{})
	if _, denied := errors.AsType[*BudgetDenied](err); denied || len(budget.asked) != 0 {
		t.Errorf("asked for %v, error %v", budget.asked, err)
	}
}
