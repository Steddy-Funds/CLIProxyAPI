package openai

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	sdkaccess "github.com/router-for-me/CLIProxyAPI/v8/sdk/access"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type turnCap struct {
	mu       sync.Mutex
	spent    bool
	asked    int
	underWay int
}

func (c *turnCap) AdmitChild(context.Context, string, string, []string, time.Time) (func(), *coreauth.ChildKeyDenied) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.asked++
	if c.spent {
		return nil, coreauth.NewChildKeySpent(3, 2, false)
	}
	c.underWay++
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.underWay--
	}, nil
}

func (c *turnCap) setSpent(spent bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.spent = spent
}

func (c *turnCap) state() (asked, underWay int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.asked, c.underWay
}

type childAccess struct {
	mu     sync.Mutex
	denied *coreauth.ChildKeyDenied
}

func (a *childAccess) Identifier() string { return "made-up" }

func (a *childAccess) Authenticate(context.Context, *http.Request) (*sdkaccess.Result, *sdkaccess.AuthError) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.denied != nil {
		return nil, &sdkaccess.AuthError{Code: sdkaccess.AuthErrorCodeDenied, Message: a.denied.Error(), StatusCode: a.denied.StatusCode(), Cause: a.denied}
	}
	return &sdkaccess.Result{Provider: "made-up", Principal: "the-parent"}, nil
}

func (a *childAccess) refuseWith(denied *coreauth.ChildKeyDenied) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.denied = denied
}

func gatewayOfAChild(t *testing.T, steering bool, child *turnCap, access *childAccess, logins ...string) *steeredGateway {
	t.Helper()
	return steeredGatewayOf(t, func(h *OpenAIResponsesAPIHandler) {
		h.Cfg.CodexResponseSteering = steering
		h.AuthManager.SetChildBudget(child)
		h.AccessManager = sdkaccess.NewManager()
		h.AccessManager.SetProviders([]sdkaccess.Provider{access})
		settleParent := h.SettleBudgetKey
		h.SettleBudgetKey = func(ctx context.Context, principal string, header http.Header, frame []byte) (context.Context, error) {
			ctx, err := settleParent(ctx, principal, header, frame)
			ctx, _ = coreauth.WithChildCall(ctx, "child-1")
			return ctx, err
		}
	}, logins...)
}

func (c *turnCap) wantUnderWay(t *testing.T, when string, want int) {
	t.Helper()
	if _, underWay := c.state(); underWay != want {
		t.Errorf("%s: %d calls under way, want %d", when, underWay, want)
	}
}

func (g *steeredGateway) sendRaw(conn *websocket.Conn, frame string) {
	g.t.Helper()
	if err := conn.WriteMessage(websocket.TextMessage, []byte(frame)); err != nil {
		g.t.Fatal(err)
	}
}

func (g *steeredGateway) wantNext(conn *websocket.Conn, eventType string) {
	g.t.Helper()
	if frame := g.next(conn); frame.Get("type").String() != eventType {
		g.t.Fatalf("want %s, got %s", eventType, frame.Raw)
	}
}

