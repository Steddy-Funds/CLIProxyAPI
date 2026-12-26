package openai

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api/middleware"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	runtimeexecutor "github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type turnBudget struct {
	mu       sync.Mutex
	withheld []string
	asked    []string
	models   []string
	reserved int
}

func (b *turnBudget) Admit(key, askedModel string, _ []string, now time.Time) (coreauth.View, *coreauth.BudgetDenied) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.asked = append(b.asked, key)
	b.models = append(b.models, askedModel)
	b.reserved++
	withheld := map[string]*coreauth.BudgetDenied{}
	for _, id := range b.withheld {
		withheld[id] = &coreauth.BudgetDenied{Key: key, Provider: "codex", Reason: coreauth.BudgetReasonHold, RetryAt: now.Add(time.Hour)}
	}
	return coreauth.NewView(withheld, func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.reserved--
	}), nil
}

func (b *turnBudget) Release(view coreauth.View) { view.End() }

func (b *turnBudget) HoldsInForce(string, time.Time) bool { return false }

func (b *turnBudget) askedModels() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.Join(b.models, " ")
}

func (b *turnBudget) withhold(ids ...string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.withheld = ids
}

func (b *turnBudget) state() (asked string, reserved int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.Join(b.asked, " "), b.reserved
}

type steeredGateway struct {
	t      *testing.T
	url    string
	budget *turnBudget
	model  string

	mu     sync.Mutex
	turns  []string
	finish chan struct{}
	refuse map[int]string

	logs     string
	handlers sync.WaitGroup
}

const (
	steeredModel     = "steered-budget-model"
	routedToSteering = "model-routed-to-steering"
)

func steeredGatewayWith(t *testing.T, logins ...string) *steeredGateway {
	t.Helper()
	return steeredGatewayOf(t, func(*OpenAIResponsesAPIHandler) {}, logins...)
}

func steeredGatewayOf(t *testing.T, prepare func(*OpenAIResponsesAPIHandler), logins ...string) *steeredGateway {
	t.Helper()
	g := &steeredGateway{t: t, budget: &turnBudget{}, model: steeredModel, finish: make(chan struct{}, 16), logs: t.TempDir()}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = conn.Close() }()
		for turn := 1; ; turn++ {
			if _, _, err = conn.ReadMessage(); err != nil {
				return
			}
			g.mu.Lock()
			g.turns = append(g.turns, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
			refusal := g.refuse[len(g.turns)]
			g.mu.Unlock()
			if refusal != "" {
				_ = conn.WriteMessage(websocket.TextMessage, []byte(refusal))
				continue
			}
			_ = conn.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`{"type":"response.created","response":{"id":"r%d"}}`, turn)))
			select {
			case <-g.finish:
			case <-r.Context().Done():
				return
			}
			_ = conn.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`{"type":"response.completed","response":{"id":"r%d","output":[]}}`, turn)))
		}
	}))
	t.Cleanup(upstream.Close)

	cfg := &config.Config{}
	cfg.Codex.ResponseSteering, cfg.CodexResponseSteering = true, true
	cfg.ModelRouting = config.ModelRoutingConfig{Enabled: true, Routes: []config.ModelRoute{{Model: routedToSteering, Fallbacks: []config.ModelRouteTarget{{Model: steeredModel}}}}}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.SetConfig(cfg)
	manager.RegisterExecutor(runtimeexecutor.NewCodexAutoExecutor(cfg))
	manager.SetKeyBudget(g.budget)
	addLogin := func(id, model string, status coreauth.Status) {
		login := &coreauth.Auth{
			ID: id, Provider: "codex", Status: status, Disabled: status == coreauth.StatusDisabled,
			Attributes: map[string]string{"api_key": id, "base_url": upstream.URL, "websockets": "true"},
		}
		if _, err := manager.Register(context.Background(), login); err != nil {
			t.Fatal(err)
		}
		registry.GetGlobalRegistry().RegisterClient(id, "codex", []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
	}
	addLogin("switched-off", routedToSteering, coreauth.StatusDisabled)
	for _, id := range logins {
		addLogin(id, steeredModel, coreauth.StatusActive)
	}
	h := NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager))
	h.SettleBudgetKey = func(ctx context.Context, _ string, _ http.Header, frame []byte) (context.Context, error) {
		return coreauth.WithBudgetKey(ctx, ojson.GetBytes(frame, "client_metadata.name").String()), nil
	}
	prepare(h)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		g.handlers.Add(1)
		defer g.handlers.Done()
		c.Next()
	}, middleware.RequestLoggingMiddleware(logging.NewFileRequestLogger(false, g.logs, "", 10)))
	router.GET("/v1/responses", func(c *gin.Context) {
		c.Request = c.Request.WithContext(coreauth.WithBudgetKey(c.Request.Context(), "main"))
		h.ResponsesWebsocket(c)
	})
	downstream := httptest.NewServer(router)
	t.Cleanup(func() {
		downstream.Close()
		g.handlers.Wait()
	})
	g.url = "ws" + strings.TrimPrefix(downstream.URL, "http") + "/v1/responses"
	return g
}

