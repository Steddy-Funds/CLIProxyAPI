package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type modelRouteTest struct {
	t           *testing.T
	manager     *Manager
	cfg         *internalconfig.Config
	calls       []string
	fail        map[string]error
	before      func(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options)
	afterOutput error
	owners      map[string]string
}

type modelRouteTestExecutor struct {
	schedulerTestExecutor
	test *modelRouteTest
}

func newModelRouteTest(t *testing.T, source string, fallbacks ...string) *modelRouteTest {
	t.Helper()
	route := internalconfig.ModelRoute{Model: source}
	for _, model := range fallbacks {
		route.Fallbacks = append(route.Fallbacks, internalconfig.ModelRouteTarget{Model: model})
	}
	cfg := &internalconfig.Config{ModelRouting: internalconfig.ModelRoutingConfig{
		Enabled: true, Routes: []internalconfig.ModelRoute{route},
	}}
	m := NewManager(nil, &FillFirstSelector{}, nil)
	m.SetConfig(cfg)
	return &modelRouteTest{t: t, manager: m, cfg: cfg, fail: make(map[string]error), owners: make(map[string]string)}
}

func (r *modelRouteTest) add(auth *Auth, models ...string) {
	r.t.Helper()
	reg := registry.GetGlobalRegistry()
	var infos []*registry.ModelInfo
	for _, id := range models {
		infos = append(infos, &registry.ModelInfo{ID: id})
	}
	reg.RegisterClient(auth.ID, auth.Provider, infos)
	r.t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
	if _, ok := r.manager.Executor(auth.Provider); !ok {
		r.manager.RegisterExecutor(&modelRouteTestExecutor{schedulerTestExecutor: schedulerTestExecutor{provider: auth.Provider}, test: r})
	}
	if _, err := r.manager.Register(context.Background(), auth); err != nil {
		r.t.Fatal(err)
	}
}

func (r *modelRouteTest) login(id, provider, model string) {
	r.t.Helper()
	r.add(&Auth{ID: id, Provider: provider, Status: StatusActive}, model)
}

func (r *modelRouteTest) wantCalls(want ...string) {
	r.t.Helper()
	if !slices.Equal(r.calls, want) {
		r.t.Fatalf("executor calls = %v, want %v", r.calls, want)
	}
	r.calls = nil
}

