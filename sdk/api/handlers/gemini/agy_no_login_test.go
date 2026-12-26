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
	const model = "agy-stops-after-the-start"
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(&codexNobodyCalls{})
	signedOut := &coreauth.Auth{ID: model, Provider: "codex", Status: coreauth.StatusError, Unavailable: true, Metadata: map[string]any{"email": "one@example.com"},
		LastError: &coreauth.Error{HTTPStatus: http.StatusUnauthorized, Code: "unauthorized", Message: "invalid_grant"}}
	if _, err := manager.Register(context.Background(), signedOut); err != nil {
		t.Fatal(err)
	}
	registry.GetGlobalRegistry().RegisterClient(signedOut.ID, signedOut.Provider, []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(signedOut.ID) })
	h := NewGeminiAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager))
	for userAgent, code := range map[string]int64{
		"antigravity/cli/1.6.4 (aidev_client; os_type=linux; arch=amd64; auth_method=gateway)": http.StatusBadRequest,
		"google-genai-sdk/1.30.0": http.StatusServiceUnavailable,
	} {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1beta/models/"+model+":streamGenerateContent", nil)
		c.Request.Header.Set("User-Agent", userAgent)
		_, _, noLogin := h.ExecuteWithAuthManager(context.WithValue(context.Background(), "gin", c), h.HandlerType(), model, []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`), "")
		afterTheStart := make(chan *interfaces.ErrorMessage, 1)
		afterTheStart <- noLogin
		close(afterTheStart)
		h.forwardGeminiStream(c, c.Writer, "", func(error) {}, make(chan []byte), afterTheStart)
		told := ojson.Get(recorder.Body.String(), "error")
		if told.Get("code").Int() != code || !strings.HasPrefix(told.Get("message").String(), "auth_unavailable: Gateway: every Codex login needs a new sign-in: ") {
			t.Errorf("%s: %s", userAgent, recorder.Body)
		}
	}
}
