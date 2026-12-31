package cliproxy

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

const routesToASmallerModel = "model-routing: {enabled: true, routes: [{model: house-model, fallbacks: [{model: claude-opus-5-5}]}, {model: claude-opus-4-6, fallbacks: [{model: claude-haiku-4-5-20251001}]}]}\nrouting:\n"

func anthropicWithOutputLimits(t *testing.T) (url string, lastBody func() ojson.Result) {
	t.Helper()
	limits := map[string]int64{"claude-opus-5-6": 128000, "claude-haiku-4-5-20251001": 64000}
	var mu sync.Mutex
	var last string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		asked := ojson.ParseBytes(body)
		model, maxTokens := asked.Get("model").String(), asked.Get("max_tokens").Int()
		w.Header().Set("Content-Type", "application/json")
		if limits[model] == 0 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error","message":"used up"}}`)
			return
		}
		mu.Lock()
		last = string(body)
		mu.Unlock()
		refusal := ""
		if maxTokens > limits[model] {
			refusal = fmt.Sprintf("max_tokens: %d > %d, which is the maximum allowed number of output tokens for %s", maxTokens, limits[model], model)
		} else if budget := asked.Get("thinking.budget_tokens").Int(); budget >= maxTokens {
			refusal = "`max_tokens` must be greater than `thinking.budget_tokens`"
		}
		switch {
		case refusal != "":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintf(w, `{"type":"error","error":{"type":"invalid_request_error","message":%q}}`, refusal)
		case asked.Get("stream").Bool():
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, claudeStream)
		default:
			_, _ = io.WriteString(w, claudeAnswer)
		}
	}))
	t.Cleanup(server.Close)
	return server.URL, func() ojson.Result {
		mu.Lock()
		defer mu.Unlock()
		return ojson.Parse(last)
	}
}

func TestARoutedCallIsNotRefusedForALimitOnlyTheFirstModelAllows(t *testing.T) {
	t.Parallel()
	upstream, lastBody := anthropicWithOutputLimits(t)
	files := gatewayIn(t, upstream, "")
	files.edit(t, noRoutes, routesToASmallerModel)
	files.edit(t, "      keys:\n        - {api-key: upstream-limited", `      models:
        - {name: claude-opus-5-6, alias: claude-opus-5-5}
        - {name: claude-opus-4-6, alias: claude-opus-4-6}
        - {name: claude-haiku-4-5-20251001, alias: claude-haiku-4-5-20251001}
      keys:
        - {api-key: upstream-limited`)
	g := files.startServing(t, "house-model", "claude-opus-5-5")

	const gemini = `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"maxOutputTokens":262144}}`
	const messages = `"messages":[{"role":"user","content":"hi"}]`
	for _, call := range []pathCall{
		{"/v1beta/models/house-model:streamGenerateContent?alt=sse", gemini},
		{"/v1beta/models/house-model:generateContent", gemini},
		{"/v1/chat/completions", `{"model":"house-model","max_tokens":262144,` + messages + `}`},
		{"/v1/chat/completions", `{"model":"house-model","stream":true,"max_completion_tokens":262144,` + messages + `}`},
		{"/v1/responses", `{"model":"house-model","input":"hi","stream":true,"max_output_tokens":262144}`},
		{"/v1/messages", `{"model":"house-model","max_tokens":262144,` + messages + `}`},
	} {
		status, body := g.call(http.MethodPost, call.path, "client-agent", call.body, nil)
		if got := lastBody(); status != http.StatusOK || got.Get("model").String() != "claude-opus-5-6" || got.Get("max_tokens").Int() != 128000 {
			t.Errorf("%s: %d %s\nAnthropic was sent %s", call.path, status, body, got.Raw)
		}
	}

	thinking := `{"model":"claude-opus-4-6","max_tokens":128000,"thinking":{"type":"enabled","budget_tokens":100000},` + messages + `}`
	status, body := g.call(http.MethodPost, "/v1/messages", "client-agent", thinking, nil)
	if got := lastBody(); status != http.StatusOK || got.Get("max_tokens").Int() != 64000 || got.Get("thinking.budget_tokens").Int() < 1024 {
		t.Errorf("thinking: %d %s\nAnthropic was sent %s", status, body, got.Raw)
	}

	status, _, refused := g.answer("/v1/messages", "client-agent", `{"model":"claude-opus-5-5","max_tokens":262144,`+messages+`}`)
	if message := refused.Get("error.message").String(); status != http.StatusBadRequest || !strings.Contains(message, "max_tokens: 262144 > 128000") {
		t.Errorf("a direct call: %d %s", status, message)
	}
}