func (r *modelRouteTest) execute(model string, providers ...string) string {
	r.t.Helper()
	resp, err := r.manager.Execute(context.Background(), providers, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
	if err != nil {
		r.t.Fatal(err)
	}
	return string(resp.Payload)
}

func (e *modelRouteTestExecutor) ContinuationAuth(cliproxyexecutor.Request, cliproxyexecutor.Options) string {
	return e.test.owners[e.provider]
}

func (e *modelRouteTestExecutor) record(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) error {
	cliproxyexecutor.MarkUpstreamAttempt(ctx)
	e.test.calls = append(e.test.calls, auth.ID+"@"+req.Model)
	if e.test.before != nil {
		e.test.before(ctx, auth, req, opts)
	}
	return e.test.fail[auth.ID]
}

func (e *modelRouteTestExecutor) Execute(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	if err := e.record(ctx, auth, req, opts); err != nil {
		return cliproxyexecutor.Response{}, err
	}
	return cliproxyexecutor.Response{Payload: []byte(req.Model)}, nil
}

func (e *modelRouteTestExecutor) ExecuteStream(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	ch := make(chan cliproxyexecutor.StreamChunk, 2)
	if err := e.record(ctx, auth, req, opts); err != nil {
		ch <- cliproxyexecutor.StreamChunk{Err: err}
	} else {
		ch <- cliproxyexecutor.StreamChunk{Payload: []byte(req.Model)}
		if e.test.afterOutput != nil {
			ch <- cliproxyexecutor.StreamChunk{Err: e.test.afterOutput}
		}
	}
	close(ch)
	return &cliproxyexecutor.StreamResult{Chunks: ch, Headers: http.Header{"X-Route-Test": {auth.ID}}}, nil
}

func (e *modelRouteTestExecutor) CountTokens(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return e.Execute(ctx, auth, req, opts)
}

func modelRouteQuotaError() error {
	return &Error{Code: "quota_exceeded", HTTPStatus: http.StatusTooManyRequests, Message: "quota exhausted"}
}

func TestModelRoutingNativeThenAllSameModelLogins(t *testing.T) {
	const model = "gpt-6.3-astra"
	r := newModelRouteTest(t, model, "claude-opus-5-5")
	r.login("native-a", "codex", model)
	r.login("native-b", "codex", model)
	r.login("partner-a", "partner", model)
	r.login("partner-b", "partner", model)
	r.login("fallback", "claude", "claude-opus-5-5")
	r.login("excluded", "xai", model)
	r.login("unrelated", "other", "gpt-6.3-astra-high")
	for _, id := range []string{"native-a", "native-b", "partner-a", "partner-b"} {
		r.fail[id] = modelRouteQuotaError()
	}
	const alias = "client-alias(high)"
	metadata := map[string]any{cliproxyexecutor.RequestedModelMetadataKey: alias}
	r.before = func(_ context.Context, _ *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) {
		want := alias
		if req.Model == "claude-opus-5-5(high)" {
			want = req.Model
		}
		if got := opts.Metadata[cliproxyexecutor.RequestedModelMetadataKey]; got != want {
			t.Fatalf("requested model for %q = %v, want %q", req.Model, got, want)
		}
	}
	resp, err := r.manager.Execute(context.Background(), []string{"xai", "partner", "other", "codex", "PARTNER"},
		cliproxyexecutor.Request{Model: model + "(high)"}, cliproxyexecutor.Options{Metadata: metadata})
	if err != nil || string(resp.Payload) != "claude-opus-5-5(high)" || metadata[cliproxyexecutor.RequestedModelMetadataKey] != alias {
		t.Fatalf("served model = %q, caller metadata = %v, error = %v", resp.Payload, metadata, err)
	}
	r.wantCalls("native-a@gpt-6.3-astra(high)", "native-b@gpt-6.3-astra(high)", "partner-a@gpt-6.3-astra(high)", "partner-b@gpt-6.3-astra(high)", "fallback@claude-opus-5-5(high)")
}

func TestModelRoutingSameModelWinsAndRespectsNewCooldown(t *testing.T) {
	const model = "gemini-4-neon"
	r := newModelRouteTest(t, model, "gpt-6.3-astra")
	r.login("native", "gemini", model)
	r.login("partner", "partner", model)
	r.login("cross-model", "third", "gpt-6.3-astra")
	r.fail["native"] = modelRouteQuotaError()
	r.execute(model, "partner", "gemini")
	r.wantCalls("native@"+model, "partner@"+model)
	delete(r.fail, "native")
	r.execute(model, "partner", "gemini")
	r.wantCalls("partner@" + model)
}

func TestModelRoutingSDKProviderResolution(t *testing.T) {
	r := newModelRouteTest(t, "source", "unsupported", "target")
	r.login("interactions", "gemini-interactions", "unsupported")
	r.login("excluded", "xai", "unsupported")
	r.login("partner", "partner", "target")
	plan, ok := r.manager.modelRoutePlan(context.Background(), []string{"source-provider"},
		cliproxyexecutor.Request{Model: "source(high)"}, cliproxyexecutor.Options{})
	want := []modelRouteStep{{"source(high)", "source-provider"}, {"target(high)", "partner"}}
	if !ok || !slices.Equal(plan.steps, want) {
		t.Fatalf("plan = %+v, want %+v", plan.steps, want)
	}
}

func TestModelRoutingNativeOrderAndExplicitAllowlists(t *testing.T) {
	for _, tc := range []struct {
		model           string
		providers, want []string
	}{
		{"gemini-test", []string{"z", "aistudio", "vertex", "gemini-cli", "a", "gemini"}, []string{"gemini", "vertex", "gemini-cli", "aistudio", "a", "z"}},
		{"gpt-test", []string{"z", "copilot", "vendor"}, []string{"copilot", "vendor", "z"}},
		{"o3-test", []string{"alt", "codex"}, []string{"codex", "alt"}},
		{"codex-test", []string{"alt", "codex"}, []string{"codex", "alt"}},
		{"claude-test", []string{"alt", "claude"}, []string{"claude", "alt"}},
		{"custom", []string{"z", "B", "a", "b", "xai"}, []string{"a", "b", "z"}},
	} {
		t.Run(tc.model, func(t *testing.T) {
			r := newModelRouteTest(t, tc.model)
			plan, ok := r.manager.modelRoutePlan(context.Background(), tc.providers, cliproxyexecutor.Request{Model: tc.model}, cliproxyexecutor.Options{})
			var got []string
			for _, step := range plan.steps {
				got = append(got, step.provider)
			}
			if !ok || !slices.Equal(got, tc.want) {
				t.Fatalf("providers = %v, want %v", got, tc.want)
			}
		})
	}

	r := newModelRouteTest(t, "Gemini-Test", "gpt-test")
	route := &r.cfg.ModelRouting.Routes[0]
	route.Providers = []string{"skip", " Other ", "gemini"}
	route.Fallbacks[0].Providers = []string{"unregistered", "partner", "codex"}
	r.manager.SetConfig(r.cfg)
	r.login("other-login", "other", "gemini-test")
	r.login("native", "gemini", "gemini-test")
	r.login("unlisted", "aistudio", "gemini-test")
	r.login("fallback-1", "partner", "gpt-test")
	r.login("fallback-2", "codex", "gpt-test")
	r.fail["other-login"], r.fail["native"] = modelRouteQuotaError(), modelRouteQuotaError()
	r.execute("gemini-test", "gemini", "aistudio", "other")
	r.wantCalls("other-login@gemini-test", "native@gemini-test", "fallback-1@gpt-test")
}

func TestModelRoutingExplicitChainsAreNotRecursive(t *testing.T) {
	for _, chain := range [][]string{
		{"gemini-4-neon", "gpt-6.3-astra", "claude-opus-5-5"},
		{"gemini-3.8-flash-tiered", "claude-sonnet-5-5"},
		{"gpt-6-luna", "claude-haiku-5-5", "gemini-3.8-flash-tiered"},
	} {
		t.Run(chain[0], func(t *testing.T) {
			r := newModelRouteTest(t, chain[0], chain[1:]...)
			r.cfg.ModelRouting.Routes = append(r.cfg.ModelRouting.Routes, internalconfig.ModelRoute{
				Model: chain[len(chain)-1], Fallbacks: []internalconfig.ModelRouteTarget{{Model: "nested-model"}},
			})
			r.manager.SetConfig(r.cfg)
			r.login("nested", "nested", "nested-model")
			var want []string
			for i, model := range chain {
				id := fmt.Sprintf("partner-%d", i)
				r.login(id, id, model)
				r.fail[id] = modelRouteQuotaError()
				want = append(want, id+"@"+model)
			}
			_, err := r.manager.Execute(context.Background(), []string{"partner-0"}, cliproxyexecutor.Request{Model: chain[0]}, cliproxyexecutor.Options{})
			if statusCodeFromError(err) != http.StatusTooManyRequests {
				t.Fatalf("expected quota error, got %v", err)
			}
			r.wantCalls(want...)
		})
	}
}

func TestModelRoutingQuotaSwitchAndRecovery(t *testing.T) {
	const model = "gpt-6-luna"
	r := newModelRouteTest(t, model)
	r.login("native", "codex", model)
	r.login("other", "partner", model)
	observe := func(used string) {
		ctx := logging.WithResponseHeadersHolder(context.Background())
		logging.SetResponseHeaders(ctx, http.Header{"X-Codex-Primary-Used-Percent": {used}})
		r.manager.MarkResult(ctx, Result{AuthID: "native", Provider: "codex", Model: model, Success: true})
	}
	for _, tc := range []struct{ used, want string }{
		{"", "native"}, {"89", "native"}, {"90", "other"}, {"89", "other"}, {"85", "other"}, {"84", "native"},
	} {
		if tc.used != "" {
			observe(tc.used)
		}
		r.execute(model, "partner", "codex")
		r.wantCalls(tc.want + "@" + model)
	}
	r.cfg.ModelRouting.LowQuotaPercent = new(25.0)
	r.cfg.ModelRouting.RecoverQuotaPercent = new(30.0)
	r.manager.SetConfig(r.cfg)
	r.execute(model, "codex", "partner")
	r.wantCalls("other@" + model)
	observe("69")
	r.execute(model, "codex", "partner")
	r.wantCalls("native@" + model)
}

func TestModelRoutingStrictSkipsOnlyLowCredentials(t *testing.T) {
	const model = "claude-opus-5-5"
	r := newModelRouteTest(t, model, "gpt-6.3-astra")
	r.add(&Auth{ID: "low", Provider: "claude", Attributes: map[string]string{"priority": "100"},
		Quota: observedModelQuota("claude", time.Now(), map[string]string{"anthropic-ratelimit-unified-5h-utilization": "0.98"})}, model)
	r.login("healthy", "claude", model)
	r.login("fallback", "partner", "gpt-6.3-astra")
	r.execute(model, "claude")
	r.wantCalls("healthy@" + model)
}

func TestModelRoutingRelaxedRevisitsPartlyLowProvider(t *testing.T) {
	const model = "gpt-6-luna"
	r := newModelRouteTest(t, model, "claude-haiku-5-5")
	r.add(&Auth{ID: "low", Provider: "codex", Attributes: map[string]string{"priority": "100"},
		Quota: observedModelQuota("codex", time.Now(), map[string]string{"x-codex-primary-used-percent": "98"})}, model)
	r.login("healthy", "codex", model)
	r.login("fallback", "claude", "claude-haiku-5-5")
	r.fail["healthy"], r.fail["fallback"] = modelRouteQuotaError(), modelRouteQuotaError()
	r.execute(model, "codex")
	r.wantCalls("healthy@"+model, "fallback@claude-haiku-5-5", "low@"+model)
}

func TestModelRoutingAllLowUsesRelaxedOrderWithoutExhausted(t *testing.T) {
	r := newModelRouteTest(t, "gpt-6-luna", "claude-haiku-5-5")
	now := time.Now()
	r.add(&Auth{ID: "exhausted", Provider: "codex", Unavailable: true, NextRetryAfter: now.Add(time.Hour),
		Quota: QuotaState{Exceeded: true, Reason: "credential_quota", NextRecoverAt: now.Add(time.Hour)}}, "gpt-6-luna")
	r.add(&Auth{ID: "low", Provider: "codex", Quota: observedModelQuota("codex", now, map[string]string{"x-codex-primary-used-percent": "98"})}, "gpt-6-luna")
	r.add(&Auth{ID: "second", Provider: "claude", Quota: observedModelQuota("claude", now, map[string]string{"anthropic-ratelimit-unified-7d-utilization": "0.99"})}, "claude-haiku-5-5")
	r.fail["low"] = modelRouteQuotaError()
	r.execute("gpt-6-luna", "codex")
	r.wantCalls("low@gpt-6-luna", "second@claude-haiku-5-5")
}

func TestModelRoutingExhaustedModelAndDisabledLogins(t *testing.T) {
	const model = "gemini-4-neon"
	r := newModelRouteTest(t, model, "gpt-6.3-astra")
	until := time.Now().Add(time.Hour)
	r.add(&Auth{ID: "disabled", Provider: "gemini", Disabled: true}, model)
	r.add(&Auth{ID: "cooling", Provider: "gemini", ModelStates: map[string]*ModelState{
		model: {Unavailable: true, NextRetryAfter: until, Quota: QuotaState{Exceeded: true, NextRecoverAt: until}},
	}}, model)
	r.login("alternate", "partner", "gpt-6.3-astra")
	r.execute(model, "gemini")
	r.wantCalls("alternate@gpt-6.3-astra")
}

func TestModelRoutingFallbackBoundary(t *testing.T) {
	for _, tc := range []struct {
		name     string
		err      error
		switches bool
	}{
		{"HTTP 429", &Error{Message: "rate limited", HTTPStatus: 429}, true},
		{"quota code", &Error{Code: "insufficient_quota", Message: "quota"}, true},
		{"quota body", errors.New(`{"error":{"code":"quota_exceeded"}}`), true},
		{"no login", &Error{Code: "auth_not_found", Message: "no login"}, true},
		{"unavailable", &Error{Code: "auth_unavailable", Message: "no login"}, true},
		{"model cooldown", NewModelCooldownError("gpt-6-luna", "codex", time.Minute), true},
		{"transport", errors.New("connection reset"), false},
		{"canceled", context.Canceled, false},
		{"deadline", context.DeadlineExceeded, false},
		{"request stop", wrapRequestStopError(modelRouteQuotaError()), false},
		{"continuity terminated", markContinuityTerminatedError(modelRouteQuotaError()), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newModelRouteTest(t, "gpt-6-luna", "claude-haiku-5-5")
			r.login("first", "codex", "gpt-6-luna")
			r.login("other", "claude", "claude-haiku-5-5")
			r.fail["first"] = tc.err
			_, err := r.manager.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: "gpt-6-luna"}, cliproxyexecutor.Options{})
			if tc.switches {
				if err != nil {
					t.Fatal(err)
				}
				r.wantCalls("first@gpt-6-luna", "other@claude-haiku-5-5")
			} else {
				if err == nil {
					t.Fatal("expected terminal error")
				}
				r.wantCalls("first@gpt-6-luna")
			}
		})
	}
	for _, status := range []int{400, 401, 402, 403, 404, 408, 413, 422, 500, 502, 503, 504} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			r := newModelRouteTest(t, "gpt-test", "fallback")
			r.login("first", "codex", "gpt-test")
			r.login("second", "partner", "fallback")
			r.fail["first"] = &Error{HTTPStatus: status, Message: "request failed"}
			_, err := r.manager.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: "gpt-test"}, cliproxyexecutor.Options{})
			if statusCodeFromError(err) != status {
				t.Fatalf("error = %v, want status %d", err, status)
			}
			r.wantCalls("first@gpt-test")
		})
	}
}

