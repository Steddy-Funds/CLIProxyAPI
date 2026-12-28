package auth

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/signature/signaturetest"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"google.golang.org/protobuf/encoding/protowire"
)

type scrubbingRouteExecutor struct{ modelRouteTestExecutor }

func (*scrubbingRouteExecutor) SupportsAntigravityCrossAccountSignatureScrubbing() bool { return true }

func (r *modelRouteTest) useScrubbingRouteExecutor() {
	r.manager.RegisterExecutor(&scrubbingRouteExecutor{modelRouteTestExecutor{
		schedulerTestExecutor: schedulerTestExecutor{provider: "antigravity"}, test: r,
	}})
}

func routeClaudeSignature(version uint64, google bool) string {
	return routeClaudeEnvelope(version, google, "")
}

func routeClaudeEnvelope(version uint64, google bool, duplicate string) string {
	varint := func(dst []byte, field protowire.Number, value uint64) []byte {
		return protowire.AppendVarint(protowire.AppendTag(dst, field, protowire.VarintType), value)
	}
	field := func(dst []byte, n protowire.Number, value []byte) []byte {
		return protowire.AppendBytes(protowire.AppendTag(dst, n, protowire.BytesType), value)
	}
	channel := varint(nil, 1, 16)
	if google {
		channel = varint(channel, 2, 2)
	}
	if version < 4 {
		channel = field(channel, 5, make([]byte, 64))
		channel = field(channel, 6, []byte("claude-opus-5-6"))
	}
	channel = field(channel, 8, []byte("thinking"))
	var container []byte
	if duplicate == "channel" {
		container = field(nil, 1, varint(channel, 2, 2))
	}
	container = field(container, 1, channel)
	if version == 4 {
		container = field(container, 5, make([]byte, 128))
	}
	var envelope []byte
	if version != 0 {
		envelope = varint(nil, 1, version)
	}
	if duplicate == "container" {
		envelope = field(envelope, 2, field(nil, 1, varint(channel, 2, 2)))
	}
	return base64.StdEncoding.EncodeToString(varint(field(envelope, 2, container), 3, 1))
}