func (g *steeredGateway) connect() *websocket.Conn {
	g.t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial(g.url, nil)
	if err != nil {
		g.t.Fatal(err)
	}
	g.t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetReadDeadline(time.Now().Add(20 * time.Second))
	return conn
}

func (g *steeredGateway) send(conn *websocket.Conn, name string) {
	g.t.Helper()
	frame := fmt.Sprintf(`{"type":"response.create","model":%q,"input":[],"client_metadata":{"name":%q}}`, g.model, name)
	if err := conn.WriteMessage(websocket.TextMessage, []byte(frame)); err != nil {
		g.t.Fatal(err)
	}
}

func (g *steeredGateway) next(conn *websocket.Conn) ojson.Result {
	g.t.Helper()
	_, frame, err := conn.ReadMessage()
	if err != nil {
		g.t.Fatal(err)
	}
	return ojson.ParseBytes(frame)
}

func (g *steeredGateway) wantTurn(conn *websocket.Conn, name string) {
	g.t.Helper()
	g.send(conn, name)
	if frame := g.next(conn); frame.Get("type").String() != "response.created" {
		g.t.Fatalf("%s's turn isn't started: %s", name, frame.Raw)
	}
	if _, reserved := g.budget.state(); reserved != 1 {
		g.t.Errorf("%d reservations during %s's turn", reserved, name)
	}
	g.finish <- struct{}{}
	if frame := g.next(conn); frame.Get("type").String() != "response.completed" {
		g.t.Fatalf("%s's turn isn't completed: %s", name, frame.Raw)
	}
	if _, reserved := g.budget.state(); reserved != 0 {
		g.t.Errorf("%d reservations on an idle connection after %s's turn", reserved, name)
	}
}

func (g *steeredGateway) sentWith() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return strings.Join(g.turns, " ")
}

func TestEveryTurnOfASteeredConnectionAsksTheBudget(t *testing.T) {
	g := steeredGatewayWith(t, "steered-only")
	conn := g.connect()
	g.wantTurn(conn, "main")

	g.budget.withhold("steered-only")
	for _, request := range []string{
		`{"type":"response.create","model":"` + steeredModel + `","input":[],"client_metadata":{"name":"helper"}}`,
		`{"type":"response.steer","previous_response_id":"r1","input":[],"client_metadata":{"name":"helper"}}`,
	} {
		if err := conn.WriteMessage(websocket.TextMessage, []byte(request)); err != nil {
			t.Fatal(err)
		}
		frame := g.next(conn)
		if frame.Get("status").Int() != http.StatusTooManyRequests || frame.Get("error.code").String() != "gateway_key_budget" || frame.Get("error.key").String() != "helper" {
			t.Fatalf("after %s: %s", request, frame.Raw)
		}
	}
	if sent := g.sentWith(); sent != "steered-only" {
		t.Errorf("turns sent upstream: %s", sent)
	}

	g.budget.withhold()
	g.wantTurn(conn, "main")
	if asked, _ := g.budget.state(); asked != "main helper helper main" {
		t.Errorf("the budget is asked for %q", asked)
	}
	if models := g.budget.askedModels(); models != strings.Join([]string{steeredModel, steeredModel, steeredModel, steeredModel}, " ") {
		t.Errorf("the client asked for %q", models)
	}
}

func TestATurnOnARoutedModelIsRefusedUnderTheClientsWord(t *testing.T) {
	g := steeredGatewayWith(t, "steered-by-a-route")
	g.model = routedToSteering
	conn := g.connect()
	g.wantTurn(conn, "main")

	g.budget.withhold("steered-by-a-route")
	want := []string{routedToSteering}
	for _, next := range []struct{ request, asked string }{
		{`{"type":"response.create","model":"` + routedToSteering + `","input":[]}`, routedToSteering},
		{`{"type":"response.create","input":[]}`, routedToSteering},
		{`{"type":"response.steer","previous_response_id":"r1","input":[]}`, routedToSteering},
		{`{"type":"response.create","model":"` + steeredModel + `","input":[]}`, steeredModel},
	} {
		if err := conn.WriteMessage(websocket.TextMessage, []byte(next.request)); err != nil {
			t.Fatal(err)
		}
		if frame := g.next(conn); frame.Get("error.code").String() != "gateway_key_budget" {
			t.Fatalf("after %s: %s", next.request, frame.Raw)
		}
		want = append(want, next.asked)
	}
	if models := g.budget.askedModels(); models != strings.Join(want, " ") {
		t.Errorf("the budget hears %q, want %q", models, want)
	}
}

func TestASteeredConnectionOnAWithheldLoginMakesRoomForAnother(t *testing.T) {
	g := steeredGatewayWith(t, "steered-a", "steered-b")
	conn := g.connect()
	g.wantTurn(conn, "main")
	first := g.sentWith()

	g.budget.withhold(first)
	g.send(conn, "main")
	if _, frame, err := conn.ReadMessage(); err == nil && !strings.Contains(string(frame), "reconnect") {
		t.Fatalf("the held login's connection goes on: %s", frame)
	}
	g.wantTurn(g.connect(), "main")
	if sent := strings.Fields(g.sentWith()); len(sent) != 2 || sent[1] == first {
		t.Errorf("turns sent with %v", sent)
	}
}