func TestModelRoutingCancellationStopsPlan(t *testing.T) {
	r := newModelRouteTest(t, "gemini-test", "fallback")
	r.login("first", "gemini", "gemini-test")
	r.login("other", "partner", "fallback")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.before = func(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) { cancel() }
	r.fail["first"] = modelRouteQuotaError()
	_, err := r.manager.Execute(ctx, []string{"gemini"}, cliproxyexecutor.Request{Model: "gemini-test"}, cliproxyexecutor.Options{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want cancellation", err)
	}
	r.wantCalls("first@gemini-test")
	_, err = r.manager.Execute(ctx, []string{"gemini"}, cliproxyexecutor.Request{Model: "gemini-test"}, cliproxyexecutor.Options{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled before execution: %v", err)
	}
	r.wantCalls()
}

func TestModelRoutingExemptions(t *testing.T) {
	const model = "gpt-test"
	for _, tc := range []struct {
		name string
		ctx  context.Context
		req  cliproxyexecutor.Request
		opts cliproxyexecutor.Options
	}{
		{name: "pinned", opts: cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.PinnedAuthMetadataKey: "first"}}},
		{name: "forced context", ctx: WithModelRoutingExempt(context.Background())},
		{name: "image", opts: cliproxyexecutor.Options{SourceFormat: "openai-image"}},
		{name: "request image format", req: cliproxyexecutor.Request{Format: "openai-image"}},
		{name: "image response", opts: cliproxyexecutor.Options{SourceFormat: "openai", ResponseFormat: "openai-image"}},
		{name: "image path", opts: cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.RequestPathMetadataKey: "/v1/images/generations"}}},
		{name: "speech", opts: cliproxyexecutor.Options{SourceFormat: "openai-speech"}},
		{name: "decisions", opts: cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIDecisions}},
		{name: "thread", req: cliproxyexecutor.Request{Payload: []byte(`{"thread":{"previous_message_id":"previous"}}`)}, opts: cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude}},
		{name: "continuation", req: cliproxyexecutor.Request{Payload: []byte(`{"continuationToken":"continuation"}`)}},
		{name: "original continuation", opts: cliproxyexecutor.Options{OriginalRequest: []byte(`{"request":{"continuation_token":"continuation"}}`)}},
		{name: "Home"}, {name: "owner"}, {name: "unmatched"}, {name: "disabled"}, {name: "absent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newModelRouteTest(t, model, "fallback")
			r.login("first", "codex", model)
			r.login("other", "partner", "fallback")
			switch tc.name {
			case "Home":
				r.cfg.Home.Enabled = true
			case "owner":
				r.owners["codex"] = "first"
			case "unmatched":
				r.cfg.ModelRouting.Routes[0].Model = "other-model"
			case "disabled":
				r.cfg.ModelRouting.Enabled = false
			case "absent":
				r.cfg.ModelRouting = internalconfig.ModelRoutingConfig{}
			}
			r.manager.SetConfig(r.cfg)
			tc.req.Model = model
			if _, ok := r.manager.modelRoutePlan(tc.ctx, []string{"codex"}, tc.req, tc.opts); ok {
				t.Fatal("request unexpectedly routed")
			}
		})
	}
}