func TestModelRoutingClaudeSignatureReserve(t *testing.T) {
	thinking := func(sig string) string {
		return fmt.Sprintf(`{"type":"thinking","thinking":"plan","signature":%q}`, sig)
	}
	cais := routeClaudeSignature(2, false)
	caqs := routeClaudeSignature(4, false)
	wrapped := signaturetest.AntigravityCAQS()
	googleClassic := routeClaudeSignature(0, true)
	for _, tc := range []struct {
		name, content string
		wantReserve   bool
	}{
		{"native CAIS", thinking(cais), true},
		{"native CAQS", thinking(caqs), true},
		{"native classic", thinking(routeClaudeSignature(0, false)), true},
		{"native prefixed", thinking("claude#" + cais), true},
		{"Antigravity Q", thinking(wrapped), false},
		{"Antigravity R", thinking(base64.StdEncoding.EncodeToString([]byte(googleClassic))), false},
		{"translated Google classic", thinking(googleClassic), false},
		{"bare Google CAQS", thinking(routeClaudeSignature(4, true)), false},
		{"mixed history", thinking(cais) + "," + thinking("claude#"+wrapped), false},
		{"unknown", thinking("CAIS-invalid"), false},
		{"no signature bytes", thinking("EgQKAggQ"), false},
		{"classic duplicate channel", thinking(routeClaudeEnvelope(0, false, "channel")), false},
		{"classic duplicate container", thinking(routeClaudeEnvelope(0, false, "container")), false},
		{"CAIS duplicate container", thinking(routeClaudeEnvelope(2, false, "container")), false},
		{"CAQS duplicate channel", thinking(routeClaudeEnvelope(4, false, "channel")), false},
		{"foreign prefix", thinking("gemini#" + cais), false},
		{"nested prefix", thinking("claude#claude#" + caqs), false},
		{"mixed reverse", thinking(wrapped) + "," + thinking(caqs), false},
		{"outside thinking", fmt.Sprintf(`{"type":"tool_use","signature":%q}`, cais), false},
		{"bound", thinking(cais) + `,{"type":"tool_use","input":{"signature":"bound"}}`, false},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				model, fallback := "claude-opus-5-6", "claude-opus-5-5-high"
				if stream {
					model, fallback = "claude-sonnet-5-6", "claude-sonnet-5-5-high"
				}
				r := newModelRouteTest(t, model, fallback)
				r.add(&Auth{ID: "reserve", Provider: "claude", Quota: observedModelQuota("claude", time.Now(), map[string]string{
					"anthropic-ratelimit-unified-5h-utilization": "0.98",
				})}, model)
				r.useScrubbingRouteExecutor()
				r.login("ag", "antigravity", fallback)
				r.fail["ag"] = &Error{HTTPStatus: http.StatusTooManyRequests, Message: "Resource has been exhausted"}
				payload := fmt.Sprintf(`{"model":%q,"messages":[{"role":"assistant","content":[%s]},{"role":"user","content":"continue"}]}`, model, tc.content)
				r.before = func(_ context.Context, auth *Auth, req cliproxyexecutor.Request, _ cliproxyexecutor.Options) {
					if auth.Provider == "claude" && string(req.Payload) != payload {
						t.Error("Claude did not receive the original history")
					}
				}
				req := cliproxyexecutor.Request{Model: model, Payload: []byte(payload)}
				opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, OriginalRequest: req.Payload, Stream: stream}
				got, err := runClaudeSignatureRoute(t.Context(), r.manager, req, opts)
				if tc.wantReserve {
					if err != nil || got != model {
						t.Fatalf("got %q, status %d (%v), calls %v; want %s from reserve", got, statusCodeFromError(err), err, r.calls, model)
					}
					r.wantCalls("ag@"+fallback, "reserve@"+model)
				} else {
					if statusCodeFromError(err) != http.StatusTooManyRequests || got != "" {
						t.Fatalf("got %q, %v; want original 429", got, err)
					}
					r.wantCalls("ag@" + fallback)
				}
			})
		}
	}
}

func runClaudeSignatureRoute(ctx context.Context, m *Manager, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (string, error) {
	if !opts.Stream {
		resp, err := m.Execute(ctx, []string{"claude"}, req, opts)
		return string(resp.Payload), err
	}
	result, err := m.ExecuteStream(ctx, []string{"claude"}, req, opts)
	if err != nil {
		return "", err
	}
	var got string
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			err = chunk.Err
		}
		got += string(chunk.Payload)
	}
	return got, err
}

func TestModelRoutingClaudeSignatureOwnership(t *testing.T) {
	const model, fallback = "claude-opus-5-6", "claude-opus-5-5-high"
	payload := func(sig string) []byte {
		return []byte(fmt.Sprintf(`{"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"plan","signature":%q}]}]}`, sig))
	}
	classic := routeClaudeSignature(0, false)
	caqs := routeClaudeSignature(4, false)
	for _, tc := range []struct {
		name, sig, recorded string
		original            []byte
	}{
		{"owned classic wrapper", classic, base64.StdEncoding.EncodeToString([]byte(classic)), nil},
		{"owned CAQS", "claude#" + caqs, caqs, nil},
		{"signed original", caqs, "", payload(signaturetest.AntigravityCAQS())},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache.ClearAntigravityCredentialSignatures()
			t.Cleanup(cache.ClearAntigravityCredentialSignatures)
			if tc.recorded != "" {
				cache.RecordAntigravityCredentialSignature("ag", tc.recorded)
			}
			r := newModelRouteTest(t, model, fallback)
			r.useScrubbingRouteExecutor()
			r.login("ag", "antigravity", model)
			r.login("claude", "claude", fallback)
			r.fail["ag"] = modelRouteQuotaError()
			req := cliproxyexecutor.Request{Model: model, Payload: payload(tc.sig)}
			opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, OriginalRequest: tc.original}
			_, err := r.manager.Execute(t.Context(), []string{"antigravity"}, req, opts)
			if statusCodeFromError(err) != http.StatusTooManyRequests {
				t.Fatalf("got %v, want 429 for Antigravity-owned history", err)
			}
			r.wantCalls("ag@" + model)
		})
	}
}

