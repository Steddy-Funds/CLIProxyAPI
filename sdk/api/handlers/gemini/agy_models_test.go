package gemini

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
)

const (
	agyACPUserAgent      = "antigravity/cli/1.6.4 (aidev_client; os_type=linux; arch=amd64; cl=1; auth_method=gateway; host_path=/usr/bin/agy)"
	agyTerminalUserAgent = "antigravity/cli/1.6.4 (aidev_client; os_type=linux; arch=amd64; cl=1; auth_method=gateway)"
)

type listedModel struct {
	Name        string `json:"name"`
	DisplayName string `json:"displayName"`
}

func antigravityLoginModels() []*registry.ModelInfo {
	named := func(id, displayName string) *registry.ModelInfo {
		return &registry.ModelInfo{ID: id, Name: "models/" + id, DisplayName: displayName}
	}
	image := named("gemini-9-image-high", "Gemini 9 Image (High)")
	image.SupportedOutputModalities = []string{"text", "image"}
	painter := named("gemini-9-painter-high", "Gemini 9 Painter (High)")
	painter.SupportedOutputModalities = []string{"TEXT", "IMAGE"}
	return []*registry.ModelInfo{
		named("claude-opus-9-low", "Claude Opus 9 (Low)"),
		named("claude-opus-9-high", "Claude Opus 9 (High)"),
		named("claude-opus-9-medium", "Claude Opus 9 (Medium)"),
		named("gemini-9-argon-low", "Gemini 9 Argon (Low)"),
		named("gemini-9-argon-high", "Gemini 9 Argon"),
		named("gemini-9-argon", "Gemini 9 Argon"),
		named("gemini-9-tiered-high", "Gemini 9 Argon (High)"),
		named("gemini-4-neon-xhigh", "Gemini 4 Neon (XHigh)"),
		named("gemini-4-neon-medium", "Gemini 4 Neon (Medium)"),
		named("gemini-4-neon-high", "Gemini 4 Neon (High)"),
		named("gemini-pro-orchestrator-neon", "Orchestrator (Neon)"),
		named("gemini-pro-orchestrator-g1-pro", "gemini-pro-orchestrator-g1-pro"),
		named("gpt-oss-9b-medium", "GPT-OSS 9B (Medium)"),
		named("gemini-9-flash-image-low", "Gemini 9 Flash Image (Low)"),
		named("team/gemini-4-neon-high", "Gemini 4 Neon (High)"),
		named("team/claude-opus-9-medium", "Claude Opus 9 (Medium)"),
		named("tab_flash_preview", "tab_flash_preview"),
		named("chat_20706", ""),
		named("gemini-4-neon-", "Gemini 4 Neon"),
		image,
		painter,
	}
}

var agyExpectedModels = []listedModel{
	{"models/gemini-4-neon-high", "Gemini 4 Neon (High)"},
	{"models/gemini-4-neon-medium", "Gemini 4 Neon (Medium)"},
	{"models/gemini-4-neon-xhigh", "Gemini 4 Neon (XHigh)"},
	{"models/gemini-9-argon-high", "Gemini 9 Argon (High)"},
	{"models/gemini-9-argon-low", "Gemini 9 Argon (Low)"},
	{"models/gemini-pro-orchestrator-neon", "Orchestrator (Neon)"},
	{"models/claude-opus-9-medium", "Claude Opus 9 (Medium)"},
	{"models/claude-opus-9-low", "Claude Opus 9 (Low)"},
	{"models/claude-opus-9-high", "Claude Opus 9 (High)"},
}

func registerModels(t *testing.T, clientID, provider string, models []*registry.ModelInfo) {
	t.Helper()
	registry.GetGlobalRegistry().RegisterClient(clientID, provider, models)
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(clientID) })
}

func listModels(t *testing.T, userAgent string) []listedModel {
	t.Helper()
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/v1beta/models", nil)
	ctx.Request.Header.Set("User-Agent", userAgent)
	NewGeminiAPIHandler(&handlers.BaseAPIHandler{}).GeminiModels(ctx)
	var response struct {
		Models []listedModel `json:"models"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	return response.Models
}

func sortedNames(models []listedModel) []string {
	names := make([]string, 0, len(models))
	for _, model := range models {
		names = append(names, model.Name)
	}
	slices.Sort(names)
	return names
}

func TestAgyGatewayClientGetsAntigravityModelsInAFixedOrder(t *testing.T) {
	registerModels(t, "agy-list-antigravity", "antigravity", antigravityLoginModels())
	registerModels(t, "agy-list-codex", "codex", []*registry.ModelInfo{{ID: "gpt-9-high", DisplayName: "GPT 9 (High)"}})

	for _, userAgent := range []string{agyACPUserAgent, agyTerminalUserAgent} {
		for range 20 {
			if got := listModels(t, userAgent); !slices.Equal(got, agyExpectedModels) {
				t.Fatalf("%s\ngot  %v\nwant %v", userAgent, got, agyExpectedModels)
			}
		}
	}
}

func TestOtherClientsKeepTheFullModelList(t *testing.T) {
	registerModels(t, "agy-others-antigravity", "antigravity", antigravityLoginModels())
	registerModels(t, "agy-others-codex", "codex", []*registry.ModelInfo{{ID: "gpt-9-high", DisplayName: "GPT 9 (High)"}})

	var want []string
	for _, model := range registry.GetGlobalRegistry().GetAvailableModels("gemini") {
		name := model["name"].(string)
		if name == "gpt-9-high" {
			name = "models/" + name
		}
		want = append(want, name)
	}
	slices.Sort(want)

	listModels(t, agyACPUserAgent)
	for _, userAgent := range []string{"", "google-genai-sdk/1.0", "antigravity/cli/1.6.4 (auth_method=oauth-personal)", "antigravity/9.0"} {
		got := listModels(t, userAgent)
		if !slices.Equal(sortedNames(got), want) {
			t.Fatalf("%q: got %v, want %v", userAgent, sortedNames(got), want)
		}
		if !slices.Contains(got, listedModel{"models/gemini-9-argon-high", "Gemini 9 Argon"}) {
			t.Fatalf("%q: the list for agy changed a name for another client", userAgent)
		}
	}
}

func TestAgyGatewayClientWithoutAntigravityLoginGetsTheFullModelList(t *testing.T) {
	registerModels(t, "agy-none-codex", "codex", []*registry.ModelInfo{{ID: "gpt-9-high", DisplayName: "GPT 9 (High)"}})

	if got := listModels(t, agyACPUserAgent); !slices.Equal(sortedNames(got), []string{"models/gpt-9-high"}) {
		t.Fatalf("got %v", got)
	}
}

func TestAgyGatewayClientDoesNotSeeModelsWithoutAUsableLogin(t *testing.T) {
	registerModels(t, "agy-suspended", "antigravity", antigravityLoginModels())
	registry.GetGlobalRegistry().SuspendClientModel("agy-suspended", "gemini-4-neon-high", "unauthorized")

	got := listModels(t, agyACPUserAgent)
	if !slices.Equal(got, agyExpectedModels[1:]) {
		t.Fatalf("got %v, want %v", got, agyExpectedModels[1:])
	}
}