func TestModelRoutingCooldownWaitOnlySkippedBeforeLaterSteps(t *testing.T) {
	m := NewManager(nil, nil, nil)
	for _, mode := range []string{"direct", "earlier step", "last step"} {
		t.Run(mode, func(t *testing.T) {
			now := time.Unix(1800000000, 0)
			clock := newFakeContinuityClock(now)
			m.SetContinuityClockForTest(clock)
			ctx := WithFreshRequestContinuitySession(context.Background())
			if mode != "direct" {
				ctx = modelRouteContext(ctx, nil, mode == "earlier step")
			}
			session := continuitySessionFromContext(ctx)
			session.deadline = now.Add(time.Minute)
			stopped, err := m.waitForContinuityBoundedCooldown(ctx, session, time.Second, time.Minute)
			skipped := mode == "earlier step"
			if err != nil || stopped != skipped || clock.Now().Equal(now) != skipped || session.terminated {
				t.Fatalf("stopped = %t, waited = %v, terminated = %t, err = %v", stopped, clock.Now().Sub(now), session.terminated, err)
			}
		})
	}
}

func TestModelRoutingBoundAntigravityMaterialExempt(t *testing.T) {
	r := newModelRouteTest(t, "source", "fallback")
	req := cliproxyexecutor.Request{Model: "source", Payload: []byte(`{"request":{"aicode":{"signature":"bound"}}}`)}
	if _, ok := r.manager.modelRoutePlan(context.Background(), []string{"antigravity"}, req, cliproxyexecutor.Options{}); ok {
		t.Fatal("an Antigravity credential-bound request was routed")
	}
}

