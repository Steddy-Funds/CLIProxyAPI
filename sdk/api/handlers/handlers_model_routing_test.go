package handlers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type modelRoutingHandlerExecutor struct {
	explicitAutoStubExecutor
	err            error
	requestedModel string
}

func (e *modelRoutingHandlerExecutor) Execute(ctx context.Context, _ *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (coreexecutor.Response, error) {
	coreexecutor.MarkUpstreamAttempt(ctx)
	e.models = append(e.models, req.Model)
	e.requestedModel = helps.PayloadRequestedModel(opts, "")
	if e.err != nil {
		return coreexecutor.Response{}, e.err
	}
	return coreexecutor.Response{Payload: []byte(req.Model)}, nil
}

func (e *modelRoutingHandlerExecutor) ExecuteStream(ctx context.Context, auth *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	response, err := e.Execute(ctx, auth, req, opts)
	chunks := make(chan coreexecutor.StreamChunk, 1)
	chunks <- coreexecutor.StreamChunk{Payload: response.Payload, Err: err}
	close(chunks)
	return &coreexecutor.StreamResult{Chunks: chunks, Headers: http.Header{"X-Route-Test": {e.Identifier()}}}, nil
}

func newModelRoutingHandler(t *testing.T, targetProvider string, retries int, disableCooling bool) (*BaseAPIHandler, *modelRoutingHandlerExecutor, *modelRoutingHandlerExecutor) {
	t.Helper()
	manager := coreauth.NewManager(nil, nil, nil)
	cfg := &sdkconfig.Config{
		ModelRouting: sdkconfig.ModelRoutingConfig{Enabled: true, Routes: []sdkconfig.ModelRoute{
			{Model: "route-source", Fallbacks: []sdkconfig.ModelRouteTarget{{Model: "route-target"}}},
		}},
		SDKConfig: sdkconfig.SDKConfig{Streaming: sdkconfig.StreamingConfig{BootstrapRetries: retries}},
	}
	manager.SetConfig(cfg)
	add := func(provider, model string) *modelRoutingHandlerExecutor {
		exec := &modelRoutingHandlerExecutor{explicitAutoStubExecutor: explicitAutoStubExecutor{provider: provider}}
		manager.RegisterExecutor(exec)
		auth := &coreauth.Auth{ID: "routing-handler-" + provider, Provider: provider, Status: coreauth.StatusActive, Metadata: map[string]any{"disable_cooling": disableCooling}}
		reg := registry.GetGlobalRegistry()
		reg.RegisterClient(auth.ID, provider, []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
		if _, err := manager.Register(context.Background(), auth); err != nil {
			t.Fatal(err)
		}
		return exec
	}
	source := add("route-one", "route-source")
	source.err = &coreauth.Error{Code: "quota_exceeded", Message: "no quota", HTTPStatus: http.StatusTooManyRequests}
	target := add(targetProvider, "route-target")
	return NewBaseAPIHandlers(&cfg.SDKConfig, manager), source, target
}

func TestModelRoutingHandlerProtocolAndExplicitRoutes(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, mode := range []string{"allowed", "unsupported protocol", "forced", "plugin", "pinned"} {
			t.Run(fmt.Sprintf("%s/stream=%v", mode, stream), func(t *testing.T) {
				h, source, target := newModelRoutingHandler(t, "gemini-interactions", 0, true)
				ctx := context.Background()
				req := ProtocolExecutionRequest{
					Model: "route-source(high)", EntryProtocol: "openai", ExitProtocol: "openai",
					Body: []byte(`{"model":"route-source(high)"}`), Stream: stream,
				}
				switch mode {
				case "unsupported protocol":
					req.EntryProtocol = "codex"
				case "forced":
					req.ForcedProvider = source.Identifier()
				case "plugin":
					h.SetModelRouterHost(&handlerRouterOnlyTestHost{hasRouters: true, route: func(context.Context, pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, bool) {
						return pluginapi.ModelRouteResponse{Handled: true, TargetKind: pluginapi.ModelRouteTargetProvider, Target: source.Identifier(), TargetModel: req.Model}, true
					}})
				case "pinned":
					ctx = WithPinnedAuthID(ctx, "routing-handler-route-one")
				}
				var status int
				var served string
				if stream {
					resp, errMsg := h.ExecuteProtocolStreamWithAuthManager(ctx, req)
					if errMsg != nil {
						status = errMsg.StatusCode
					} else {
						for chunk := range resp.Chunks {
							if chunk.Err != nil {
								t.Fatal(chunk.Err)
							}
							served += string(chunk.Payload)
						}
					}
				} else {
					resp, errMsg := h.ExecuteProtocolWithAuthManager(ctx, req)
					if errMsg != nil {
						status = errMsg.StatusCode
					}
					served = string(resp.Body)
				}
				if !slices.Equal(source.models, []string{req.Model}) {
					t.Fatalf("source calls = %v", source.models)
				}
				if mode == "allowed" {
					if status != 0 || served != "route-target(high)" || !slices.Equal(target.models, []string{served}) {
						t.Fatalf("served = %q, status = %d, fallback calls = %v", served, status, target.models)
					}
				} else if status != http.StatusTooManyRequests || len(target.models) != 0 {
					t.Fatalf("status = %d, fallback calls = %v, want original 429 without fallback", status, target.models)
				}
			})
		}
	}
}

func TestModelRoutingForcedProviderAlsoExemptOnBootstrapRetry(t *testing.T) {
	h, source, target := newModelRoutingHandler(t, "partner", 1, true)
	_, errMsg := h.ExecuteProtocolStreamWithAuthManager(context.Background(), ProtocolExecutionRequest{
		Model: "route-source", EntryProtocol: "openai", ExitProtocol: "openai",
		ForcedProvider: source.Identifier(), Stream: true, Body: []byte(`{"model":"route-source"}`),
	})
	if errMsg == nil || errMsg.StatusCode != http.StatusTooManyRequests || len(target.models) != 0 ||
		!slices.Equal(source.models, []string{"route-source", "route-source"}) {
		t.Fatalf("source calls = %v, target calls = %v, error = %+v", source.models, target.models, errMsg)
	}
}

func TestModelRoutingHandlerFallbackPayloadRules(t *testing.T) {
	h, source, target := newModelRoutingHandler(t, "partner", 0, true)
	_, errMsg := h.ExecuteProtocolWithAuthManager(context.Background(), ProtocolExecutionRequest{
		Model: "route-source(high)", EntryProtocol: "openai", ExitProtocol: "openai",
		Body: []byte(`{"model":"route-source(high)"}`),
	})
	if errMsg != nil || source.requestedModel != "route-source(high)" || target.requestedModel != "route-target(high)" {
		t.Fatalf("payload rule aliases = %q and %q, error = %+v", source.requestedModel, target.requestedModel, errMsg)
	}
	cfg := &sdkconfig.Config{Payload: sdkconfig.PayloadConfig{Override: []sdkconfig.PayloadRule{
		{Models: []sdkconfig.PayloadModelRule{{Name: "route-source"}}, Params: map[string]any{"source_only": true}},
		{Models: []sdkconfig.PayloadModelRule{{Name: "route-target"}}, Params: map[string]any{"target_only": true}},
	}}}
	doc := ojson.NewDocString("{}")
	helps.ApplyPayloadConfigWithRootDoc(cfg, "route-target", "openai", "", doc, nil, target.requestedModel, "")
	if doc.Get("source_only").Exists() || !doc.Get("target_only").Bool() {
		t.Fatalf("fallback payload matched the wrong rules: %s", doc.String())
	}
}

func TestModelRoutingHandlerImageEndpointExempt(t *testing.T) {
	h, source, target := newModelRoutingHandler(t, "partner", 0, true)
	_, _, errMsg := h.ExecuteImageWithAuthManager(context.Background(), "openai", "route-source", []byte(`{"model":"route-source"}`), "")
	if errMsg == nil || errMsg.StatusCode != http.StatusTooManyRequests || len(target.models) != 0 || !slices.Equal(source.models, []string{"route-source"}) {
		t.Fatalf("image request source calls = %v, target calls = %v, error = %+v", source.models, target.models, errMsg)
	}
}

func TestModelRoutingHandlerTerminalBootstrapDoesNotReplan(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusServiceUnavailable} {
		for _, mode := range []string{"routed", "disabled", "forced"} {
			t.Run(fmt.Sprintf("%d/%s", status, mode), func(t *testing.T) {
				// The disabled and forced controls keep the source available
				// so the existing one handler retry is observable.
				h, source, target := newModelRoutingHandler(t, "partner", 1, mode != "routed")
				source.err = &coreauth.Error{HTTPStatus: status, Message: "original upstream failure"}
				req := ProtocolExecutionRequest{
					Model: "route-source", EntryProtocol: "openai", ExitProtocol: "openai",
					Stream: true, Body: []byte(`{"model":"route-source"}`),
				}
				switch mode {
				case "disabled":
					h.AuthManager.SetConfig(&sdkconfig.Config{})
				case "forced":
					req.ForcedProvider = source.Identifier()
				}
				resp, errMsg := h.ExecuteProtocolStreamWithAuthManager(context.Background(), req)
				if errMsg == nil {
					for range resp.Chunks {
					}
				}
				want := []string{"route-source"}
				if mode != "routed" {
					want = append(want, "route-source")
				}
				if errMsg == nil || errMsg.StatusCode != status || !errors.Is(errMsg.Error, source.err) ||
					errMsg.Addon.Get("X-Route-Test") != source.Identifier() || len(target.models) != 0 || !slices.Equal(source.models, want) {
					t.Fatalf("source calls = %v, target calls = %v, error = %+v", source.models, target.models, errMsg)
				}
			})
		}
	}
}

func TestModelRoutingHandlerFinalQuotaBootstrapAllowsRetry(t *testing.T) {
	h, source, target := newModelRoutingHandler(t, "partner", 1, true)
	target.err = &coreauth.Error{HTTPStatus: http.StatusTooManyRequests, Message: "final rate limit"}
	_, errMsg := h.ExecuteProtocolStreamWithAuthManager(context.Background(), ProtocolExecutionRequest{
		Model: "route-source", EntryProtocol: "openai", ExitProtocol: "openai",
		Stream: true, Body: []byte(`{"model":"route-source"}`),
	})
	if errMsg == nil || errMsg.StatusCode != http.StatusTooManyRequests || !errors.Is(errMsg.Error, target.err) ||
		!slices.Equal(source.models, []string{"route-source", "route-source"}) || !slices.Equal(target.models, []string{"route-target", "route-target"}) {
		t.Fatalf("source calls = %v, target calls = %v, error = %+v", source.models, target.models, errMsg)
	}
}