func (c *turnCap) wantAsked(t *testing.T, want int) {
	t.Helper()
	for range 2000 {
		if asked, _ := c.state(); asked == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	asked, _ := c.state()
	t.Fatalf("the cap was asked %d times, want %d", asked, want)
}

func TestWhatAClientSendsDuringATurnNeverEndsThatTurnsCall(t *testing.T) {
	child := &turnCap{}
	g := gatewayOfAChild(t, true, child, &childAccess{}, "steered-child-busy")
	conn := g.connect()
	g.send(conn, "main")
	g.wantNext(conn, "response.created")

	child.setSpent(true)
	g.send(conn, "main")
	g.wantNext(conn, "error")
	child.wantUnderWay(t, "after a refused turn", 1)
	child.setSpent(false)
	for _, wrong := range []string{"no JSON", `{"type":"made.up"}`} {
		g.sendRaw(conn, wrong)
		g.wantNext(conn, "error")
		child.wantUnderWay(t, "after "+wrong, 1)
	}

	g.send(conn, "main")
	g.send(conn, "main")
	child.wantAsked(t, 4)
	child.wantUnderWay(t, "with two turns waiting behind the first", 3)
	g.sendRaw(conn, "no JSON")
	g.wantNext(conn, "error")
	child.wantUnderWay(t, "after a wrong frame behind them", 3)
	for left := 2; left >= 0; left-- {
		g.finish <- struct{}{}
		g.wantNext(conn, "response.completed")
		child.wantUnderWay(t, "after a turn ended", left)
		if left > 0 {
			g.wantNext(conn, "response.created")
			child.wantUnderWay(t, "once the next one runs", left)
		}
	}
	g.wantTurn(conn, "main")
	child.wantUnderWay(t, "at the end", 0)
}

func TestASteerIsUnderWayUntilTheResponseItLeadsToEnds(t *testing.T) {
	child := &turnCap{}
	g := gatewayOfAChild(t, true, child, &childAccess{}, "steered-child-steers")
	conn := g.connect()
	g.send(conn, "main")
	g.wantNext(conn, "response.created")
	g.sendRaw(conn, `{"type":"response.steer","previous_response_id":"r1","input":[]}`)
	child.wantAsked(t, 2)
	child.wantUnderWay(t, "a steer during a turn", 2)
	g.finish <- struct{}{}
	g.wantNext(conn, "response.completed")
	child.wantUnderWay(t, "the steer after its turn", 1)
	g.wantNext(conn, "response.created")
	child.wantUnderWay(t, "during the response it led to", 1)
	g.finish <- struct{}{}
	g.wantNext(conn, "response.completed")
	child.wantUnderWay(t, "after that response", 0)
}

func TestASteerThatFailsIsNoLongerUnderWay(t *testing.T) {
	child := &turnCap{}
	g := gatewayOfAChild(t, true, child, &childAccess{}, "steered-child-fails")
	g.refuse = map[int]string{2: `{"type":"response.steer.failed","steer":{"id":"s1","previous_response_id":"r1","input":[]},"error":{"code":"response_not_found","message":"made up"}}`}
	conn := g.connect()
	g.send(conn, "main")
	g.wantNext(conn, "response.created")
	g.sendRaw(conn, `{"type":"response.steer","previous_response_id":"r1","input":[]}`)
	child.wantAsked(t, 2)
	g.finish <- struct{}{}
	g.wantNext(conn, "response.completed")
	g.wantNext(conn, "response.steer.failed")
	child.wantUnderWay(t, "after the steer failed", 0)
}

func TestATurnTheProviderRefusesIsNoLongerUnderWay(t *testing.T) {
	child := &turnCap{}
	g := gatewayOfAChild(t, true, child, &childAccess{}, "steered-child-refused")
	g.refuse = map[int]string{2: `{"type":"error","status":400,"error":{"type":"invalid_request_error","message":"made up"}}`}
	conn := g.connect()
	g.wantTurn(conn, "main")
	g.send(conn, "main")
	g.wantNext(conn, "error")
	child.wantUnderWay(t, "after the provider refused it", 0)
	g.wantTurn(conn, "main")
}

func TestATurnThatMovesToAnotherLoginIsStillUnderWay(t *testing.T) {
	child := &turnCap{}
	g := gatewayOfAChild(t, false, child, &childAccess{}, "child-moves-a", "child-moves-b")
	conn := g.connect()
	g.wantTurn(conn, "main")
	g.refuse = map[int]string{2: `{"type":"error","status":429,"error":{"type":"usage_limit_reached","message":"made up","resets_in_seconds":600}}`}
	g.send(conn, "main")
	g.wantNext(conn, "response.created")
	child.wantUnderWay(t, "on the other login", 1)
	if sent := strings.Fields(g.sentWith()); len(sent) != 3 || sent[1] != sent[0] || sent[2] == sent[1] {
		t.Errorf("turns sent upstream: %v", sent)
	}
	g.finish <- struct{}{}
	g.wantNext(conn, "response.completed")
	child.wantUnderWay(t, "after it", 0)
}

func TestEveryTurnOfAChildsConnectionIsHeldToItsCap(t *testing.T) {
	for _, steering := range []bool{true, false} {
		child, access := &turnCap{}, &childAccess{}
		g := gatewayOfAChild(t, steering, child, access, "steered-child")
		conn := g.connect()
		for turn := 1; turn <= 2; turn++ {
			g.wantTurn(conn, "main")
			if asked, underWay := child.state(); asked != turn || underWay != 0 {
				t.Errorf("steering %t, after turn %d: asked %d times, %d under way", steering, turn, asked, underWay)
			}
		}
		child.setSpent(true)
		parentAsked, _ := g.budget.state()
		for range 2 {
			g.send(conn, "main")
			if frame := g.next(conn); frame.Get("status").Int() != http.StatusTooManyRequests || frame.Get("error.code").String() != "child_key_spent" || frame.Get("error.type").String() != "usage_limit_reached" {
				t.Errorf("steering %t, a turn past the cap: %s", steering, frame.Raw)
			}
			if !steering {
				conn = g.connect()
			}
		}
		if now, _ := g.budget.state(); now != parentAsked {
			t.Errorf("steering %t: the parent's budget was asked for a refused turn: %q, then %q", steering, parentAsked, now)
		}
		for _, denied := range []*coreauth.ChildKeyDenied{coreauth.NewChildKeyEnded(), coreauth.NewChildKeyUnknown()} {
			access.refuseWith(denied)
			g.send(conn, "main")
			if frame := g.next(conn); frame.Get("status").Int() != http.StatusUnauthorized || frame.Get("error.code").String() != denied.ErrorCode() {
				t.Errorf("steering %t, %s: %s", steering, denied.ErrorCode(), frame.Raw)
			}
		}
		access.refuseWith(nil)
		child.setSpent(false)
		g.wantTurn(conn, "main")
		if sent := g.sentWith(); sent != "steered-child steered-child steered-child" {
			t.Errorf("steering %t, turns sent upstream: %s", steering, sent)
		}
	}
}