func (r *modelRouteTest) stream(model string, providers ...string) (http.Header, []cliproxyexecutor.StreamChunk, error) {
	r.t.Helper()
	result, err := r.manager.ExecuteStream(context.Background(), providers, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{Stream: true})
	if err != nil {
		return nil, nil, err
	}
	if result == nil || result.Chunks == nil {
		r.t.Fatal("expected a stream")
	}
	var chunks []cliproxyexecutor.StreamChunk
	for chunk := range result.Chunks {
		chunks = append(chunks, chunk)
	}
	return result.Headers, chunks, nil
}

func TestModelRoutingStreamBootstrapAndCommit(t *testing.T) {
	for _, tc := range []struct {
		name      string
		pre, post error
		want      []string
	}{
		{"bootstrap 429", modelRouteQuotaError(), nil, []string{"first@source", "second@fallback"}},
		{"committed then 429", nil, modelRouteQuotaError(), []string{"first@source"}},
		{"successful", nil, nil, []string{"first@source"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newModelRouteTest(t, "source", "fallback")
			r.login("first", "one", "source")
			r.login("second", "two", "fallback")
			r.fail["first"], r.afterOutput = tc.pre, tc.post
			headers, chunks, err := r.stream("source", "one")
			if err != nil || len(chunks) == 0 {
				t.Fatalf("stream = %v, %v", chunks, err)
			}
			wantModel, wantID := "source", "first"
			if tc.pre != nil {
				wantModel, wantID = "fallback", "second"
			}
			if headers.Get("X-Route-Test") != wantID || string(chunks[0].Payload) != wantModel {
				t.Fatalf("headers = %v, chunks = %+v", headers, chunks)
			}
			if tc.post != nil && (len(chunks) != 2 || statusCodeFromError(chunks[1].Err) != 429) {
				t.Fatalf("missing terminal chunk: %+v", chunks)
			}
			r.wantCalls(tc.want...)
		})
	}
}

