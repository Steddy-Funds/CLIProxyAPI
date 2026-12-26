package gemini

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

type codexNobodyCalls struct {
	initialFailureGeminiStreamExecutor
}

func (*codexNobodyCalls) Identifier() string { return "codex" }

func TestAntigravityStopsOnAnErrorAfterTheStreamHasStarted(t *testing.T) {
	const signedOutModel, switchedOffModel = "agy-stops-after-the-start", "claude-opus-5-5"
	const needsASignIn, isSwitchedOff = "auth_unavailable: Gateway: every Codex login needs a new sign-in: ", "Gateway: every Claude login is switched off in the gateway's dashboard. "
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(&codexNobodyCalls{})
	signedOut := &coreauth.Auth{ID: signedOutModel, Provider: "codex", Status: coreauth.StatusError, Unavailable: true, Metadata: map[string]any{"email": "one@example.com"},
		LastError: &coreauth.Error{HTTPStatus: http.StatusUnauthorized, Code: "unauthorized", Message: "invalid_grant"}}
	switchedOff := &coreauth.Auth{ID: switchedOffModel, Provider: "claude", Status: coreauth.StatusDisabled, Disabled: true, Metadata: map[string]any{"email": "two@example.com"}}
	for _, login := range []*coreauth.Auth{signedOut, switchedOff} {
		if _, err := manager.Register(context.Background(), login); err != nil {
			t.Fatal(err)
		}
	}
	registry.GetGlobalRegistry().RegisterClient(signedOut.ID, signedOut.Provider, []*registry.ModelInfo{{ID: signedOutModel}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(signedOut.ID) })
	h := NewGeminiAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager))
	const agy, another = "antigravity/cli/1.6.4 (aidev_client; os_type=linux; arch=amd64; auth_method=gateway)", "google-genai-sdk/1.30.0"
	for _, call := range []struct {
		model, says, path, userAgent, field, want string
		forward                                   func(*gin.Context, <-chan *interfaces.ErrorMessage)
	}{
		{signedOutModel, needsASignIn, "/v1beta/models/" + signedOutModel + ":streamGenerateContent", agy, "error.code", "400", geminiStream(h)},
		{signedOutModel, needsASignIn, "/v1beta/models/" + signedOutModel + ":streamGenerateContent", another, "error.code", "503", geminiStream(h)},
		{signedOutModel, needsASignIn, "/v1beta/interactions", agy, "error.type", "invalid_request_error", interactionsStream(h)},
		{signedOutModel, needsASignIn, "/v1beta/interactions", another, "error.type", "server_error", interactionsStream(h)},
		{switchedOffModel, isSwitchedOff, "/v1beta/models/" + switchedOffModel + ":streamGenerateContent", agy, "error.code", "400", geminiStream(h)},
		{switchedOffModel, isSwitchedOff, "/v1beta/models/" + switchedOffModel + ":streamGenerateContent", another, "error.code", "503", geminiStream(h)},
		{switchedOffModel, isSwitchedOff, "/v1beta/interactions", agy, "error.type", "invalid_request_error", interactionsStream(h)},
		{switchedOffModel, isSwitchedOff, "/v1beta/interactions", another, "error.type", "server_error", interactionsStream(h)},
	} {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, call.path, nil)
		c.Request.Header.Set("User-Agent", call.userAgent)
		_, _, noLogin := h.ExecuteWithAuthManager(context.WithValue(context.Background(), "gin", c), h.HandlerType(), call.model, []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`), "")
		afterTheStart := make(chan *interfaces.ErrorMessage, 1)
		afterTheStart <- noLogin
		close(afterTheStart)
		call.forward(c, afterTheStart)
		told := strings.TrimPrefix(recorder.Body.String(), "event: error\ndata: ")
		if ojson.Get(told, call.field).String() != call.want || !strings.HasPrefix(ojson.Get(told, "error.message").String(), call.says) {
			t.Errorf("%s as %s: %s", call.path, call.userAgent, told)
		}
	}
}

func geminiStream(h *GeminiAPIHandler) func(*gin.Context, <-chan *interfaces.ErrorMessage) {
	return func(c *gin.Context, errs <-chan *interfaces.ErrorMessage) {
		h.forwardGeminiStream(c, c.Writer, "", func(error) {}, make(chan []byte), errs)
	}
}

func interactionsStream(h *GeminiAPIHandler) func(*gin.Context, <-chan *interfaces.ErrorMessage) {
	return func(c *gin.Context, errs <-chan *interfaces.ErrorMessage) {
		h.forwardInteractionsStream(c, c.Writer, func(error) {}, make(chan []byte), errs)
	}
}