func TestModelRoutingClaudeSignatureLoginGuards(t *testing.T) {
	const model, fallback = "claude-opus-5-6", "claude-opus-5-5-high"
	for _, scenario := range []string{"credits", "revoked", "unrelated provider", "cooldown"} {
		t.Run(scenario, func(t *testing.T) {
			r := newModelRouteTest(t, model, fallback, "other")
			r.cfg.QuotaExceeded.AntigravityCredits = scenario == "credits"
			r.manager.SetConfig(r.cfg)
			r.add(&Auth{ID: "reserve", Provider: "claude", Quota: observedModelQuota("claude", time.Now(), map[string]string{
				"anthropic-ratelimit-unified-5h-utilization": "0.98",
			})}, model)
			r.useScrubbingRouteExecutor()
			r.login("ag-a", "antigravity", fallback)
			r.fail["ag-a"] = &Error{HTTPStatus: http.StatusTooManyRequests, Message: "QUOTA_EXHAUSTED"}
			switch scenario {
			case "cooldown":
				start := time.Now()
				clock := newFakeContinuityClock(start)
				r.manager.SetContinuityClockForTest(clock)
				r.manager.SetRetryConfig(3, 30*time.Second, 0)
				t.Cleanup(func() {
					if waited := clock.Now().Sub(start); waited != 0 {
						t.Errorf("waited %v before reserve", waited)
					}
				})
			case "credits":
				until := time.Now().Add(10 * time.Minute)
				r.add(&Auth{ID: "ag-b", Provider: "antigravity", Status: StatusActive, ModelStates: map[string]*ModelState{
					fallback: {Status: StatusActive, Unavailable: true, NextRetryAfter: until, Quota: QuotaState{Exceeded: true, NextRecoverAt: until}},
				}}, fallback)
				for _, id := range []string{"ag-a", "ag-b"} {
					a, _ := r.manager.GetByID(id)
					SetAntigravityCreditsHintForAuth(a, AntigravityCreditsHint{Known: true, Available: id == "ag-b", CreditAmount: 100, MinCreditAmount: 1, UpdatedAt: time.Now()})
					t.Cleanup(func() { EvictAntigravityCreditsHint(id) })
				}
				r.before = func(ctx context.Context, a *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) {
					if AntigravityCreditsRequested(ctx) {
						t.Errorf("unexpected credits retry on %s", a.ID)
					}
				}
			case "revoked":
				r.login("ag-b", "antigravity", fallback)
				r.fail["ag-a"] = &antigravityOAuthRefreshStatusErr{
					code: http.StatusUnauthorized, msg: "invalid_grant", cause: antigravity.TerminalOAuthGrantError("invalid_grant"),
					terminalUnauthorized: true, credentialScoped: true,
				}
			case "unrelated provider":
				r.login("other", "codex", "other")
			}
			payload := []byte(fmt.Sprintf(`{"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"plan","signature":%q}]}]}`, routeClaudeSignature(4, false)))
			req := cliproxyexecutor.Request{Model: model, Payload: payload}
			got, err := runClaudeSignatureRoute(t.Context(), r.manager, req, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude})
			if scenario == "revoked" {
				if statusCodeFromError(err) != http.StatusUnauthorized {
					t.Fatalf("got %q, %v, calls %v; want 401", got, err, r.calls)
				}
				r.wantCalls("ag-a@" + fallback)
				return
			}
			if err != nil || got != model {
				t.Fatalf("got %q, %v, calls %v; want reserved Claude", got, err, r.calls)
			}
			r.wantCalls("ag-a@"+fallback, "reserve@"+model)
		})
	}
}