func TestModelRoutingStreamTerminalFailures(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause error
	}{
		{"client error", &Error{HTTPStatus: http.StatusBadRequest, Message: "bad request"}},
		{"server error", &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "unavailable"}},
		{"continuity terminated", markContinuityTerminatedError(modelRouteQuotaError())},
		{"canceled", context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newModelRouteTest(t, "source", "fallback")
			r.login("first", "one", "source")
			r.login("second", "two", "fallback")
			r.fail["first"] = tc.cause
			_, chunks, err := r.stream("source", "one")
			if err == nil && len(chunks) == 1 {
				err = chunks[0].Err
			}
			if !errors.Is(err, tc.cause) {
				t.Fatalf("terminal stream error = %v, want %v", err, tc.cause)
			}
			r.wantCalls("first@source")
		})
	}
}

func TestModelRoutingFinalBootstrapFailureMatchesDirect(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("enabled=%t", enabled), func(t *testing.T) {
			r := newModelRouteTest(t, "source", "unregistered")
			r.cfg.ModelRouting.Enabled = enabled
			r.manager.SetConfig(r.cfg)
			r.login("only", "one", "source")
			cause := modelRouteQuotaError()
			r.fail["only"] = cause
			headers, chunks, err := r.stream("source", "one")
			if err != nil || headers.Get("X-Route-Test") != "only" || len(chunks) != 1 {
				t.Fatalf("expected a single error chunk with original headers: %v, %+v, %v", headers, chunks, err)
			}
			bootstrap, ok := errors.AsType[*streamBootstrapError](chunks[0].Err)
			if !ok || !errors.Is(chunks[0].Err, cause) || bootstrap.Headers().Get("X-Route-Test") != "only" || statusCodeFromError(chunks[0].Err) != 429 {
				t.Fatalf("bootstrap error lost cause, status, or headers: %v", chunks[0].Err)
			}
			r.wantCalls("only@source")
		})
	}
}

func TestModelRoutingRequestStopMatchesDirect(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("enabled=%t/stream=%t", enabled, stream), func(t *testing.T) {
				r := newModelRouteTest(t, "source", "fallback")
				r.cfg.ModelRouting.Enabled = enabled
				r.manager.SetConfig(r.cfg)
				r.login("first", "one", "source")
				r.login("second", "two", "fallback")
				cause := modelRouteQuotaError()
				r.fail["first"] = wrapRequestStopError(cause)
				var err error
				if stream {
					_, _, err = r.stream("source", "one")
					diagnostic, ok := errors.AsType[*streamHeaderError](err)
					if !ok || diagnostic.Headers().Get("X-Route-Test") != "first" {
						t.Fatalf("missing original stop headers: %v", err)
					}
				} else {
					_, err = r.manager.Execute(context.Background(), []string{"one"}, cliproxyexecutor.Request{Model: "source"}, cliproxyexecutor.Options{})
				}
				if !errors.Is(err, cause) || isRequestStopError(err) {
					t.Fatalf("stop error = %T %v, want direct unwrapped error", err, err)
				}
				r.wantCalls("first@source")
			})
		}
	}
}

func TestModelRoutingBypassKeepsDirectExecution(t *testing.T) {
	for _, mode := range []string{"absent", "disabled", "unmatched", "pinned", "exempt", "continuation", "count"} {
		t.Run(mode, func(t *testing.T) {
			r := newModelRouteTest(t, "gpt-test", "other")
			r.login("original", "partner", "gpt-test")
			r.login("alternate", "codex", "other")
			ctx := context.Background()
			req := cliproxyexecutor.Request{Model: "gpt-test"}
			opts := cliproxyexecutor.Options{}
			switch mode {
			case "absent":
				r.cfg.ModelRouting = internalconfig.ModelRoutingConfig{}
			case "disabled":
				r.cfg.ModelRouting.Enabled = false
			case "unmatched":
				r.cfg.ModelRouting.Routes[0].Model = "unmatched"
			case "pinned":
				opts.Metadata = map[string]any{cliproxyexecutor.PinnedAuthMetadataKey: "original"}
			case "exempt":
				ctx = WithModelRoutingExempt(ctx)
			case "continuation":
				r.owners["partner"] = "original"
			}
			r.manager.SetConfig(r.cfg)
			r.before = func(ctx context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) {
				if activeModelRoute(ctx) != nil {
					t.Fatal("routing marker leaked to a direct execution")
				}
			}
			r.fail["original"] = modelRouteQuotaError()
			var err error
			if mode == "count" {
				_, err = r.manager.ExecuteCount(ctx, []string{"partner"}, req, opts)
			} else {
				_, err = r.manager.Execute(ctx, []string{"partner"}, req, opts)
			}
			if statusCodeFromError(err) != 429 {
				t.Fatalf("error = %v, want original 429", err)
			}
			r.wantCalls("original@gpt-test")
		})
	}
}
